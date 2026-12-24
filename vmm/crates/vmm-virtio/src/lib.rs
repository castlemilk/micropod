//! Virtio-MMIO v2 transport, split virtqueue engine, and zero-copy device
//! implementations: RNG, Block, Balloon (Free-Page Reporting: reported pages go back to the host),
//! Vsock (host<->guest Unix socket & port-broker mux), and Virtio-FS (FUSE).

mod blk_flush;
pub mod console;
mod fs_watch;
pub mod virtiofs;
pub mod vsock;

use std::fs::File;
use std::os::fd::AsRawFd;
use std::os::unix::fs::FileExt;
use std::sync::atomic::{AtomicBool, AtomicU16, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

pub use blk_flush::DiskFlush;
use blk_flush::FlushPolicy;
pub use vsock::VsockMetrics;

const VIRTIO_MMIO_MAGIC: u32 = 0x7472_6976; // "virt"
const VIRTIO_MMIO_VERSION: u32 = 2;
const VIRTIO_MMIO_VENDOR: u32 = 0x4d50_4f44; // "MPOD"

const VIRTIO_F_VERSION_1: u64 = 1 << 32;
pub const VIRTIO_F_EVENT_IDX: u64 = 1 << 29;
pub const VIRTIO_RING_F_INDIRECT_DESC: u64 = 1 << 28;

const VIRTQ_DESC_F_NEXT: u16 = 1;
const VIRTQ_DESC_F_WRITE: u16 = 2;
const VIRTQ_DESC_F_INDIRECT: u16 = 4;

const MADV_FREE: i32 = 5; // Darwin MADV_FREE

unsafe extern "C" {
    fn madvise(addr: *mut std::ffi::c_void, len: usize, advice: i32) -> i32;
    fn arc4random_buf(buf: *mut std::ffi::c_void, nbytes: usize);
}

/// Thread-safe level-triggered GICv3 SPI interrupt line for a Virtio-MMIO device.
/// Mirrors the ISR bitmask in an `AtomicU32` so vCPU `InterruptStatus` reads
/// (`0x060`) and worker already-asserted `raise_used_buffer()` calls run
/// completely lock-free, taking the mutex only on actual GIC SPI edge changes.
#[derive(Clone)]
pub struct IrqLine {
    pub spi_intid: u32,
    isr: Arc<Mutex<u32>>,
    isr_atomic: Arc<AtomicU32>,
}

impl IrqLine {
    pub fn new(spi_intid: u32) -> Self {
        Self {
            spi_intid,
            isr: Arc::new(Mutex::new(0)),
            isr_atomic: Arc::new(AtomicU32::new(0)),
        }
    }

    #[inline]
    pub fn raise_used_buffer(&self) {
        // Lock-free fast path: skip mutex + HVF trap when bit 0 is already set.
        if (self.isr_atomic.load(Ordering::Acquire) & 1) != 0 {
            return;
        }
        let mut g = self.isr.lock().unwrap();
        let prev = *g;
        let next = prev | 1;
        *g = next;
        self.isr_atomic.store(next, Ordering::Release);
        // Level-triggered SPI: skip the HVF trap when the line is already asserted.
        if prev == 0 {
            let _ = unsafe { hvf_sys::hv_gic_set_spi(self.spi_intid, true) };
        }
    }

    #[inline]
    pub fn raise_config_change(&self) {
        if (self.isr_atomic.load(Ordering::Acquire) & 2) != 0 {
            return;
        }
        let mut g = self.isr.lock().unwrap();
        let prev = *g;
        let next = prev | 2;
        *g = next;
        self.isr_atomic.store(next, Ordering::Release);
        if prev == 0 {
            let _ = unsafe { hvf_sys::hv_gic_set_spi(self.spi_intid, true) };
        }
    }

    #[inline]
    pub fn status(&self) -> u32 {
        self.isr_atomic.load(Ordering::Acquire)
    }

    #[inline]
    pub fn ack(&self, bits: u32) {
        let mut g = self.isr.lock().unwrap();
        let prev = *g;
        let next = prev & !bits;
        *g = next;
        self.isr_atomic.store(next, Ordering::Release);
        if (prev != 0) != (next != 0) {
            let _ = unsafe { hvf_sys::hv_gic_set_spi(self.spi_intid, next != 0) };
        }
    }

    #[inline]
    pub fn clear(&self) {
        let mut g = self.isr.lock().unwrap();
        let prev = *g;
        *g = 0;
        self.isr_atomic.store(0, Ordering::Release);
        if prev != 0 {
            let _ = unsafe { hvf_sys::hv_gic_set_spi(self.spi_intid, false) };
        }
    }

    /// Restore cached ISR status bits during VM snapshot restore without pulsing the GIC
    /// (whose distributor/redistributor state is restored directly via `hv_gic_set_state`).
    #[inline]
    pub fn set_isr_silent(&self, val: u32) {
        let mut g = self.isr.lock().unwrap();
        *g = val;
        self.isr_atomic.store(val, Ordering::Release);
    }
}

/// Shared view of guest physical memory backed by `hv_vm_allocate`.
pub struct GuestMemory {
    base_ptr: *mut u8,
    ram_base: u64,
    ram_size: usize,
    /// The guest's RAM itself (`new_guest_ram`): free pages it reports are
    /// given back to the host at once (`reclaim`). Any other view (tests,
    /// borrowed buffers) only advises the kernel.
    remap_on_reclaim: bool,
}

/// Bytes of guest RAM given back to the host by `GuestMemory::reclaim`, and
/// reclaims that could not be done (the range was left as it was).
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub struct Reclaimed {
    pub bytes: usize,
    pub failed: bool,
}

unsafe impl Send for GuestMemory {}
unsafe impl Sync for GuestMemory {}

impl GuestMemory {
    /// Create a shared view of guest physical memory.
    ///
    /// # Safety
    /// `base_ptr` must reference a live, contiguous allocation of at least `ram_size`
    /// bytes for every use of the returned object, and `ram_base` must be the guest
    /// physical address corresponding to its first byte. Callers must treat the
    /// mapping as shared mutable memory owned by the virtual machine.
    pub unsafe fn new(base_ptr: *mut u8, ram_base: u64, ram_size: usize) -> Self {
        Self {
            base_ptr,
            ram_base,
            ram_size,
            remap_on_reclaim: false,
        }
    }

    /// The guest's RAM: `ram_size` bytes at `base_ptr`, mapped into the guest
    /// at `ram_base` with `hv_vm_map(.., HV_MEMORY_RWX)`. `reclaim` replaces
    /// reported free ranges of it with fresh zero-fill pages.
    ///
    /// # Safety
    /// As `new`, and the range must be a private anonymous (or private file)
    /// `mmap` the VM owns for its whole life and maps nowhere else: `reclaim`
    /// maps over parts of it with `MAP_FIXED` and maps them into the guest
    /// again. Memory from `hv_vm_allocate` does not qualify (macOS ignores
    /// madvise on it and keeps charging the footprint for pages replaced
    /// under it).
    pub unsafe fn new_guest_ram(base_ptr: *mut u8, ram_base: u64, ram_size: usize) -> Self {
        Self {
            base_ptr,
            ram_base,
            ram_size,
            remap_on_reclaim: true,
        }
    }

    #[inline]
    pub fn ram_base(&self) -> u64 {
        self.ram_base
    }

    #[inline]
    pub fn ram_size(&self) -> usize {
        self.ram_size
    }

    #[inline]
    pub fn translate(&self, ipa: u64, len: usize) -> Option<*mut u8> {
        let off = ipa.checked_sub(self.ram_base)? as usize;
        let end = off.checked_add(len)?;
        if end > self.ram_size {
            return None;
        }
        Some(unsafe { self.base_ptr.add(off) })
    }

    #[inline]
    pub fn read_slice(&self, ipa: u64, len: usize) -> Option<&[u8]> {
        let ptr = self.translate(ipa, len)?;
        Some(unsafe { std::slice::from_raw_parts(ptr, len) })
    }

    // Guest RAM is intrinsically shared mutable machine memory; unlike ordinary Rust
    // memory it is also written by the hypervisor and by independent device workers.
    // The returned slice is a transient access window rather than an exclusive owner.
    #[allow(clippy::mut_from_ref)]
    #[inline]
    pub fn write_slice(&self, ipa: u64, len: usize) -> Option<&mut [u8]> {
        let ptr = self.translate(ipa, len)?;
        Some(unsafe { std::slice::from_raw_parts_mut(ptr, len) })
    }

    #[inline]
    pub fn read_u16_acquire(&self, ipa: u64) -> Option<u16> {
        if ipa & 1 != 0 {
            return None;
        }
        let ptr = self.translate(ipa, 2)?;
        let atomic = unsafe { &*(ptr as *const AtomicU16) };
        Some(u16::from_le(atomic.load(Ordering::Acquire)))
    }

    #[inline]
    pub fn write_u16_release(&self, ipa: u64, val: u16) -> Option<()> {
        if ipa & 1 != 0 {
            return None;
        }
        let ptr = self.translate(ipa, 2)?;
        let atomic = unsafe { &*(ptr as *const AtomicU16) };
        atomic.store(val.to_le(), Ordering::Release);
        Some(())
    }

    #[inline]
    pub fn read_u16(&self, ipa: u64) -> Option<u16> {
        let s = self.read_slice(ipa, 2)?;
        Some(u16::from_le_bytes([s[0], s[1]]))
    }

    #[inline]
    pub fn read_u32(&self, ipa: u64) -> Option<u32> {
        let s = self.read_slice(ipa, 4)?;
        Some(u32::from_le_bytes([s[0], s[1], s[2], s[3]]))
    }

    #[inline]
    pub fn read_u64(&self, ipa: u64) -> Option<u64> {
        let s = self.read_slice(ipa, 8)?;
        Some(u64::from_le_bytes(s.try_into().ok()?))
    }

    #[inline]
    pub fn write_u16(&self, ipa: u64, val: u16) -> Option<()> {
        let s = self.write_slice(ipa, 2)?;
        s.copy_from_slice(&val.to_le_bytes());
        Some(())
    }

    #[inline]
    pub fn write_u32(&self, ipa: u64, val: u32) -> Option<()> {
        let s = self.write_slice(ipa, 4)?;
        s.copy_from_slice(&val.to_le_bytes());
        Some(())
    }

    /// Give a range the guest reported free (free page reporting, or a
    /// balloon inflate) back to the host. The range is aligned inward to the
    /// host's 16 KiB pages, so no neighbouring live data is touched.
    ///
    /// On the guest's RAM (`new_guest_ram`) the pages are freed at once:
    /// the range is taken out of the guest's stage-2 mapping, replaced with
    /// fresh zero-fill pages (`mmap(MAP_FIXED)`, which frees the old ones and
    /// their footprint) and mapped into the guest again. Without the unmap,
    /// Hypervisor.framework keeps translating the guest's accesses to the old
    /// pages while the VMM's devices write the new ones. The guest does not
    /// touch a range while it reports it (the pages are off its free lists
    /// until the device answers), and afterwards it may use the pages again
    /// with any contents, which zero pages are. Elsewhere this only advises
    /// the kernel (`MADV_FREE`), which macOS acts on only under pressure.
    pub fn reclaim(&self, ipa: u64, len: usize) -> Reclaimed {
        let mut scratch = Vec::new();
        self.reclaim_with_scratch(ipa, len, &mut scratch)
    }

    /// Same as [`Self::reclaim`], reusing `mincore_buf` across calls to avoid
    /// per-range heap allocations during free-page reporting bursts.
    pub fn reclaim_with_scratch(
        &self,
        ipa: u64,
        len: usize,
        mincore_buf: &mut Vec<u8>,
    ) -> Reclaimed {
        const HOST_PAGE: usize = 16 * 1024;
        let none = Reclaimed::default();
        let Some(off) = ipa.checked_sub(self.ram_base).map(|v| v as usize) else {
            return none;
        };
        let Some(end) = off.checked_add(len) else {
            return none;
        };
        if end > self.ram_size {
            return none;
        }
        let aligned_start = (off + HOST_PAGE - 1) & !(HOST_PAGE - 1);
        let aligned_end = end & !(HOST_PAGE - 1);
        if aligned_end <= aligned_start {
            return none;
        }
        let reclaim_len = aligned_end - aligned_start;
        let addr = unsafe { self.base_ptr.add(aligned_start) };
        if !self.remap_on_reclaim {
            let rc = unsafe { madvise(addr.cast(), reclaim_len, MADV_FREE) };
            return Reclaimed {
                bytes: if rc == 0 { reclaim_len } else { 0 },
                failed: rc != 0,
            };
        }
        if !host_backed_with_scratch(addr, reclaim_len, mincore_buf) {
            // Nothing of it is in host memory (never touched, or freed
            // before): there is nothing to give back, and remapping it would
            // only split the mapping (the whole of free memory is reported
            // at boot).
            return none;
        }
        let range_ipa = self.ram_base + aligned_start as u64;
        if unsafe { hvf_sys::hv_vm_unmap(range_ipa, reclaim_len) } != hvf_sys::HV_SUCCESS {
            return Reclaimed {
                bytes: 0,
                failed: true,
            };
        }
        let fresh = unsafe {
            libc::mmap(
                addr.cast(),
                reclaim_len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_FIXED | libc::MAP_PRIVATE | libc::MAP_ANON,
                -1,
                0,
            )
        };
        let replaced = fresh == addr.cast();
        // Map the range back whether or not the pages were replaced (a failed
        // MAP_FIXED leaves the old mapping): the guest may use it again as
        // soon as the report is answered.
        let mut mapped = false;
        for _ in 0..8 {
            if unsafe {
                hvf_sys::hv_vm_map(addr.cast(), range_ipa, reclaim_len, hvf_sys::HV_MEMORY_RWX)
            } == hvf_sys::HV_SUCCESS
            {
                mapped = true;
                break;
            }
            std::thread::sleep(Duration::from_millis(1));
        }
        if !mapped {
            // The guest would fault on its own RAM: stop loudly rather than
            // run a guest with a hole in its memory.
            eprintln!(
                "[micropod-vmm] FATAL: cannot map reclaimed guest RAM {range_ipa:#x}+{reclaim_len:#x} back into the guest"
            );
            std::process::abort();
        }
        Reclaimed {
            bytes: if replaced { reclaim_len } else { 0 },
            failed: !replaced,
        }
    }
}

/// Whether any page of `len` bytes at `addr` (host-page aligned) is in host
/// memory, resident or compressed. On an error, assume it is.
fn host_backed_with_scratch(addr: *mut u8, len: usize, scratch: &mut Vec<u8>) -> bool {
    const HOST_PAGE: usize = 16 * 1024;
    const MINCORE_INCORE: u8 = 0x1;
    const MINCORE_PAGED_OUT: u8 = 0x20;
    let pages = len.div_ceil(HOST_PAGE);
    if scratch.len() < pages {
        scratch.resize(pages, 0);
    }
    let slice = &mut scratch[..pages];
    let rc = unsafe { libc::mincore(addr.cast(), len, slice.as_mut_ptr().cast()) };
    rc != 0
        || slice
            .iter()
            .any(|v| v & (MINCORE_INCORE | MINCORE_PAGED_OUT) != 0)
}

#[derive(Debug, Clone, Copy)]
pub struct DescBuf {
    pub addr: u64,
    pub len: u32,
    pub is_write: bool,
}

#[derive(Debug, Clone)]
pub struct VirtQueue {
    pub max_size: u16,
    pub size: u16,
    pub ready: bool,
    pub desc_addr: u64,
    pub avail_addr: u64,
    pub used_addr: u64,
    pub next_avail: u16,
    pub next_used: u16,
    last_notified_used: u16,
    // The snapshot already saves the negotiated features for the entire device.
    pub event_idx: bool,
}

impl VirtQueue {
    pub fn new(max_size: u16) -> Self {
        Self {
            max_size,
            size: max_size,
            ready: false,
            desc_addr: 0,
            avail_addr: 0,
            used_addr: 0,
            next_avail: 0,
            next_used: 0,
            last_notified_used: 0,
            event_idx: false,
        }
    }

    pub fn reset(&mut self) {
        self.size = self.max_size;
        self.ready = false;
        self.desc_addr = 0;
        self.avail_addr = 0;
        self.used_addr = 0;
        self.next_avail = 0;
        self.next_used = 0;
        self.last_notified_used = 0;
        self.event_idx = false;
    }

    pub fn has_avail(&self, mem: &GuestMemory) -> bool {
        if !self.ready || self.size == 0 {
            return false;
        }
        mem.read_u16_acquire(self.avail_addr + 2)
            .is_some_and(|avail_idx| avail_idx != self.next_avail)
    }

    pub fn pop_into(&mut self, mem: &GuestMemory, bufs: &mut Vec<DescBuf>) -> Option<u16> {
        bufs.clear();
        self.pop_append_into(mem, bufs)
    }

    /// Pop the next available descriptor chain and append its buffers onto `bufs`
    /// without clearing existing entries. Lets multi-buffer `MRG_RXBUF` consumers
    /// collect an entire chain into one reusable scratch `Vec<DescBuf>` with zero
    /// heap allocations.
    pub fn pop_append_into(&mut self, mem: &GuestMemory, bufs: &mut Vec<DescBuf>) -> Option<u16> {
        if !self.ready || self.size == 0 {
            return None;
        }
        // ARM64 Acquire load (ldarh) of avail->idx already orders subsequent
        // reads of avail->ring[] and desc[]; no extra dmb ishld fence needed.
        let avail_idx = mem.read_u16_acquire(self.avail_addr + 2)?;
        if avail_idx == self.next_avail {
            return None;
        }
        let ring_slot = (self.next_avail % self.size) as u64;
        let head = mem.read_u16(self.avail_addr + 4 + ring_slot * 2)?;
        self.next_avail = self.next_avail.wrapping_add(1);

        let mut idx = head;
        let mut steps = 0u32;
        while steps < 256 {
            steps += 1;
            let raw = mem.read_slice(self.desc_addr + (idx as u64) * 16, 16)?;
            let addr = u64::from_le_bytes(raw[0..8].try_into().unwrap());
            let len = u32::from_le_bytes(raw[8..12].try_into().unwrap());
            let flags = u16::from_le_bytes(raw[12..14].try_into().unwrap());
            let next = u16::from_le_bytes(raw[14..16].try_into().unwrap());
            if (flags & VIRTQ_DESC_F_INDIRECT) != 0 {
                let count = (len / 16) as u16;
                if count > 0 {
                    let table = mem.read_slice(addr, (count as usize) * 16)?;
                    let mut i_idx = 0u16;
                    let mut i_steps = 0u32;
                    while i_idx < count && i_steps < 256 {
                        i_steps += 1;
                        let off = (i_idx as usize) * 16;
                        let iraw = &table[off..off + 16];
                        let iaddr = u64::from_le_bytes(iraw[0..8].try_into().unwrap());
                        let ilen = u32::from_le_bytes(iraw[8..12].try_into().unwrap());
                        let iflags = u16::from_le_bytes(iraw[12..14].try_into().unwrap());
                        let inext = u16::from_le_bytes(iraw[14..16].try_into().unwrap());
                        bufs.push(DescBuf {
                            addr: iaddr,
                            len: ilen,
                            is_write: (iflags & VIRTQ_DESC_F_WRITE) != 0,
                        });
                        if (iflags & VIRTQ_DESC_F_NEXT) != 0 {
                            i_idx = inext;
                        } else {
                            break;
                        }
                    }
                }
            } else {
                bufs.push(DescBuf {
                    addr,
                    len,
                    is_write: (flags & VIRTQ_DESC_F_WRITE) != 0,
                });
            }
            if (flags & VIRTQ_DESC_F_NEXT) != 0 {
                idx = next;
            } else {
                break;
            }
        }
        Some(head)
    }

    pub fn pop(&mut self, mem: &GuestMemory) -> Option<(u16, Vec<DescBuf>)> {
        let mut bufs = Vec::with_capacity(4);
        let head = self.pop_into(mem, &mut bufs)?;
        Some((head, bufs))
    }

    pub fn push_used(&mut self, mem: &GuestMemory, head: u16, written: u32) {
        if !self.ready || self.size == 0 {
            return;
        }
        let ring_slot = (self.next_used % self.size) as u64;
        let elem = self.used_addr + 4 + ring_slot * 8;
        if let Some(dst) = mem.write_slice(elem, 8) {
            dst[0..4].copy_from_slice(&(head as u32).to_le_bytes());
            dst[4..8].copy_from_slice(&written.to_le_bytes());
        }
        self.next_used = self.next_used.wrapping_add(1);
        let _ = mem.write_u16_release(self.used_addr + 2, self.next_used);
    }

    /// Atomically publish multiple used descriptors with a single Release store to `used->idx`.
    /// Required for `VIRTIO_NET_F_MRG_RXBUF` multi-buffer RX chains on weak-ordered ARM64!
    pub fn push_used_batch(&mut self, mem: &GuestMemory, items: &[(u16, u32)]) {
        if !self.ready || self.size == 0 || items.is_empty() {
            return;
        }
        for &(head, written) in items {
            let ring_slot = (self.next_used % self.size) as u64;
            let elem = self.used_addr + 4 + ring_slot * 8;
            if let Some(dst) = mem.write_slice(elem, 8) {
                dst[0..4].copy_from_slice(&(head as u32).to_le_bytes());
                dst[4..8].copy_from_slice(&written.to_le_bytes());
            }
            self.next_used = self.next_used.wrapping_add(1);
        }
        let _ = mem.write_u16_release(self.used_addr + 2, self.next_used);
    }

    /// Virtio 1.2 split-ring interrupt suppression check (`VRING_AVAIL_F_NO_INTERRUPT`).
    /// Must be called after `push_used` updates `used->idx`.
    #[inline]
    pub fn guest_wants_irq(&self, mem: &GuestMemory) -> bool {
        self.guest_wants_irq_since(mem, self.next_used.wrapping_sub(1))
    }

    /// Check the entire interval published since the last notification decision.
    /// With EVENT_IDX the driver gives the index of the first used entry it wants.
    pub fn guest_wants_irq_since(&self, mem: &GuestMemory, old_used: u16) -> bool {
        if !self.ready || self.size == 0 {
            return false;
        }
        std::sync::atomic::fence(Ordering::SeqCst);
        if self.event_idx {
            let event = self
                .avail_addr
                .checked_add(4 + 2 * u64::from(self.size))
                .and_then(|addr| mem.read_u16_acquire(addr));
            return event.is_none_or(|idx| {
                self.next_used.wrapping_sub(idx).wrapping_sub(1)
                    < self.next_used.wrapping_sub(old_used)
            });
        }
        let flags = mem.read_u16_acquire(self.avail_addr).unwrap_or(0);
        (flags & 1) == 0
    }

    /// Check the full interval published since the previous call on this queue
    /// and advance `last_notified_used` to `next_used`. Safe for multi-item
    /// batches with `VIRTIO_F_EVENT_IDX`.
    #[inline]
    pub fn guest_wants_irq_mut(&mut self, mem: &GuestMemory) -> bool {
        let old = self.last_notified_used;
        self.last_notified_used = self.next_used;
        if old == self.next_used {
            return false;
        }
        self.guest_wants_irq_since(mem, old)
    }

    /// Virtio 1.2 split-ring kick suppression (`VRING_USED_F_NO_NOTIFY`).
    /// Tells the guest driver whether to skip MMIO `QueueNotify` writes while the host
    /// async worker is actively draining this queue.
    #[inline]
    pub fn set_no_notify(&self, mem: &GuestMemory, suppress: bool) {
        if !self.ready || self.size == 0 {
            return;
        }
        if self.event_idx {
            // While draining, an index just behind the consumer suppresses kicks
            // until wraparound. Before sleeping, request the next available entry.
            if let Some(addr) = self.used_addr.checked_add(4 + 8 * u64::from(self.size)) {
                let event = self.next_avail.wrapping_sub(u16::from(suppress));
                let _ = mem.write_u16_release(addr, event);
            }
        } else {
            let _ = mem.write_u16_release(self.used_addr, u16::from(suppress));
        }
        std::sync::atomic::fence(Ordering::SeqCst);
    }

    /// Rearm guest kicks for `VIRTIO_F_EVENT_IDX` after a synchronous drain
    /// (writes `used->avail_event = next_avail` and fences). No-op without EVENT_IDX.
    #[inline]
    pub fn arm_notify(&self, mem: &GuestMemory) {
        if self.event_idx {
            self.set_no_notify(mem, false);
        }
    }
    fn configure_notifications(&mut self, mem: &GuestMemory, event_idx: bool) {
        self.event_idx = event_idx;
        if self.ready && event_idx {
            let _ = mem.write_u16_release(self.used_addr, 0);
            self.set_no_notify(mem, false);
        }
    }
}

/// Read all readable descriptor bytes into a contiguous Vec.
pub fn collect_readable(bufs: &[DescBuf], mem: &GuestMemory) -> Vec<u8> {
    let total: usize = bufs
        .iter()
        .filter(|b| !b.is_write)
        .map(|b| b.len as usize)
        .sum();
    let mut out = Vec::with_capacity(total);
    for b in bufs {
        if !b.is_write
            && let Some(s) = mem.read_slice(b.addr, b.len as usize)
        {
            out.extend_from_slice(s);
        }
    }
    out
}

/// Scatter-write bytes across all writable descriptors in `bufs`, returning total written.
pub fn scatter_writable(bufs: &[DescBuf], mem: &GuestMemory, mut data: &[u8]) -> u32 {
    let mut written = 0u32;
    for b in bufs {
        if !b.is_write || data.is_empty() {
            continue;
        }
        if let Some(dst) = mem.write_slice(b.addr, b.len as usize) {
            let n = dst.len().min(data.len());
            dst[..n].copy_from_slice(&data[..n]);
            data = &data[n..];
            written += n as u32;
        }
    }
    written
}

#[derive(Debug, Clone, Eq, PartialEq)]
pub struct VirtQueueSnapshot {
    pub max_size: u16,
    pub size: u16,
    pub ready: bool,
    pub desc_addr: u64,
    pub avail_addr: u64,
    pub used_addr: u64,
    pub next_avail: u16,
    pub next_used: u16,
}

impl From<&VirtQueue> for VirtQueueSnapshot {
    fn from(q: &VirtQueue) -> Self {
        Self {
            max_size: q.max_size,
            size: q.size,
            ready: q.ready,
            desc_addr: q.desc_addr,
            avail_addr: q.avail_addr,
            used_addr: q.used_addr,
            next_avail: q.next_avail,
            next_used: q.next_used,
        }
    }
}

#[derive(Debug, Clone, Eq, PartialEq)]
pub struct VirtioDeviceSnapshot {
    pub device_id: u32,
    pub device_features_sel: u32,
    pub driver_features: u64,
    pub driver_features_sel: u32,
    pub queue_sel: u32,
    pub status: u32,
    pub config_generation: u32,
    pub irq_isr: u32,
    pub queues: Vec<VirtQueueSnapshot>,
    pub backend_blob: Vec<u8>,
}

/// Fast-path `QueueNotify` (`0x050`) dispatcher invoked directly from a vCPU
/// MMIO exit without taking the coarse `Mutex<VirtioMmioDevice>`.
///
/// Implementations return `true` when the kick was handled lock-free (or via
/// per-queue wake) and `false` to fall back to `VirtioMmioDevice::mmio_write`
/// (e.g. before a worker thread has started, for control queues, or during reset).
pub trait FastQueueKick: Send + Sync {
    fn try_kick(&self, q_idx: usize) -> bool;
}

pub trait VirtioBackend: Send {
    fn device_id(&self) -> u32;
    fn features(&self) -> u64;
    fn num_queues(&self) -> usize;
    fn queue_max_size(&self, _q: usize) -> u16 {
        256
    }
    fn read_config(&self, _offset: u64, data: &mut [u8]) {
        data.fill(0);
    }
    fn write_config(&mut self, _offset: u64, _data: &[u8]) {}
    /// Optional monotonic configuration-generation counter bumped by devices
    /// whose config space changes dynamically (e.g. `VirtioConsole` resize).
    fn config_generation(&self) -> u32 {
        0
    }
    /// Called once when the device is wired onto the MMIO bus with its IRQ line & guest RAM.
    fn attach(&mut self, _mem: Arc<GuestMemory>, _irq: IrqLine) {}
    /// Called whenever the guest updates negotiated driver features (or confirms FEATURES_OK).
    fn set_features(&mut self, _features: u64) {}
    /// Called when a queue's `ready` flag transitions to true (gives async backends a handle to RX queue).
    fn queue_ready(&mut self, _q_idx: usize, _q: &VirtQueue) {}
    /// Stop accessing this ring before the guest can reuse its backing memory.
    fn queue_disabled(&mut self, _q_idx: usize) {}
    /// Called on device reset (status == 0).
    fn reset(&mut self) {}
    /// Pause any background workers, sync live queue indices back into `queues`,
    /// flush storage state, and return an optional backend-specific state blob.
    fn snapshot_pause(&mut self, _queues: &mut [VirtQueue], _mem: &GuestMemory) -> Vec<u8> {
        Vec::new()
    }
    /// Resume background workers after a snapshot completes.
    fn snapshot_resume(&mut self) {}
    /// Restore backend-specific state and restart background workers for ready queues.
    fn snapshot_restore(&mut self, _blob: &[u8], _queues: &[VirtQueue]) {}
    /// Optional lock-free `QueueNotify` fast path bypassing `Mutex<VirtioMmioDevice>`.
    fn fast_kick(&self) -> Option<Arc<dyn FastQueueKick>> {
        None
    }
    /// Handle guest kick on queue `q_idx`. Returns true if an interrupt should be raised.
    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], mem: &GuestMemory) -> bool;
}

pub struct VirtioMmioDevice {
    pub irq: IrqLine,
    mem: Arc<GuestMemory>,
    backend: Box<dyn VirtioBackend>,
    queues: Vec<VirtQueue>,
    device_features_sel: u32,
    driver_features: u64,
    driver_features_sel: u32,
    queue_sel: u32,
    status: u32,
    config_generation: u32,
}

impl VirtioMmioDevice {
    pub fn new(spi_intid: u32, mem: Arc<GuestMemory>, mut backend: Box<dyn VirtioBackend>) -> Self {
        let irq = IrqLine::new(spi_intid);
        backend.attach(mem.clone(), irq.clone());
        let queues = (0..backend.num_queues())
            .map(|i| VirtQueue::new(backend.queue_max_size(i)))
            .collect();
        Self {
            irq,
            mem,
            backend,
            queues,
            device_features_sel: 0,
            driver_features: 0,
            driver_features_sel: 0,
            queue_sel: 0,
            status: 0,
            config_generation: 0,
        }
    }

    pub fn device_id(&self) -> u32 {
        self.backend.device_id()
    }

    pub fn irq_line(&self) -> IrqLine {
        self.irq.clone()
    }

    pub fn fast_kick(&self) -> Option<Arc<dyn FastQueueKick>> {
        self.backend.fast_kick()
    }

    pub fn mmio_read(&self, offset: u64, size: usize) -> u64 {
        if offset >= 0x100 {
            let mut buf = [0u8; 8];
            let n = size.min(8);
            self.backend.read_config(offset - 0x100, &mut buf[..n]);
            return u64::from_le_bytes(buf);
        }
        let val: u32 = match offset {
            0x000 => VIRTIO_MMIO_MAGIC,
            0x004 => VIRTIO_MMIO_VERSION,
            0x008 => self.backend.device_id(),
            0x00c => VIRTIO_MMIO_VENDOR,
            0x010 => {
                let feats = self.backend.features() | VIRTIO_F_VERSION_1;
                if self.device_features_sel == 0 {
                    feats as u32
                } else if self.device_features_sel == 1 {
                    (feats >> 32) as u32
                } else {
                    0
                }
            }
            0x034 => self
                .queues
                .get(self.queue_sel as usize)
                .map_or(0, |q| q.max_size as u32),
            0x044 => self
                .queues
                .get(self.queue_sel as usize)
                .map_or(0, |q| u32::from(q.ready)),
            0x060 => self.irq.status(),
            0x070 => self.status,
            // Virtio-MMIO v2: SHM_LEN_LOW/HIGH == ~0 indicates no shared memory region (e.g., no virtiofs DAX)
            0x0b0 | 0x0b4 | 0x0b8 | 0x0bc => 0xffff_ffff,
            0x0fc => self
                .config_generation
                .wrapping_add(self.backend.config_generation()),
            _ => 0,
        };
        val as u64
    }

    pub fn mmio_write(&mut self, offset: u64, size: usize, val: u64) {
        if offset >= 0x100 {
            let bytes = val.to_le_bytes();
            let n = size.min(8);
            self.backend.write_config(offset - 0x100, &bytes[..n]);
            return;
        }
        let v = val as u32;
        match offset {
            0x014 => self.device_features_sel = v,
            0x020 => {
                if self.driver_features_sel == 0 {
                    self.driver_features = (self.driver_features & !0xffff_ffff) | (v as u64);
                } else if self.driver_features_sel == 1 {
                    self.driver_features =
                        (self.driver_features & 0xffff_ffff) | ((v as u64) << 32);
                }
                self.backend.set_features(self.driver_features);
            }
            0x024 => self.driver_features_sel = v,
            0x030 => self.queue_sel = v,
            0x038 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.size = (v as u16).min(q.max_size);
                }
            }
            0x044 => {
                let idx = self.queue_sel as usize;
                if let Some(q) = self.queues.get_mut(idx)
                    && q.ready != (v != 0)
                {
                    q.ready = v != 0;
                    if q.ready {
                        let event_idx =
                            self.driver_features & self.backend.features() & VIRTIO_F_EVENT_IDX
                                != 0;
                        q.configure_notifications(&self.mem, event_idx);
                        let snap = q.clone();
                        self.backend.queue_ready(idx, &snap);
                    } else {
                        self.backend.queue_disabled(idx);
                        q.next_avail = 0;
                        q.next_used = 0;
                    }
                }
            }
            0x050 => {
                let q_idx = v as usize;
                if q_idx < self.queues.len()
                    && self
                        .backend
                        .handle_queue(q_idx, &mut self.queues, &self.mem)
                {
                    self.irq.raise_used_buffer();
                }
            }
            0x064 => {
                self.irq.ack(v);
            }
            0x070 => {
                self.status = v;
                if v == 0 {
                    self.backend.reset();
                    self.driver_features = 0;
                    for q in &mut self.queues {
                        q.reset();
                    }
                    self.irq.clear();
                }
            }
            0x080 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.desc_addr = (q.desc_addr & !0xffff_ffff) | (v as u64);
                }
            }
            0x084 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.desc_addr = (q.desc_addr & 0xffff_ffff) | ((v as u64) << 32);
                }
            }
            0x090 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.avail_addr = (q.avail_addr & !0xffff_ffff) | (v as u64);
                }
            }
            0x094 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.avail_addr = (q.avail_addr & 0xffff_ffff) | ((v as u64) << 32);
                }
            }
            0x0a0 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.used_addr = (q.used_addr & !0xffff_ffff) | (v as u64);
                }
            }
            0x0a4 => {
                if let Some(q) = self.queues.get_mut(self.queue_sel as usize) {
                    q.used_addr = (q.used_addr & 0xffff_ffff) | ((v as u64) << 32);
                }
            }
            _ => {}
        }
    }

    pub fn snapshot_pause(&mut self) -> VirtioDeviceSnapshot {
        let backend_blob = self.backend.snapshot_pause(&mut self.queues, &self.mem);
        VirtioDeviceSnapshot {
            device_id: self.backend.device_id(),
            device_features_sel: self.device_features_sel,
            driver_features: self.driver_features,
            driver_features_sel: self.driver_features_sel,
            queue_sel: self.queue_sel,
            status: self.status,
            config_generation: self.config_generation,
            irq_isr: self.irq.status(),
            queues: self.queues.iter().map(VirtQueueSnapshot::from).collect(),
            backend_blob,
        }
    }

    pub fn snapshot_resume(&mut self) {
        self.backend.snapshot_resume();
    }

    pub fn snapshot_restore(&mut self, snap: &VirtioDeviceSnapshot) -> Result<(), String> {
        if snap.device_id != self.backend.device_id() {
            return Err(format!(
                "virtio device_id mismatch: snapshot={} device={}",
                snap.device_id,
                self.backend.device_id()
            ));
        }
        if snap.queues.len() != self.queues.len() {
            return Err(format!(
                "virtio queue count mismatch for dev {}: snapshot={} device={}",
                snap.device_id,
                snap.queues.len(),
                self.queues.len()
            ));
        }
        let event_idx = snap.driver_features & VIRTIO_F_EVENT_IDX != 0;
        if event_idx && self.backend.features() & VIRTIO_F_EVENT_IDX == 0 {
            return Err(format!(
                "virtio device {} requires EVENT_IDX for snapshot restore",
                snap.device_id
            ));
        }
        self.device_features_sel = snap.device_features_sel;
        self.driver_features = snap.driver_features;
        self.driver_features_sel = snap.driver_features_sel;
        self.queue_sel = snap.queue_sel;
        self.status = snap.status;
        self.config_generation = snap.config_generation;
        self.irq.set_isr_silent(snap.irq_isr);
        for (q, qs) in self.queues.iter_mut().zip(snap.queues.iter()) {
            q.max_size = qs.max_size;
            q.size = qs.size;
            q.ready = qs.ready;
            q.desc_addr = qs.desc_addr;
            q.avail_addr = qs.avail_addr;
            q.used_addr = qs.used_addr;
            q.next_avail = qs.next_avail;
            q.next_used = qs.next_used;
            q.last_notified_used = qs.next_used;
            q.configure_notifications(&self.mem, event_idx);
            if q.ready && !event_idx {
                q.set_no_notify(&self.mem, false);
            }
        }
        self.backend.set_features(self.driver_features);
        self.backend
            .snapshot_restore(&snap.backend_blob, &self.queues);
        Ok(())
    }
}

// ============================================================================
// 1. Virtio-RNG (Device ID 4) — instant kernel entropy
// ============================================================================
pub struct VirtioRng;

impl VirtioBackend for VirtioRng {
    fn device_id(&self) -> u32 {
        4
    }
    fn features(&self) -> u64 {
        0
    }
    fn num_queues(&self) -> usize {
        1
    }
    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], mem: &GuestMemory) -> bool {
        let q = &mut queues[q_idx];
        let mut used_any = false;
        while let Some((head, bufs)) = q.pop(mem) {
            let mut total = 0u32;
            for b in bufs {
                if b.is_write
                    && let Some(slice) = mem.write_slice(b.addr, b.len as usize)
                {
                    unsafe { arc4random_buf(slice.as_mut_ptr().cast(), slice.len()) };
                    total = total.saturating_add(b.len);
                }
            }
            q.push_used(mem, head, total);
            used_any = true;
        }
        used_any
    }
}

// ============================================================================
// 2. Virtio-Blk (Device ID 2) — async zero-copy worker thread + coalesced flushes (DiskFlush)
// ============================================================================
/// Upper bounds, in bytes, of the block request-size histogram's buckets
/// (`BlkMetrics::read_sizes`, `write_sizes`); one more bucket counts larger
/// requests. A guest whose requests sit in the first bucket writes a page per
/// request: what a device without `VIRTIO_BLK_F_SEG_MAX` gets.
pub const BLK_REQUEST_BYTES_BOUNDS: [u64; 6] =
    [4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20];

/// Upper bounds, in microseconds, of the host flush-sync histogram's buckets
/// (`BlkMetrics::flush_sync_hist`); one more bucket counts longer syncs. An
/// idle Mac syncs a guest flush in about 0.1 ms; another writer streaming
/// 400 MB/s to the same disk triples that, and every flush the guest's
/// metadata commits wait on pays it.
pub const BLK_FLUSH_SYNC_USEC_BOUNDS: [u64; 8] = [50, 100, 200, 500, 1_000, 5_000, 20_000, 100_000];

#[derive(Default)]
pub struct BlkMetrics {
    pub read_ops: AtomicU64,
    pub write_ops: AtomicU64,
    pub flush_ops: AtomicU64,
    pub discard_ops: AtomicU64,
    pub read_bytes: AtomicU64,
    pub write_bytes: AtomicU64,
    pub discarded_bytes: AtomicU64,
    /// Host syncs run for guest flushes (one may answer several flushes).
    pub flush_syncs: AtomicU64,
    /// Time those host syncs took, in microseconds, and the longest one.
    pub flush_sync_usec: AtomicU64,
    pub flush_sync_usec_max: AtomicU64,
    /// Background UBC dirty-page drains (`fsync`) triggered before a guest flush arrives.
    pub proactive_flushes: AtomicU64,
    /// Time those proactive UBC drains took, in microseconds.
    pub proactive_flush_usec: AtomicU64,
    /// Read and write requests by data bytes (`BLK_REQUEST_BYTES_BOUNDS`,
    /// not cumulative).
    pub read_sizes: [AtomicU64; BLK_REQUEST_BYTES_BOUNDS.len() + 1],
    pub write_sizes: [AtomicU64; BLK_REQUEST_BYTES_BOUNDS.len() + 1],
    /// Host syncs by duration (`BLK_FLUSH_SYNC_USEC_BOUNDS`, not cumulative).
    pub flush_sync_hist: [AtomicU64; BLK_FLUSH_SYNC_USEC_BOUNDS.len() + 1],
}

impl BlkMetrics {
    fn record_flush_sync(&self, took: Duration) {
        let us = took.as_micros() as u64;
        self.flush_syncs.fetch_add(1, Ordering::Relaxed);
        self.flush_sync_usec.fetch_add(us, Ordering::Relaxed);
        self.flush_sync_usec_max.fetch_max(us, Ordering::Relaxed);
        let bucket = BLK_FLUSH_SYNC_USEC_BOUNDS.partition_point(|&bound| bound < us);
        self.flush_sync_hist[bucket].fetch_add(1, Ordering::Relaxed);
    }

    fn record_proactive_flush(&self, took: Duration) {
        let us = took.as_micros() as u64;
        self.proactive_flushes.fetch_add(1, Ordering::Relaxed);
        self.proactive_flush_usec.fetch_add(us, Ordering::Relaxed);
    }

    #[allow(dead_code)]
    fn record_request(sizes: &[AtomicU64], bytes: u64) {
        let bucket = BLK_REQUEST_BYTES_BOUNDS.partition_point(|&bound| bound < bytes);
        sizes[bucket].fetch_add(1, Ordering::Relaxed);
    }
}

struct PendingFlush {
    q_idx: usize,
    head: u16,
    status_addr: u64,
    target_epoch: u64,
}

struct CompletedFlush {
    head: u16,
    status_addr: u64,
    status: u8,
}

struct FlushQueueState {
    pending: Vec<PendingFlush>,
    /// True while `vmm-blk-flush` is running a host sync or delivering completions.
    in_flight: bool,
}

struct BlkQueueState {
    queue: Option<VirtQueue>,
    mem: Option<Arc<GuestMemory>>,
    irq: Option<IrqLine>,
    kicked: bool,
    worker_parked: bool,
    /// Flushes completed by `vmm-blk-flush` awaiting used-ring push by `vmm-blk-io-{q}`.
    completed_flushes: Vec<CompletedFlush>,
}

struct BlkQueueSlot {
    state: Mutex<BlkQueueState>,
    cv: Condvar,
    /// Lock-free hint checked by `vmm-blk-io-{q}` so read/write batches pay zero mutex locks.
    has_completed_flushes: AtomicBool,
    /// True once `queue_ready` / `handle_queue` has attached the ring and spawned the worker;
    /// cleared on `reset`. Gates `FastQueueKick` so kicks never bypass initial setup.
    worker_ready: AtomicBool,
    /// Dekker-ordered handshake with `kicked_fast` so kicking an awake/spinning
    /// worker is a single atomic store without taking `slot.state` or calling `cv.notify_one()`.
    worker_parked_fast: AtomicBool,
    kicked_fast: AtomicBool,
}

struct BlkShared {
    file: File,
    read_only: bool,
    /// The disk's size in 512-byte sectors (updated atomically on live online grow):
    /// a discard/write-zeroes segment past it fails.
    capacity_sectors: AtomicU64,
    /// Config generation counter incremented on live capacity grow so the guest
    /// virtio-blk driver re-reads config space on `VIRTIO_MMIO_INTERRUPT_CONFIG_CHANGE`.
    config_generation: AtomicU32,
    /// IRQ line set in `attach()` so online disk growth can raise a config-change IRQ.
    irq: Mutex<Option<IrqLine>>,
    /// 20-byte NUL-padded device ID returned by `VIRTIO_BLK_T_GET_ID`.
    disk_id: [u8; 20],
    /// How guest flushes (and the device's own) reach the host disk.
    flush: FlushPolicy,
    metrics: Arc<BlkMetrics>,
    /// Per-virtqueue state (`VIRTIO_BLK_F_MQ`), each served by its own `vmm-blk-io-{q}` worker.
    queues: Vec<BlkQueueSlot>,
    /// Shared write/flush epochs across all queues so parallel `preadv`/`pwritev` on
    /// every queue never stall behind `fsync`/`F_BARRIERFSYNC`, while flushes remain strictly
    /// crash-consistent and clean flushes still elide at zero cost.
    write_epoch: AtomicU64,
    flushed_epoch: AtomicU64,
    /// Dedicated async flush queue served by `vmm-blk-flush` (coalesces cross-queue flushes
    /// without blocking any `vmm-blk-io-{q}` worker thread).
    flush_queue: Mutex<FlushQueueState>,
    flush_cv: Condvar,
    /// Proactive UBC dirty-write pacing: once un-synced host writes cross this
    /// threshold (and either the post-sync cooldown elapsed or writes hit 2x),
    /// wake `vmm-blk-flush` (when idle) to issue a non-barrier `fsync` so
    /// macOS's Unified Buffer Cache never piles up hundreds of MiB behind the
    /// next foreground `F_BARRIERFSYNC` journal commit, without head-of-line
    /// blocking active foreground `jbd2` commits.
    proactive_flush_bytes: u64,
    proactive_flush_cooldown_ms: u64,
    flush_coalesce_burst_window_ms: u64,
    flush_coalesce_wait_us: u64,
    created_at: Instant,
    /// Milliseconds since `created_at` (+1 so 0 means "no host sync yet") when
    /// the last host sync (`flush` or `drain_ubc`) completed.
    last_host_sync_ms: AtomicU64,
    unflushed_write_bytes: AtomicU64,
    proactive_flush_requested: AtomicBool,
    /// True for throwaway ephemeral disks deleted right after VM exit: skips host fsync/flush.
    ephemeral: AtomicBool,
    paused: AtomicBool,
    shutdown: AtomicBool,
}

pub struct VirtioBlk {
    read_only: bool,
    num_queues: usize,
    shared: Arc<BlkShared>,
    worker_handles: Vec<Option<thread::JoinHandle<()>>>,
    flush_handle: Option<thread::JoinHandle<()>>,
}

/// Maximum ext4 disk size without 64-bit block numbers (16 TiB).
const BLK_MAX_ONLINE_GROW_BYTES: u64 = 16u64 << 40;

/// Cloneable handle for safely growing an attached `VirtioBlk` backing file
/// online (sparse `ftruncate` + atomic capacity update + virtio config-change IRQ).
#[derive(Clone)]
pub struct BlkResizeHandle {
    shared: Arc<BlkShared>,
}

impl BlkResizeHandle {
    /// Current capacity of the virtio-blk device in bytes.
    pub fn capacity_bytes(&self) -> u64 {
        self.shared.capacity_sectors.load(Ordering::Acquire) * 512
    }

    /// Grow the backing file to `new_bytes` (must be strictly larger, 4 KiB-aligned,
    /// writable, and <= 16 TiB), update virtio-blk config space, bump
    /// `config_generation`, and raise `VIRTIO_MMIO_INTERRUPT_CONFIG_CHANGE` so
    /// Linux's `virtio_blk` driver sees the new block device size immediately.
    pub fn grow(&self, new_bytes: u64) -> std::io::Result<u64> {
        if self.shared.read_only {
            return Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "cannot grow a read-only virtio-blk disk",
            ));
        }
        if new_bytes == 0
            || !new_bytes.is_multiple_of(4096)
            || new_bytes > BLK_MAX_ONLINE_GROW_BYTES
        {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                format!("new disk size {new_bytes} must be 4 KiB-aligned and <= 16 TiB"),
            ));
        }
        let current_bytes = self.capacity_bytes();
        if new_bytes <= current_bytes {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidInput,
                format!("disk cannot be shrunk or unchanged ({current_bytes} -> {new_bytes})"),
            ));
        }
        let fd = self.shared.file.as_raw_fd();
        if unsafe { libc::ftruncate(fd, new_bytes as libc::off_t) } != 0 {
            return Err(std::io::Error::last_os_error());
        }
        self.shared
            .capacity_sectors
            .store(new_bytes / 512, Ordering::Release);
        self.shared
            .config_generation
            .fetch_add(1, Ordering::Release);
        if let Some(irq) = self.shared.irq.lock().unwrap().as_ref() {
            irq.raise_config_change();
        }
        Ok(new_bytes)
    }
}

/// Default multi-queue count offered via `VIRTIO_BLK_F_MQ`. Eight queues per
/// Virtio-MMIO block device saturate Apple Silicon NVMe queue depth while
/// halving thread count, doubling per-queue batching, and halving Linux's
/// `virtio_mmio` `vm_interrupt` per-IRQ queue scan compared to 16 queues on a
/// single shared SPI.
pub const BLK_DEFAULT_QUEUES: usize = 8;

/// Trigger a background UBC `fsync(2)` drain on `vmm-blk-flush` once this many
/// bytes of guest writes accumulate since the last host sync (subject to
/// `BLK_PROACTIVE_FLUSH_COOLDOWN_MS`, overridden at 2x = 256 MiB). Keeps macOS
/// UBC dirty backlogs bounded while avoiding head-of-line-blocking proactive
/// `fsync` storms in front of active foreground `jbd2` commits on 16-vCPU rigs.
const BLK_PROACTIVE_FLUSH_BYTES: u64 = 128 * 1024 * 1024;
const BLK_PROACTIVE_FLUSH_COOLDOWN_MS: u64 = 250;
/// On `DiskFlush::Fsync`, foreground guest flushes already run the exact same
/// `fsync(2)` as a proactive UBC drain. Back off proactive drains while
/// foreground flushes are active (8x cooldown = 2 s, 4x emergency watermark =
/// 512 MiB) so background drains only fire during pure streaming writes without
/// guest flushes instead of head-of-line blocking active jbd2/BoltDB commits.
const BLK_PROACTIVE_FSYNC_COOLDOWN_MULT: u64 = 8;
const BLK_PROACTIVE_FSYNC_EMERGENCY_MULT: u64 = 4;
/// Adaptive flush burst micro-coalescing: when the disk is idle (no host sync
/// within `BLK_FLUSH_BURST_WINDOW_MS`), foreground `VIRTIO_BLK_T_FLUSH` runs
/// immediately (0 us delay). When already inside a high-frequency flush burst,
/// wait up to `BLK_FLUSH_COALESCE_WAIT_US` (or until
/// `BLK_FLUSH_COALESCE_MAX_BATCH` flushes queue up) to coalesce concurrent
/// commits across virtqueues into a single host sync.
const BLK_FLUSH_BURST_WINDOW_MS: u64 = 25;
const BLK_FLUSH_COALESCE_WAIT_US: u64 = 1_500;
const BLK_FLUSH_COALESCE_MAX_BATCH: usize = 8;

impl BlkShared {
    #[inline]
    fn record_host_sync_completed(&self) {
        let now_ms = (self.created_at.elapsed().as_millis() as u64).saturating_add(1);
        self.last_host_sync_ms.store(now_ms, Ordering::Release);
    }

    #[inline]
    fn in_flush_burst(&self) -> bool {
        if self.flush_coalesce_burst_window_ms == 0 {
            return false;
        }
        let last = self.last_host_sync_ms.load(Ordering::Acquire);
        if last == 0 {
            return false;
        }
        let now_ms = (self.created_at.elapsed().as_millis() as u64).saturating_add(1);
        now_ms.saturating_sub(last) <= self.flush_coalesce_burst_window_ms
    }

    #[inline]
    fn proactive_drain_due(&self, unflushed: u64) -> bool {
        if self.proactive_flush_bytes == 0 || unflushed < self.proactive_flush_bytes {
            return false;
        }
        if self.proactive_flush_cooldown_ms == 0 {
            return true;
        }
        let (cooldown_ms, emergency_mult) = if self.flush.mode() == DiskFlush::Fsync {
            (
                self.proactive_flush_cooldown_ms
                    .saturating_mul(BLK_PROACTIVE_FSYNC_COOLDOWN_MULT),
                BLK_PROACTIVE_FSYNC_EMERGENCY_MULT,
            )
        } else {
            (self.proactive_flush_cooldown_ms, 2)
        };
        // Emergency high-water mark (2x = 256 MiB on Barrier/Full, 4x = 512 MiB
        // on Fsync): drain even inside the cooldown window if writes are
        // streaming without guest flushes.
        if unflushed >= self.proactive_flush_bytes.saturating_mul(emergency_mult) {
            return true;
        }
        let last = self.last_host_sync_ms.load(Ordering::Acquire);
        if last == 0 {
            return true;
        }
        let now_ms = (self.created_at.elapsed().as_millis() as u64).saturating_add(1);
        now_ms.saturating_sub(last) >= cooldown_ms
    }
}

const VIRTIO_BLK_F_SEG_MAX: u64 = 1 << 2;
const VIRTIO_BLK_F_RO: u64 = 1 << 5;
const VIRTIO_BLK_F_BLK_SIZE: u64 = 1 << 6;
const VIRTIO_BLK_F_FLUSH: u64 = 1 << 9;
const VIRTIO_BLK_F_MQ: u64 = 1 << 12;
const VIRTIO_BLK_F_DISCARD: u64 = 1 << 13;
const VIRTIO_BLK_F_WRITE_ZEROES: u64 = 1 << 14;

/// Host iovecs one block request is read or written with (one preadv or
/// pwritev); a request with more data descriptors takes one call each.
const BLK_IOVECS: usize = 64;
/// Data segments per request the device offers (`VIRTIO_BLK_F_SEG_MAX`).
/// Without it Linux sends one segment per request, so a write-out of
/// scattered page-cache pages is a request per 4 KiB page: 16 x 128 MiB of
/// random buffered writes and their fsync were 522,860 write requests and
/// 3.5-3.6 s, with 62 segments 10,210 requests and 0.9-1.1 s (4 runs each,
/// boots interleaved); a 1 GiB sequential read 2,700-2,960 requests against
/// 294-302. With the header and status a full request is 64 descriptors,
/// which indirect descriptors (`VIRTIO_RING_F_INDIRECT_DESC`) keep to one
/// ring entry.
const BLK_SEG_MAX: u32 = 62;
const _: () = assert!(BLK_SEG_MAX as usize <= BLK_IOVECS);

const VIRTIO_BLK_T_IN: u32 = 0;
const VIRTIO_BLK_T_OUT: u32 = 1;
const VIRTIO_BLK_T_FLUSH: u32 = 4;
const VIRTIO_BLK_T_GET_ID: u32 = 8;
const VIRTIO_BLK_T_DISCARD: u32 = 11;
const VIRTIO_BLK_T_WRITE_ZEROES: u32 = 13;
const VIRTIO_BLK_WRITE_ZEROES_FLAG_UNMAP: u32 = 1 << 0;

fn blk_data_direction_valid(req_type: u32, data_descs: &[DescBuf]) -> bool {
    match req_type {
        // Block reads and ID strings write into guest memory.
        VIRTIO_BLK_T_IN | VIRTIO_BLK_T_GET_ID => data_descs.iter().all(|d| d.is_write),
        // Block writes, discard, and write-zeroes tables read from guest memory.
        VIRTIO_BLK_T_OUT | VIRTIO_BLK_T_DISCARD | VIRTIO_BLK_T_WRITE_ZEROES => {
            data_descs.iter().all(|d| !d.is_write)
        }
        // Flush carries no data payload. Unknown commands are rejected before direction matters.
        VIRTIO_BLK_T_FLUSH => data_descs.is_empty(),
        _ => true,
    }
}

fn write_zero_bytes(file: &File, mut off: u64, mut len: u64) -> std::io::Result<()> {
    static ZEROS: [u8; 64 * 1024] = [0u8; 64 * 1024];
    while len > 0 {
        let chunk = (len as usize).min(ZEROS.len());
        file.write_all_at(&ZEROS[..chunk], off)?;
        off += chunk as u64;
        len -= chunk as u64;
    }
    Ok(())
}

/// Zero `[byte_off .. byte_off + byte_len)` on `file`, punching APFS holes on
/// 4 KiB-aligned interior blocks when `may_unmap` is set and zero-writing any
/// unaligned edges so the range always reads back as exact zeroes.
fn blk_write_zeroes(
    file: &File,
    fd: std::os::fd::RawFd,
    byte_off: u64,
    byte_len: u64,
    may_unmap: bool,
) -> std::io::Result<u64> {
    if byte_len == 0 {
        return Ok(0);
    }
    const APFS_BLOCK: u64 = 4096;
    if may_unmap
        && let Some(aligned_start) = byte_off
            .checked_add(APFS_BLOCK - 1)
            .map(|v| v & !(APFS_BLOCK - 1))
        && let Some(end) = byte_off.checked_add(byte_len)
    {
        let aligned_end = end & !(APFS_BLOCK - 1);
        if aligned_end > aligned_start {
            let inner_len = aligned_end - aligned_start;
            let punched = darwin_punch_hole(fd, aligned_start, inner_len);
            if punched == inner_len {
                if aligned_start > byte_off {
                    write_zero_bytes(file, byte_off, aligned_start - byte_off)?;
                }
                if end > aligned_end {
                    write_zero_bytes(file, aligned_end, end - aligned_end)?;
                }
                return Ok(punched);
            }
        }
    }
    write_zero_bytes(file, byte_off, byte_len)?;
    Ok(0)
}

/// The bytes one discard segment covers, `(offset, length)`, or `None` when
/// it overflows or ends past the disk's `capacity_sectors`: the request then
/// fails with an I/O error, and nothing of it is punched.
fn discard_segment_bytes(seg_sec: u64, num_sec: u32, capacity_sectors: u64) -> Option<(u64, u64)> {
    let end = seg_sec.checked_add(u64::from(num_sec))?;
    if end > capacity_sectors {
        return None;
    }
    Some((
        seg_sec.checked_mul(512)?,
        u64::from(num_sec).checked_mul(512)?,
    ))
}

#[cfg(target_vendor = "apple")]
fn darwin_punch_hole(fd: std::os::fd::RawFd, byte_off: u64, byte_len: u64) -> u64 {
    const APFS_BLOCK: u64 = 4096;
    // Whole blocks inside the range only; a range whose arithmetic would
    // overflow punches nothing (a guest chooses these numbers).
    let Some(aligned_start) = byte_off
        .checked_add(APFS_BLOCK - 1)
        .map(|v| v & !(APFS_BLOCK - 1))
    else {
        return 0;
    };
    let Some(end) = byte_off.checked_add(byte_len) else {
        return 0;
    };
    let aligned_end = end & !(APFS_BLOCK - 1);
    if aligned_end <= aligned_start {
        return 0;
    }
    let punch_len = aligned_end - aligned_start;
    let mut ph = libc::fpunchhole_t {
        fp_flags: 0,
        reserved: 0,
        fp_offset: aligned_start as libc::off_t,
        fp_length: punch_len as libc::off_t,
    };
    let rc = unsafe { libc::fcntl(fd, libc::F_PUNCHHOLE, &mut ph) };
    if rc == 0 { punch_len } else { 0 }
}

#[cfg(not(target_vendor = "apple"))]
fn darwin_punch_hole(_fd: std::os::fd::RawFd, _byte_off: u64, _byte_len: u64) -> u64 {
    0
}

fn coalesce_discard_ranges(ranges: &mut Vec<(u64, u64)>) {
    if ranges.len() <= 1 {
        return;
    }
    ranges.sort_unstable_by_key(|&(off, len)| (off, len));
    let mut write = 0usize;
    for read in 1..ranges.len() {
        let (cur_off, cur_len) = ranges[write];
        let (next_off, next_len) = ranges[read];
        let cur_end = cur_off.saturating_add(cur_len);
        if next_off <= cur_end {
            let next_end = next_off.saturating_add(next_len);
            if next_end > cur_end {
                ranges[write].1 = next_end - cur_off;
            }
        } else {
            write += 1;
            ranges[write] = (next_off, next_len);
        }
    }
    ranges.truncate(write + 1);
}

impl FastQueueKick for BlkShared {
    fn try_kick(&self, q_idx: usize) -> bool {
        let Some(slot) = self.queues.get(q_idx) else {
            return false;
        };
        if !slot.worker_ready.load(Ordering::Acquire) {
            return false;
        }
        slot.kicked_fast.store(true, Ordering::SeqCst);
        if !slot.worker_parked_fast.load(Ordering::SeqCst) {
            return true;
        }
        {
            let mut st = slot.state.lock().unwrap();
            st.kicked = true;
        }
        slot.cv.notify_one();
        true
    }
}

/// Complete a vectored `preadv(2)` retry-safely across `EINTR` and short reads.
fn preadv_exact(
    fd: std::os::fd::RawFd,
    iovecs: &mut [libc::iovec],
    expected: usize,
    mut offset: u64,
) -> bool {
    let mut cur = 0usize;
    let mut remaining = expected;
    while cur < iovecs.len() {
        let rc = unsafe {
            libc::preadv(
                fd,
                iovecs[cur..].as_ptr(),
                (iovecs.len() - cur) as libc::c_int,
                offset as libc::off_t,
            )
        };
        if rc < 0 {
            if std::io::Error::last_os_error().kind() == std::io::ErrorKind::Interrupted {
                continue;
            }
            return false;
        }
        let n = rc as usize;
        if n == remaining {
            return true;
        }
        if n == 0 {
            return false;
        }
        remaining = remaining.saturating_sub(n);
        offset += n as u64;
        let mut adv = n;
        while cur < iovecs.len() && adv >= iovecs[cur].iov_len {
            adv -= iovecs[cur].iov_len;
            cur += 1;
        }
        if adv > 0 && cur < iovecs.len() {
            iovecs[cur].iov_base = unsafe { (iovecs[cur].iov_base as *mut u8).add(adv).cast() };
            iovecs[cur].iov_len -= adv;
        }
    }
    remaining == 0
}

/// Complete a vectored `pwritev(2)` retry-safely across `EINTR` and short writes.
fn pwritev_exact(
    fd: std::os::fd::RawFd,
    iovecs: &mut [libc::iovec],
    expected: usize,
    mut offset: u64,
) -> bool {
    let mut cur = 0usize;
    let mut remaining = expected;
    while cur < iovecs.len() {
        let rc = unsafe {
            libc::pwritev(
                fd,
                iovecs[cur..].as_ptr(),
                (iovecs.len() - cur) as libc::c_int,
                offset as libc::off_t,
            )
        };
        if rc < 0 {
            if std::io::Error::last_os_error().kind() == std::io::ErrorKind::Interrupted {
                continue;
            }
            return false;
        }
        let n = rc as usize;
        if n == remaining {
            return true;
        }
        if n == 0 {
            return false;
        }
        remaining = remaining.saturating_sub(n);
        offset += n as u64;
        let mut adv = n;
        while cur < iovecs.len() && adv >= iovecs[cur].iov_len {
            adv -= iovecs[cur].iov_len;
            cur += 1;
        }
        if adv > 0 && cur < iovecs.len() {
            iovecs[cur].iov_base = unsafe { (iovecs[cur].iov_base as *mut u8).add(adv).cast() };
            iovecs[cur].iov_len -= adv;
        }
    }
    remaining == 0
}

fn run_blk_flush_loop(shared: Arc<BlkShared>) {
    unsafe {
        libc::pthread_set_qos_class_self_np(libc::qos_class_t::QOS_CLASS_USER_INTERACTIVE, 0);
    }
    let fd = shared.file.as_raw_fd();
    let mut batch: Vec<PendingFlush> = Vec::with_capacity(32);

    loop {
        batch.clear();
        let mut proactive = false;
        {
            let mut fq = shared.flush_queue.lock().unwrap();
            while fq.pending.is_empty()
                && !shared.proactive_flush_requested.load(Ordering::Acquire)
                && !shared.shutdown.load(Ordering::Relaxed)
            {
                fq = shared.flush_cv.wait(fq).unwrap();
            }
            if shared.shutdown.load(Ordering::Relaxed) {
                return;
            }
            if !fq.pending.is_empty() {
                if shared.flush_coalesce_wait_us > 0
                    && fq.pending.len() < BLK_FLUSH_COALESCE_MAX_BATCH
                    && shared.in_flush_burst()
                    && !shared.ephemeral.load(Ordering::Relaxed)
                    && !shared.paused.load(Ordering::Acquire)
                {
                    let deadline =
                        Instant::now() + Duration::from_micros(shared.flush_coalesce_wait_us);
                    while fq.pending.len() < BLK_FLUSH_COALESCE_MAX_BATCH
                        && !shared.shutdown.load(Ordering::Relaxed)
                        && !shared.paused.load(Ordering::Acquire)
                    {
                        let Some(rem) = deadline.checked_duration_since(Instant::now()) else {
                            break;
                        };
                        if rem.is_zero() {
                            break;
                        }
                        let (next_fq, res) = shared.flush_cv.wait_timeout(fq, rem).unwrap();
                        fq = next_fq;
                        if res.timed_out() {
                            break;
                        }
                    }
                }
                if shared.shutdown.load(Ordering::Relaxed) {
                    return;
                }
                std::mem::swap(&mut batch, &mut fq.pending);
                shared
                    .proactive_flush_requested
                    .store(false, Ordering::Relaxed);
            } else {
                shared
                    .proactive_flush_requested
                    .store(false, Ordering::Release);
                proactive = true;
            }
            fq.in_flight = true;
        }

        if proactive {
            if !shared.ephemeral.load(Ordering::Relaxed)
                && !shared.read_only
                && !shared.paused.load(Ordering::Acquire)
                && shared.proactive_drain_due(shared.unflushed_write_bytes.load(Ordering::Relaxed))
            {
                shared.unflushed_write_bytes.store(0, Ordering::Relaxed);
                let sync_epoch = shared.write_epoch.load(Ordering::Acquire);
                if shared.flushed_epoch.load(Ordering::Acquire) < sync_epoch {
                    let began = Instant::now();
                    let ok = shared.flush.drain_ubc(fd).is_ok();
                    shared.metrics.record_proactive_flush(began.elapsed());
                    shared.record_host_sync_completed();
                    // Only advance `flushed_epoch` when the configured flush policy is
                    // already plain `Fsync`. `Barrier` and `Full` still require their
                    // drive-level ordering barrier on the next guest `VIRTIO_BLK_T_FLUSH`,
                    // which now hits an almost-clean UBC and completes rapidly.
                    if ok && shared.flush.mode() == DiskFlush::Fsync {
                        shared
                            .flushed_epoch
                            .fetch_max(sync_epoch, Ordering::Release);
                    }
                }
            }
            let mut fq = shared.flush_queue.lock().unwrap();
            fq.in_flight = false;
            if fq.pending.is_empty() {
                shared.flush_cv.notify_all();
            }
            continue;
        }

        // Coalesce every queued flush across all virtqueues into at most one host sync.
        let max_target = batch.iter().map(|p| p.target_epoch).max().unwrap_or(0);
        let status = if shared.ephemeral.load(Ordering::Relaxed)
            || shared.flushed_epoch.load(Ordering::Acquire) >= max_target
        {
            0u8
        } else {
            // Snapshot write_epoch BEFORE starting host sync so concurrent pwritev calls
            // that complete after sync begins are never falsely marked durable.
            shared.unflushed_write_bytes.store(0, Ordering::Relaxed);
            let sync_epoch = shared.write_epoch.load(Ordering::Acquire).max(max_target);
            let began = Instant::now();
            let ok = shared.flush.flush(fd).is_ok();
            shared.metrics.record_flush_sync(began.elapsed());
            shared.record_host_sync_completed();
            // Clear any proactive drain request that raced with this real host
            // sync so the next loop iteration never launches an immediate
            // back-to-back proactive fsync ahead of foreground guest flushes.
            shared
                .proactive_flush_requested
                .store(false, Ordering::Release);
            if ok {
                shared
                    .flushed_epoch
                    .fetch_max(sync_epoch, Ordering::Release);
                0u8
            } else {
                1u8
            }
        };

        // Return each completion to its originating virtqueue (at most one lock per queue).
        for (q_idx, slot) in shared.queues.iter().enumerate() {
            if !batch.iter().any(|p| p.q_idx == q_idx) {
                continue;
            }
            let should_notify = {
                let mut st = slot.state.lock().unwrap();
                for p in &batch {
                    if p.q_idx == q_idx {
                        st.completed_flushes.push(CompletedFlush {
                            head: p.head,
                            status_addr: p.status_addr,
                            status,
                        });
                    }
                }
                slot.has_completed_flushes.store(true, Ordering::Release);
                st.kicked = true;
                st.worker_parked
            };
            if should_notify {
                slot.cv.notify_one();
            }
        }

        {
            let mut fq = shared.flush_queue.lock().unwrap();
            fq.in_flight = false;
            if fq.pending.is_empty() {
                shared.flush_cv.notify_all();
            }
        }
    }
}

fn run_blk_io_loop(shared: Arc<BlkShared>, q_idx: usize) {
    unsafe {
        libc::pthread_set_qos_class_self_np(libc::qos_class_t::QOS_CLASS_USER_INTERACTIVE, 0);
    }
    let mut q_local: Option<VirtQueue> = None;
    let mut pending_flushes: Vec<(u16, u64)> = Vec::with_capacity(16);
    let mut local_completed_flushes: Vec<CompletedFlush> = Vec::with_capacity(16);
    let mut bufs: Vec<DescBuf> = Vec::with_capacity(BLK_IOVECS + 2);
    let slot = &shared.queues[q_idx];

    loop {
        if shared.shutdown.load(Ordering::Relaxed) {
            return;
        }
        let (mem, irq) = {
            let mut st = slot.state.lock().unwrap();
            if let (Some(lq), Some(sq)) = (q_local.as_ref(), st.queue.as_mut()) {
                sq.next_avail = lq.next_avail;
                sq.next_used = lq.next_used;
            }
            st.worker_parked = true;
            slot.worker_parked_fast.store(true, Ordering::SeqCst);
            slot.cv.notify_all();
            while (shared.paused.load(Ordering::Acquire)
                || (!st.kicked
                    && !slot.kicked_fast.swap(false, Ordering::SeqCst)
                    && st.completed_flushes.is_empty()))
                && !shared.shutdown.load(Ordering::Relaxed)
            {
                if !shared.paused.load(Ordering::Relaxed)
                    && let (Some(mem), Some(q)) = (st.mem.as_ref(), q_local.as_ref())
                    && q.ready
                    && q.has_avail(mem)
                {
                    break;
                }
                // The drain loop rearms guest notifications, fences, and rechecks
                // the ring. QueueNotify and async flush completions record under this mutex.
                st = slot.cv.wait(st).unwrap();
            }
            if shared.shutdown.load(Ordering::Relaxed) {
                return;
            }
            st.kicked = false;
            slot.kicked_fast.store(false, Ordering::Relaxed);
            st.worker_parked = false;
            slot.worker_parked_fast.store(false, Ordering::Release);
            if let Some(ref updated) = st.queue {
                match q_local {
                    Some(ref mut lq) => {
                        if lq.desc_addr != updated.desc_addr
                            || lq.avail_addr != updated.avail_addr
                            || !lq.ready
                        {
                            *lq = updated.clone();
                        } else {
                            lq.ready = updated.ready;
                            lq.size = updated.size;
                            lq.event_idx = updated.event_idx;
                            lq.next_used = updated.next_used;
                        }
                    }
                    None => q_local = Some(updated.clone()),
                }
            } else {
                q_local = None;
            }
            (st.mem.clone(), st.irq.clone())
        };

        let (Some(mem), Some(irq), Some(ref mut q)) = (mem, irq, q_local.as_mut()) else {
            continue;
        };
        if !q.ready {
            continue;
        }

        q.set_no_notify(&mem, true);
        let fd = shared.file.as_raw_fd();
        let mut iovecs: [libc::iovec; BLK_IOVECS] = [libc::iovec {
            iov_base: std::ptr::null_mut(),
            iov_len: 0,
        }; BLK_IOVECS];
        let mut used_batch = [(0u16, 0u32); 64];
        let mut discard_ranges: Vec<(u64, u64)> = Vec::new();
        let mut zero_ranges: Vec<(u64, u64, bool)> = Vec::new();
        let mut wake_ops = 0u64;

        loop {
            let old_used = q.next_used;
            let mut used_any = false;
            let mut n_used = 0usize;
            let mut batch_read_ops = 0u64;
            let mut batch_read_bytes = 0u64;
            let mut batch_write_ops = 0u64;
            let mut batch_write_bytes = 0u64;
            let mut batch_flush_completions = 0u64;
            let mut local_read_sizes = [0u64; BLK_REQUEST_BYTES_BOUNDS.len() + 1];
            let mut local_write_sizes = [0u64; BLK_REQUEST_BYTES_BOUNDS.len() + 1];
            pending_flushes.clear();

            if slot.has_completed_flushes.swap(false, Ordering::AcqRel) {
                let mut st = slot.state.lock().unwrap();
                local_completed_flushes.append(&mut st.completed_flushes);
            }
            for cf in local_completed_flushes.drain(..) {
                if let Some(st) = mem.write_slice(cf.status_addr, 1) {
                    st[0] = cf.status;
                }
                used_batch[n_used] = (cf.head, 1);
                n_used += 1;
                used_any = true;
                batch_flush_completions += 1;
                if n_used == used_batch.len() {
                    q.push_used_batch(&mem, &used_batch[..n_used]);
                    n_used = 0;
                }
            }

            while !shared.paused.load(Ordering::Acquire) {
                let Some(head) = q.pop_into(&mem, &mut bufs) else {
                    break;
                };
                if bufs.len() < 2 {
                    used_batch[n_used] = (head, 0);
                    n_used += 1;
                    used_any = true;
                    if n_used == used_batch.len() {
                        q.push_used_batch(&mem, &used_batch[..n_used]);
                        n_used = 0;
                    }
                    continue;
                }
                let hdr_desc = bufs[0];
                let status_desc = *bufs.last().unwrap();
                let data_descs = &bufs[1..bufs.len() - 1];
                let header_status_valid = !hdr_desc.is_write
                    && hdr_desc.len >= 16
                    && status_desc.is_write
                    && status_desc.len >= 1;
                let mut status: u8 = 0;
                let mut written: u32 = 1;

                if !header_status_valid {
                    status = 1;
                } else if let Some(hdr) = mem.read_slice(hdr_desc.addr, 16) {
                    let req_type = u32::from_le_bytes(hdr[0..4].try_into().unwrap());
                    if !blk_data_direction_valid(req_type, data_descs) {
                        status = 1;
                    }
                    let sector = u64::from_le_bytes(hdr[8..16].try_into().unwrap());
                    let mut byte_off = sector.saturating_mul(512);
                    match req_type {
                        VIRTIO_BLK_T_IN if status == 0 => {
                            let mut total = 0u64;
                            if data_descs.len() > 1 && data_descs.len() <= iovecs.len() {
                                let mut expected = 0usize;
                                let mut ok = true;
                                for (i, d) in data_descs.iter().enumerate() {
                                    if let Some(ptr) = mem.translate(d.addr, d.len as usize) {
                                        iovecs[i] = libc::iovec {
                                            iov_base: ptr.cast(),
                                            iov_len: d.len as usize,
                                        };
                                        expected += d.len as usize;
                                    } else {
                                        ok = false;
                                        break;
                                    }
                                }
                                if ok {
                                    if preadv_exact(
                                        fd,
                                        &mut iovecs[..data_descs.len()],
                                        expected,
                                        byte_off,
                                    ) {
                                        total = expected as u64;
                                        written += expected as u32;
                                    } else {
                                        status = 1;
                                    }
                                } else {
                                    status = 1;
                                }
                            } else {
                                for d in data_descs {
                                    if let Some(dst) = mem.write_slice(d.addr, d.len as usize) {
                                        if shared.file.read_exact_at(dst, byte_off).is_err() {
                                            status = 1;
                                            break;
                                        }
                                        byte_off += d.len as u64;
                                        total += d.len as u64;
                                        written += d.len;
                                    } else {
                                        status = 1;
                                        break;
                                    }
                                }
                            }
                            batch_read_ops += 1;
                            batch_read_bytes += total;
                            let bucket =
                                BLK_REQUEST_BYTES_BOUNDS.partition_point(|&bound| bound < total);
                            local_read_sizes[bucket] += 1;
                        }
                        VIRTIO_BLK_T_OUT if status == 0 => {
                            if shared.read_only {
                                status = 1;
                            } else {
                                let mut total = 0u64;
                                if data_descs.len() > 1 && data_descs.len() <= iovecs.len() {
                                    let mut expected = 0usize;
                                    let mut ok = true;
                                    for (i, d) in data_descs.iter().enumerate() {
                                        if let Some(ptr) = mem.translate(d.addr, d.len as usize) {
                                            iovecs[i] = libc::iovec {
                                                iov_base: ptr.cast(),
                                                iov_len: d.len as usize,
                                            };
                                            expected += d.len as usize;
                                        } else {
                                            ok = false;
                                            break;
                                        }
                                    }
                                    if ok {
                                        if pwritev_exact(
                                            fd,
                                            &mut iovecs[..data_descs.len()],
                                            expected,
                                            byte_off,
                                        ) {
                                            total = expected as u64;
                                        } else {
                                            status = 1;
                                        }
                                    } else {
                                        status = 1;
                                    }
                                } else {
                                    for d in data_descs {
                                        if let Some(src) = mem.read_slice(d.addr, d.len as usize) {
                                            if shared.file.write_all_at(src, byte_off).is_err() {
                                                status = 1;
                                                break;
                                            }
                                            byte_off += d.len as u64;
                                            total += d.len as u64;
                                        } else {
                                            status = 1;
                                            break;
                                        }
                                    }
                                }
                                batch_write_ops += 1;
                                batch_write_bytes += total;
                                let bucket = BLK_REQUEST_BYTES_BOUNDS
                                    .partition_point(|&bound| bound < total);
                                local_write_sizes[bucket] += 1;
                            }
                        }
                        VIRTIO_BLK_T_FLUSH if status == 0 => {
                            // Coalesce concurrent flush barriers in the same batch!
                            pending_flushes.push((head, status_desc.addr));
                            continue;
                        }
                        VIRTIO_BLK_T_GET_ID if status == 0 => {
                            if let Some(first) = data_descs.first()
                                && let Some(dst) = mem.write_slice(first.addr, first.len as usize)
                            {
                                let n = dst.len().min(shared.disk_id.len());
                                dst[..n].copy_from_slice(&shared.disk_id[..n]);
                                written += n as u32;
                            }
                        }
                        VIRTIO_BLK_T_DISCARD if status == 0 => {
                            if shared.read_only {
                                status = 1;
                            } else {
                                // Every segment is checked before any is
                                // punched: one past the disk (or whose
                                // arithmetic overflows) fails the request
                                // and nothing of it is discarded.
                                discard_ranges.clear();
                                for d in data_descs {
                                    if let Some(raw) = mem.read_slice(d.addr, d.len as usize) {
                                        for seg in raw.as_chunks::<16>().0 {
                                            let seg_sec =
                                                u64::from_le_bytes(seg[0..8].try_into().unwrap());
                                            let num_sec =
                                                u32::from_le_bytes(seg[8..12].try_into().unwrap());
                                            match discard_segment_bytes(
                                                seg_sec,
                                                num_sec,
                                                shared.capacity_sectors.load(Ordering::Acquire),
                                            ) {
                                                Some(r) => discard_ranges.push(r),
                                                None => status = 1,
                                            }
                                        }
                                    }
                                }
                                let mut punched = 0u64;
                                if status == 0 {
                                    coalesce_discard_ranges(&mut discard_ranges);
                                    for &(off, len) in &discard_ranges {
                                        punched += darwin_punch_hole(fd, off, len);
                                    }
                                }
                                if punched > 0 {
                                    shared.write_epoch.fetch_add(1, Ordering::Release);
                                }
                                shared.metrics.discard_ops.fetch_add(1, Ordering::Relaxed);
                                shared
                                    .metrics
                                    .discarded_bytes
                                    .fetch_add(punched, Ordering::Relaxed);
                            }
                        }
                        VIRTIO_BLK_T_WRITE_ZEROES if status == 0 => {
                            if shared.read_only {
                                status = 1;
                            } else {
                                zero_ranges.clear();
                                for d in data_descs {
                                    if let Some(raw) = mem.read_slice(d.addr, d.len as usize) {
                                        for seg in raw.as_chunks::<16>().0 {
                                            let seg_sec =
                                                u64::from_le_bytes(seg[0..8].try_into().unwrap());
                                            let num_sec =
                                                u32::from_le_bytes(seg[8..12].try_into().unwrap());
                                            let seg_flags =
                                                u32::from_le_bytes(seg[12..16].try_into().unwrap());
                                            match discard_segment_bytes(
                                                seg_sec,
                                                num_sec,
                                                shared.capacity_sectors.load(Ordering::Acquire),
                                            ) {
                                                Some((off, len)) => zero_ranges.push((
                                                    off,
                                                    len,
                                                    seg_flags & VIRTIO_BLK_WRITE_ZEROES_FLAG_UNMAP
                                                        != 0,
                                                )),
                                                None => status = 1,
                                            }
                                        }
                                    }
                                }
                                let mut punched = 0u64;
                                let mut zeroed_total = 0u64;
                                if status == 0 {
                                    for &(off, len, unmap) in &zero_ranges {
                                        match blk_write_zeroes(&shared.file, fd, off, len, unmap) {
                                            Ok(p) => {
                                                punched += p;
                                                zeroed_total += len;
                                            }
                                            Err(_) => {
                                                status = 1;
                                                break;
                                            }
                                        }
                                    }
                                }
                                if zeroed_total > 0 {
                                    shared.write_epoch.fetch_add(1, Ordering::Release);
                                    shared.metrics.write_ops.fetch_add(1, Ordering::Relaxed);
                                    shared
                                        .metrics
                                        .write_bytes
                                        .fetch_add(zeroed_total, Ordering::Relaxed);
                                    if punched > 0 {
                                        shared
                                            .metrics
                                            .discarded_bytes
                                            .fetch_add(punched, Ordering::Relaxed);
                                    }
                                }
                            }
                        }
                        _ => {
                            if status == 0 {
                                status = 2;
                            }
                        }
                    }
                } else {
                    status = 1;
                }
                if status_desc.is_write
                    && status_desc.len >= 1
                    && let Some(st) = mem.write_slice(status_desc.addr, 1)
                {
                    st[0] = status;
                }
                used_batch[n_used] = (head, written);
                n_used += 1;
                used_any = true;
                if n_used == used_batch.len() {
                    q.push_used_batch(&mem, &used_batch[..n_used]);
                    n_used = 0;
                }
            }

            if n_used > 0 {
                q.push_used_batch(&mem, &used_batch[..n_used]);
                n_used = 0;
            }

            if batch_write_ops > 0 {
                // Publish one write_epoch advance per batch BEFORE checking or
                // enqueueing any flush barrier in this batch.
                shared.write_epoch.fetch_add(1, Ordering::Release);
            }

            if !pending_flushes.is_empty() {
                let n_flushes = pending_flushes.len() as u64;
                let target = shared.write_epoch.load(Ordering::Acquire);
                if shared.ephemeral.load(Ordering::Relaxed)
                    || shared.flushed_epoch.load(Ordering::Acquire) >= target
                {
                    shared
                        .metrics
                        .flush_ops
                        .fetch_add(n_flushes, Ordering::Relaxed);
                    // Clean or ephemeral flush: elide immediately on the I/O worker
                    // with zero host syscalls and zero thread handoff.
                    for &(fhead, fstatus_addr) in &pending_flushes {
                        if let Some(st) = mem.write_slice(fstatus_addr, 1) {
                            st[0] = 0;
                        }
                        used_batch[n_used] = (fhead, 1);
                        n_used += 1;
                        used_any = true;
                        batch_flush_completions += 1;
                        if n_used == used_batch.len() {
                            q.push_used_batch(&mem, &used_batch[..n_used]);
                            n_used = 0;
                        }
                    }
                    if n_used > 0 {
                        q.push_used_batch(&mem, &used_batch[..n_used]);
                    }
                } else {
                    // Hand dirty flushes off to `vmm-blk-flush` so this virtqueue worker
                    // immediately raises IRQs for completed reads/writes and keeps serving
                    // new I/O while the host sync runs (and coalesces cross-queue flushes).
                    let mut fq = shared.flush_queue.lock().unwrap();
                    for &(fhead, fstatus_addr) in &pending_flushes {
                        fq.pending.push(PendingFlush {
                            q_idx,
                            head: fhead,
                            status_addr: fstatus_addr,
                            target_epoch: target,
                        });
                    }
                    shared
                        .metrics
                        .flush_ops
                        .fetch_add(n_flushes, Ordering::Release);
                    shared.flush_cv.notify_one();
                }
            }

            if batch_write_bytes > 0
                && pending_flushes.is_empty()
                && !shared.read_only
                && !shared.ephemeral.load(Ordering::Relaxed)
                && shared.proactive_flush_bytes > 0
            {
                let unflushed = shared
                    .unflushed_write_bytes
                    .fetch_add(batch_write_bytes, Ordering::Relaxed)
                    .saturating_add(batch_write_bytes);
                if shared.proactive_drain_due(unflushed)
                    && shared
                        .proactive_flush_requested
                        .compare_exchange(false, true, Ordering::AcqRel, Ordering::Relaxed)
                        .is_ok()
                {
                    let fq = shared.flush_queue.lock().unwrap();
                    if !fq.in_flight {
                        shared.flush_cv.notify_one();
                    }
                }
            }

            if batch_read_ops > 0 {
                shared
                    .metrics
                    .read_ops
                    .fetch_add(batch_read_ops, Ordering::Relaxed);
                shared
                    .metrics
                    .read_bytes
                    .fetch_add(batch_read_bytes, Ordering::Relaxed);
                for (i, &c) in local_read_sizes.iter().enumerate() {
                    if c > 0 {
                        shared.metrics.read_sizes[i].fetch_add(c, Ordering::Relaxed);
                    }
                }
            }
            if batch_write_ops > 0 {
                shared
                    .metrics
                    .write_ops
                    .fetch_add(batch_write_ops, Ordering::Relaxed);
                shared
                    .metrics
                    .write_bytes
                    .fetch_add(batch_write_bytes, Ordering::Relaxed);
                for (i, &c) in local_write_sizes.iter().enumerate() {
                    if c > 0 {
                        shared.metrics.write_sizes[i].fetch_add(c, Ordering::Relaxed);
                    }
                }
            }

            if used_any {
                let batch_ops = batch_read_ops + batch_write_ops + batch_flush_completions;
                wake_ops = wake_ops.saturating_add(batch_ops.max(1));
                if q.guest_wants_irq_since(&mem, old_used) {
                    irq.raise_used_buffer();
                }
                continue;
            }

            // Brief bounded pure spin before parking: avoid thread::yield_now()
            // (swtch_pri Mach traps accounted for ~86% of active vmm-blk-io CPU
            // time on macOS under CI load), check Instant::now() only every 32
            // polls, and spin shorter after isolated single-op wakes while
            // absorbing active multi-op bursts without MMIO QueueNotify traps.
            let spin_limit = if wake_ops >= 2 {
                Duration::from_micros(30)
            } else {
                Duration::from_micros(4)
            };
            let spin_start = Instant::now();
            let mut got_work = false;
            let mut spin_i = 0u32;
            loop {
                if q.has_avail(&mem) || slot.has_completed_flushes.load(Ordering::Acquire) {
                    got_work = true;
                    break;
                }
                if shared.shutdown.load(Ordering::Relaxed) {
                    return;
                }
                if shared.paused.load(Ordering::Acquire) {
                    break;
                }
                spin_i = spin_i.wrapping_add(1);
                if (spin_i & 31) == 0 && spin_start.elapsed() >= spin_limit {
                    break;
                }
                std::hint::spin_loop();
            }
            if got_work {
                continue;
            }
            if shared.paused.load(Ordering::Acquire) {
                q.set_no_notify(&mem, false);
                break;
            }
            q.set_no_notify(&mem, false);
            if q.has_avail(&mem) || slot.has_completed_flushes.load(Ordering::Acquire) {
                q.set_no_notify(&mem, true);
                continue;
            }
            break;
        }
    }
}

impl VirtioBlk {
    pub fn new(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: DiskFlush,
    ) -> std::io::Result<Self> {
        Self::with_queues_and_id(
            file,
            read_only,
            metrics,
            flush,
            BLK_DEFAULT_QUEUES,
            "micropod-vmm-blk0",
        )
    }

    pub fn with_queues_and_id(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: DiskFlush,
        num_queues: usize,
        disk_id: &str,
    ) -> std::io::Result<Self> {
        Self::with_options(
            file,
            read_only,
            metrics,
            FlushPolicy::new(flush),
            num_queues,
            disk_id,
            BLK_PROACTIVE_FLUSH_BYTES,
            BLK_PROACTIVE_FLUSH_COOLDOWN_MS,
            BLK_FLUSH_BURST_WINDOW_MS,
            BLK_FLUSH_COALESCE_WAIT_US,
        )
    }

    #[cfg(test)]
    fn with_flush_policy(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: FlushPolicy,
    ) -> std::io::Result<Self> {
        Self::with_options(
            file,
            read_only,
            metrics,
            flush,
            BLK_DEFAULT_QUEUES,
            "micropod-vmm-blk0",
            BLK_PROACTIVE_FLUSH_BYTES,
            0,
            0,
            0,
        )
    }

    #[cfg(test)]
    fn with_flush_policy_and_proactive_bytes(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: FlushPolicy,
        proactive_flush_bytes: u64,
    ) -> std::io::Result<Self> {
        Self::with_options(
            file,
            read_only,
            metrics,
            flush,
            BLK_DEFAULT_QUEUES,
            "micropod-vmm-blk0",
            proactive_flush_bytes,
            0,
            0,
            0,
        )
    }

    #[cfg(test)]
    fn with_flush_policy_and_proactive_config(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: FlushPolicy,
        proactive_flush_bytes: u64,
        proactive_flush_cooldown_ms: u64,
    ) -> std::io::Result<Self> {
        Self::with_options(
            file,
            read_only,
            metrics,
            flush,
            BLK_DEFAULT_QUEUES,
            "micropod-vmm-blk0",
            proactive_flush_bytes,
            proactive_flush_cooldown_ms,
            0,
            0,
        )
    }

    #[cfg(test)]
    fn with_flush_coalesce_config(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: FlushPolicy,
        burst_window_ms: u64,
        coalesce_wait_us: u64,
    ) -> std::io::Result<Self> {
        Self::with_options(
            file,
            read_only,
            metrics,
            flush,
            BLK_DEFAULT_QUEUES,
            "micropod-vmm-blk0",
            0,
            0,
            burst_window_ms,
            coalesce_wait_us,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn with_options(
        file: File,
        read_only: bool,
        metrics: Arc<BlkMetrics>,
        flush: FlushPolicy,
        num_queues: usize,
        disk_id: &str,
        proactive_flush_bytes: u64,
        proactive_flush_cooldown_ms: u64,
        flush_coalesce_burst_window_ms: u64,
        flush_coalesce_wait_us: u64,
    ) -> std::io::Result<Self> {
        let len = file.metadata()?.len();
        let num_queues = num_queues.clamp(1, 16);
        let mut id_bytes = [0u8; 20];
        let src = disk_id.as_bytes();
        let n = src.len().min(id_bytes.len());
        id_bytes[..n].copy_from_slice(&src[..n]);
        let queues = (0..num_queues)
            .map(|_| BlkQueueSlot {
                state: Mutex::new(BlkQueueState {
                    queue: None,
                    mem: None,
                    irq: None,
                    kicked: false,
                    worker_parked: true,
                    completed_flushes: Vec::new(),
                }),
                cv: Condvar::new(),
                has_completed_flushes: AtomicBool::new(false),
                worker_ready: AtomicBool::new(false),
                worker_parked_fast: AtomicBool::new(true),
                kicked_fast: AtomicBool::new(false),
            })
            .collect();
        let worker_handles = (0..num_queues).map(|_| None).collect();
        Ok(Self {
            read_only,
            num_queues,
            shared: Arc::new(BlkShared {
                file,
                read_only,
                capacity_sectors: AtomicU64::new(len / 512),
                config_generation: AtomicU32::new(0),
                irq: Mutex::new(None),
                disk_id: id_bytes,
                flush,
                metrics,
                queues,
                // Start at write_epoch 1 > flushed_epoch 0 so the first guest flush
                // after open/reset/restore always runs a real host sync.
                write_epoch: AtomicU64::new(1),
                flushed_epoch: AtomicU64::new(0),
                flush_queue: Mutex::new(FlushQueueState {
                    pending: Vec::new(),
                    in_flight: false,
                }),
                flush_cv: Condvar::new(),
                proactive_flush_bytes,
                proactive_flush_cooldown_ms,
                flush_coalesce_burst_window_ms,
                flush_coalesce_wait_us,
                created_at: Instant::now(),
                last_host_sync_ms: AtomicU64::new(0),
                unflushed_write_bytes: AtomicU64::new(0),
                proactive_flush_requested: AtomicBool::new(false),
                ephemeral: AtomicBool::new(false),
                paused: AtomicBool::new(false),
                shutdown: AtomicBool::new(false),
            }),
            worker_handles,
            flush_handle: None,
        })
    }

    /// Mark this disk as ephemeral (deleted right after VM exit), skipping
    /// host `fsync`/`F_BARRIERFSYNC` on both guest flush requests and VM drop.
    pub fn with_ephemeral(self, ephemeral: bool) -> Self {
        self.shared.ephemeral.store(ephemeral, Ordering::Relaxed);
        self
    }

    /// Return a cloneable handle for live online disk growth.
    pub fn resize_handle(&self) -> BlkResizeHandle {
        BlkResizeHandle {
            shared: self.shared.clone(),
        }
    }

    fn ensure_worker_started(&mut self, q_idx: usize) {
        if !self.shared.ephemeral.load(Ordering::Relaxed) && self.flush_handle.is_none() {
            let shared = self.shared.clone();
            let handle = thread::Builder::new()
                .name("vmm-blk-flush".to_string())
                .spawn(move || run_blk_flush_loop(shared))
                .expect("spawn vmm-blk-flush worker");
            self.flush_handle = Some(handle);
        }
        if q_idx >= self.num_queues || self.worker_handles[q_idx].is_some() {
            return;
        }
        let shared = self.shared.clone();
        let handle = thread::Builder::new()
            .name(format!("vmm-blk-io-{q_idx}"))
            .spawn(move || run_blk_io_loop(shared, q_idx))
            .expect("spawn vmm-blk-io worker");
        self.worker_handles[q_idx] = Some(handle);
    }

    fn park_all_workers(&self) {
        self.shared.paused.store(true, Ordering::Release);
        for (q_idx, slot) in self.shared.queues.iter().enumerate() {
            let mut st = slot.state.lock().unwrap();
            slot.cv.notify_all();
            if self.worker_handles[q_idx].is_some() {
                while !st.worker_parked {
                    st = slot.cv.wait(st).unwrap();
                }
            }
        }
        // All I/O workers are parked, so no new flushes can enter flush_queue.
        // Wait for any already-popped flushes to finish their host sync and return
        // completions so no guest descriptor is ever dropped across pause/snapshot.
        if self.flush_handle.is_some() {
            self.shared
                .proactive_flush_requested
                .store(false, Ordering::Release);
            let mut fq = self.shared.flush_queue.lock().unwrap();
            self.shared.flush_cv.notify_all();
            while !fq.pending.is_empty() || fq.in_flight {
                fq = self.shared.flush_cv.wait(fq).unwrap();
            }
        }
        let mut used_batch = [(0u16, 0u32); 64];
        for slot in &self.shared.queues {
            let mut st = slot.state.lock().unwrap();
            slot.has_completed_flushes.store(false, Ordering::Release);
            let completed = std::mem::take(&mut st.completed_flushes);
            if completed.is_empty() {
                continue;
            }
            let (Some(mem), Some(irq)) = (st.mem.clone(), st.irq.clone()) else {
                continue;
            };
            let Some(sq) = st.queue.as_mut() else {
                continue;
            };
            let old_used = sq.next_used;
            let mut n_used = 0usize;
            for cf in completed {
                if let Some(byte) = mem.write_slice(cf.status_addr, 1) {
                    byte[0] = cf.status;
                }
                used_batch[n_used] = (cf.head, 1);
                n_used += 1;
                if n_used == used_batch.len() {
                    sq.push_used_batch(&mem, &used_batch[..n_used]);
                    n_used = 0;
                }
            }
            if n_used > 0 {
                sq.push_used_batch(&mem, &used_batch[..n_used]);
            }
            if sq.guest_wants_irq_since(&mem, old_used) {
                irq.raise_used_buffer();
            }
        }
    }
}

impl VirtioBackend for VirtioBlk {
    fn device_id(&self) -> u32 {
        2
    }
    fn features(&self) -> u64 {
        let mut f = VIRTIO_BLK_F_BLK_SIZE
            | VIRTIO_BLK_F_FLUSH
            | VIRTIO_BLK_F_SEG_MAX
            | VIRTIO_F_EVENT_IDX
            | VIRTIO_RING_F_INDIRECT_DESC;
        if self.num_queues > 1 {
            f |= VIRTIO_BLK_F_MQ;
        }
        if self.read_only {
            f |= VIRTIO_BLK_F_RO;
        } else {
            f |= VIRTIO_BLK_F_DISCARD | VIRTIO_BLK_F_WRITE_ZEROES;
        }
        f
    }
    fn num_queues(&self) -> usize {
        self.num_queues
    }
    fn queue_max_size(&self, _q: usize) -> u16 {
        256
    }
    fn config_generation(&self) -> u32 {
        self.shared.config_generation.load(Ordering::Acquire)
    }
    fn read_config(&self, offset: u64, data: &mut [u8]) {
        let mut cfg = [0u8; 60];
        let cap_sectors = self.shared.capacity_sectors.load(Ordering::Acquire);
        cfg[0..8].copy_from_slice(&cap_sectors.to_le_bytes());
        cfg[12..16].copy_from_slice(&BLK_SEG_MAX.to_le_bytes()); // seg_max
        cfg[20..24].copy_from_slice(&4096u32.to_le_bytes()); // blk_size
        cfg[34..36].copy_from_slice(&(self.num_queues as u16).to_le_bytes()); // num_queues
        cfg[36..40].copy_from_slice(&65536u32.to_le_bytes()); // max_discard_sectors (32 MiB)
        cfg[40..44].copy_from_slice(&16u32.to_le_bytes()); // max_discard_seg
        cfg[44..48].copy_from_slice(&8u32.to_le_bytes()); // discard_sector_alignment (4 KiB)
        cfg[48..52].copy_from_slice(&65536u32.to_le_bytes()); // max_write_zeroes_sectors (32 MiB)
        cfg[52..56].copy_from_slice(&16u32.to_le_bytes()); // max_write_zeroes_seg
        cfg[56] = 1; // write_zeroes_may_unmap
        let start = offset as usize;
        for (i, b) in data.iter_mut().enumerate() {
            *b = cfg.get(start + i).copied().unwrap_or(0);
        }
    }
    fn attach(&mut self, mem: Arc<GuestMemory>, irq: IrqLine) {
        *self.shared.irq.lock().unwrap() = Some(irq.clone());
        for slot in &self.shared.queues {
            let mut st = slot.state.lock().unwrap();
            st.mem = Some(mem.clone());
            st.irq = Some(irq.clone());
        }
    }
    fn queue_ready(&mut self, q_idx: usize, q: &VirtQueue) {
        if q_idx < self.num_queues {
            {
                let slot = &self.shared.queues[q_idx];
                {
                    let mut st = slot.state.lock().unwrap();
                    st.queue = Some(q.clone());
                    st.kicked = true;
                }
                slot.cv.notify_one();
            }
            self.ensure_worker_started(q_idx);
            self.shared.queues[q_idx]
                .worker_ready
                .store(true, Ordering::Release);
        }
    }
    fn reset(&mut self) {
        for slot in &self.shared.queues {
            slot.worker_ready.store(false, Ordering::Release);
        }
        self.park_all_workers();
        self.shared.write_epoch.fetch_add(1, Ordering::AcqRel);
        for slot in &self.shared.queues {
            let mut st = slot.state.lock().unwrap();
            st.queue = None;
            st.kicked = false;
            st.completed_flushes.clear();
            slot.has_completed_flushes.store(false, Ordering::Release);
            slot.kicked_fast.store(false, Ordering::Release);
        }
        self.shared.paused.store(false, Ordering::Release);
    }
    fn snapshot_pause(&mut self, queues: &mut [VirtQueue], mem: &GuestMemory) -> Vec<u8> {
        self.park_all_workers();
        for (i, slot) in self.shared.queues.iter().enumerate() {
            let st = slot.state.lock().unwrap();
            if let Some(ref sq) = st.queue
                && let Some(q) = queues.get_mut(i)
            {
                q.next_avail = sq.next_avail;
                q.next_used = sq.next_used;
                if q.ready {
                    q.set_no_notify(mem, false);
                }
            }
        }
        if !self.read_only && !self.shared.ephemeral.load(Ordering::Relaxed) {
            let _ = self.shared.flush.flush(self.shared.file.as_raw_fd());
        }
        Vec::new()
    }
    fn snapshot_resume(&mut self) {
        self.shared.write_epoch.fetch_add(1, Ordering::AcqRel);
        self.shared.paused.store(false, Ordering::Release);
        for slot in &self.shared.queues {
            let mut st = slot.state.lock().unwrap();
            st.kicked = true;
            slot.cv.notify_all();
        }
    }
    fn snapshot_restore(&mut self, _blob: &[u8], queues: &[VirtQueue]) {
        self.shared.write_epoch.fetch_add(1, Ordering::AcqRel);
        for (i, q) in queues.iter().enumerate() {
            if i < self.num_queues && q.ready {
                self.queue_ready(i, q);
            }
        }
    }
    fn fast_kick(&self) -> Option<Arc<dyn FastQueueKick>> {
        Some(self.shared.clone())
    }
    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], _mem: &GuestMemory) -> bool {
        if q_idx < self.num_queues {
            {
                let slot = &self.shared.queues[q_idx];
                let should_notify = {
                    let mut st = slot.state.lock().unwrap();
                    if st.queue.is_none() {
                        st.queue = Some(queues[q_idx].clone());
                    }
                    st.kicked = true;
                    st.worker_parked
                };
                if should_notify {
                    slot.cv.notify_one();
                }
            }
            self.ensure_worker_started(q_idx);
            self.shared.queues[q_idx]
                .worker_ready
                .store(true, Ordering::Release);
        }
        false
    }
}

impl Drop for VirtioBlk {
    fn drop(&mut self) {
        self.shared.shutdown.store(true, Ordering::SeqCst);
        for slot in &self.shared.queues {
            let _st = slot
                .state
                .lock()
                .unwrap_or_else(|poison| poison.into_inner());
            slot.cv.notify_all();
        }
        for slot in &mut self.worker_handles {
            if let Some(h) = slot.take() {
                let _ = h.join();
            }
        }
        if let Some(h) = self.flush_handle.take() {
            {
                let _fq = self
                    .shared
                    .flush_queue
                    .lock()
                    .unwrap_or_else(|poison| poison.into_inner());
                self.shared.flush_cv.notify_all();
            }
            let _ = h.join();
        }
        if !self.read_only && !self.shared.ephemeral.load(Ordering::Relaxed) {
            let _ = self.shared.flush.flush(self.shared.file.as_raw_fd());
        }
    }
}

// ============================================================================
// 3. Virtio-Balloon (Device ID 5) — Async coalesced reclaim + fixed 4K PFN inflate
// ============================================================================
const VIRTIO_BALLOON_F_REPORTING: u64 = 1 << 5;

#[derive(Default)]
pub struct BalloonMetrics {
    pub report_kicks: AtomicU64,
    pub reported_ranges: AtomicU64,
    pub reclaimed_bytes: AtomicU64,
    /// Reported ranges the host could not give back (left as they were).
    pub reclaim_failures: AtomicU64,
}

impl BalloonMetrics {
    fn record(&self, r: Reclaimed) {
        self.reclaimed_bytes
            .fetch_add(r.bytes as u64, Ordering::Relaxed);
        if r.failed {
            self.reclaim_failures.fetch_add(1, Ordering::Relaxed);
        }
    }
}

/// Sort and merge overlapping/adjacent `(ipa, len)` ranges so contiguous 4 KiB
/// balloon PFNs form full 16 KiB host pages and free-page reporting batches
/// coalesce into minimal Stage-2 unmap/remap TLB shootdowns.
fn coalesce_ranges(ranges: &mut Vec<(u64, usize)>) {
    if ranges.len() <= 1 {
        return;
    }
    ranges.sort_unstable_by_key(|&(addr, _)| addr);
    let mut write = 0usize;
    for read in 1..ranges.len() {
        let (cur_addr, cur_len) = ranges[write];
        let (next_addr, next_len) = ranges[read];
        let cur_end = cur_addr.saturating_add(cur_len as u64);
        if next_addr <= cur_end {
            let next_end = next_addr.saturating_add(next_len as u64);
            if next_end > cur_end {
                ranges[write].1 = (next_end - cur_addr) as usize;
            }
        } else {
            write += 1;
            ranges[write] = (next_addr, next_len);
        }
    }
    ranges.truncate(write + 1);
}

struct BalloonQueueState {
    queues: [Option<VirtQueue>; 3],
    mem: Option<Arc<GuestMemory>>,
    irq: Option<IrqLine>,
    kicked: bool,
    worker_parked: bool,
}

struct BalloonShared {
    metrics: Arc<BalloonMetrics>,
    state: (Mutex<BalloonQueueState>, Condvar),
    paused: AtomicBool,
    shutdown: AtomicBool,
}

fn run_balloon_loop(shared: Arc<BalloonShared>) {
    let mut local_qs: [Option<VirtQueue>; 3] = [None, None, None];
    let mut desc_buf: Vec<DescBuf> = Vec::with_capacity(64);
    let mut ranges: Vec<(u64, usize)> = Vec::with_capacity(256);
    let mut inflate_heads: Vec<u16> = Vec::with_capacity(64);
    let mut mincore_buf: Vec<u8> = Vec::with_capacity(512);

    loop {
        if shared.shutdown.load(Ordering::Relaxed) {
            return;
        }
        let (mem, irq) = {
            let mut st = shared.state.0.lock().unwrap();
            for (lq, sq) in local_qs.iter().zip(st.queues.iter_mut()) {
                if let (Some(lq), Some(sq)) = (lq.as_ref(), sq.as_mut()) {
                    sq.next_avail = lq.next_avail;
                    sq.next_used = lq.next_used;
                }
            }
            st.worker_parked = true;
            shared.state.1.notify_all();
            while (shared.paused.load(Ordering::Acquire) || !st.kicked)
                && !shared.shutdown.load(Ordering::Relaxed)
            {
                if !shared.paused.load(Ordering::Relaxed)
                    && let Some(ref mem) = st.mem
                    && local_qs
                        .iter()
                        .flatten()
                        .any(|q| q.ready && q.has_avail(mem))
                {
                    break;
                }
                st = shared.state.1.wait(st).unwrap();
            }
            if shared.shutdown.load(Ordering::Relaxed) {
                return;
            }
            st.kicked = false;
            st.worker_parked = false;
            for (lq_slot, sq_slot) in local_qs.iter_mut().zip(st.queues.iter()) {
                match (lq_slot.as_mut(), sq_slot.as_ref()) {
                    (Some(lq), Some(sq)) => {
                        if lq.desc_addr != sq.desc_addr
                            || lq.avail_addr != sq.avail_addr
                            || !lq.ready
                        {
                            *lq = sq.clone();
                        } else {
                            lq.ready = sq.ready;
                            lq.size = sq.size;
                            lq.event_idx = sq.event_idx;
                        }
                    }
                    (_, Some(sq)) => *lq_slot = Some(sq.clone()),
                    (_, None) => *lq_slot = None,
                }
            }
            (st.mem.clone(), st.irq.clone())
        };

        let (Some(mem), Some(irq)) = (mem, irq) else {
            continue;
        };

        for q in local_qs.iter().flatten() {
            if q.ready {
                q.set_no_notify(&mem, true);
            }
        }
        let mut q2_completions: Vec<(u16, u32)> = Vec::with_capacity(64);
        loop {
            if shared.shutdown.load(Ordering::Acquire) || shared.paused.load(Ordering::Acquire) {
                for q in local_qs.iter().flatten() {
                    if q.ready {
                        q.set_no_notify(&mem, false);
                    }
                }
                break;
            }
            let mut want_irq = false;
            let mut did_work = false;

            // Queue 0: Inflate (4 KiB PFNs coalesced across the batch into >= 16 KiB runs!)
            if let Some(q) = local_qs[0].as_mut()
                && q.ready
                && q.has_avail(&mem)
            {
                let old_used = q.next_used;
                ranges.clear();
                inflate_heads.clear();
                for _ in 0..256 {
                    let Some(head) = q.pop_into(&mem, &mut desc_buf) else {
                        break;
                    };
                    for b in &desc_buf {
                        if let Some(raw) = mem.read_slice(b.addr, b.len as usize) {
                            for chunk in raw.as_chunks::<4>().0 {
                                let pfn = u32::from_le_bytes(*chunk) as u64;
                                ranges.push((pfn * 4096, 4096));
                            }
                        }
                    }
                    inflate_heads.push(head);
                }
                coalesce_ranges(&mut ranges);
                for &(addr, len) in &ranges {
                    shared
                        .metrics
                        .record(mem.reclaim_with_scratch(addr, len, &mut mincore_buf));
                }
                for &head in &inflate_heads {
                    q.push_used(&mem, head, 0);
                }
                if !inflate_heads.is_empty() {
                    did_work = true;
                    if q.guest_wants_irq_since(&mem, old_used) {
                        want_irq = true;
                    }
                }
            }

            // Queue 1: Deflate
            if let Some(q) = local_qs[1].as_mut()
                && q.ready
                && q.has_avail(&mem)
            {
                let old_used = q.next_used;
                let mut any = false;
                while let Some(head) = q.pop_into(&mem, &mut desc_buf) {
                    q.push_used(&mem, head, 0);
                    any = true;
                }
                if any {
                    did_work = true;
                    if q.guest_wants_irq_since(&mem, old_used) {
                        want_irq = true;
                    }
                }
            }

            // Queue 2: Free-page reporting — batch-coalesce ranges across ALL
            // available descriptor chains before calling Stage-2 unmap/remap so
            // contiguous free regions produce one Stage-2 TLB shootdown instead
            // of one per descriptor chain.
            if let Some(q) = local_qs[2].as_mut()
                && q.ready
                && q.has_avail(&mem)
            {
                let old_used = q.next_used;
                ranges.clear();
                q2_completions.clear();
                let mut kicks = 0u64;
                let mut reported = 0u64;
                for _ in 0..256 {
                    let Some(head) = q.pop_into(&mem, &mut desc_buf) else {
                        break;
                    };
                    kicks += 1;
                    let mut total_written = 0u32;
                    for b in &desc_buf {
                        ranges.push((b.addr, b.len as usize));
                        reported += 1;
                        if b.is_write {
                            total_written = total_written.saturating_add(b.len);
                        }
                    }
                    q2_completions.push((head, total_written));
                }
                if !q2_completions.is_empty() {
                    shared
                        .metrics
                        .report_kicks
                        .fetch_add(kicks, Ordering::Relaxed);
                    shared
                        .metrics
                        .reported_ranges
                        .fetch_add(reported, Ordering::Relaxed);
                    coalesce_ranges(&mut ranges);
                    for &(addr, len) in &ranges {
                        shared.metrics.record(mem.reclaim_with_scratch(
                            addr,
                            len,
                            &mut mincore_buf,
                        ));
                    }
                    q.push_used_batch(&mem, &q2_completions);
                    did_work = true;
                    if q.guest_wants_irq_since(&mem, old_used) {
                        want_irq = true;
                    }
                }
            }

            if want_irq {
                irq.raise_used_buffer();
            }
            if did_work {
                continue;
            }
            for q in local_qs.iter().flatten() {
                if q.ready {
                    q.set_no_notify(&mem, false);
                }
            }
            if local_qs
                .iter()
                .flatten()
                .any(|q| q.ready && q.has_avail(&mem))
            {
                continue;
            }
            break;
        }
    }
}

pub struct VirtioBalloon {
    num_pages: u32,
    actual: u32,
    shared: Arc<BalloonShared>,
    worker_handle: Option<thread::JoinHandle<()>>,
}

impl VirtioBalloon {
    pub fn new(metrics: Arc<BalloonMetrics>) -> Self {
        Self {
            num_pages: 0,
            actual: 0,
            shared: Arc::new(BalloonShared {
                metrics,
                state: (
                    Mutex::new(BalloonQueueState {
                        queues: [None, None, None],
                        mem: None,
                        irq: None,
                        kicked: false,
                        worker_parked: true,
                    }),
                    Condvar::new(),
                ),
                paused: AtomicBool::new(false),
                shutdown: AtomicBool::new(false),
            }),
            worker_handle: None,
        }
    }

    fn ensure_worker_started(&mut self) {
        if self.worker_handle.is_some() {
            return;
        }
        let shared = self.shared.clone();
        let handle = thread::Builder::new()
            .name("vmm-balloon".into())
            .spawn(move || run_balloon_loop(shared))
            .expect("spawn vmm-balloon worker");
        self.worker_handle = Some(handle);
    }

    fn park_worker(&self) -> std::sync::MutexGuard<'_, BalloonQueueState> {
        let mut st = self.shared.state.0.lock().unwrap();
        self.shared.paused.store(true, Ordering::Release);
        self.shared.state.1.notify_all();
        while self.worker_handle.is_some() && !st.worker_parked {
            st = self.shared.state.1.wait(st).unwrap();
        }
        st
    }
}

impl VirtioBackend for VirtioBalloon {
    fn device_id(&self) -> u32 {
        5
    }
    fn features(&self) -> u64 {
        VIRTIO_BALLOON_F_REPORTING | VIRTIO_F_EVENT_IDX
    }
    fn num_queues(&self) -> usize {
        3
    }
    fn queue_max_size(&self, _q: usize) -> u16 {
        128
    }
    fn read_config(&self, offset: u64, data: &mut [u8]) {
        let mut cfg = [0u8; 8];
        cfg[0..4].copy_from_slice(&self.num_pages.to_le_bytes());
        cfg[4..8].copy_from_slice(&self.actual.to_le_bytes());
        let start = offset as usize;
        for (i, b) in data.iter_mut().enumerate() {
            *b = cfg.get(start + i).copied().unwrap_or(0);
        }
    }
    fn write_config(&mut self, offset: u64, data: &[u8]) {
        if offset == 4 && data.len() >= 4 {
            self.actual = u32::from_le_bytes(data[0..4].try_into().unwrap());
        }
    }
    fn attach(&mut self, mem: Arc<GuestMemory>, irq: IrqLine) {
        let mut st = self.shared.state.0.lock().unwrap();
        st.mem = Some(mem);
        st.irq = Some(irq);
    }
    fn queue_ready(&mut self, q_idx: usize, q: &VirtQueue) {
        if q_idx < 3 {
            let mut st = self.park_worker();
            st.queues[q_idx] = Some(q.clone());
            self.shared.paused.store(false, Ordering::Release);
            st.kicked = true;
            self.shared.state.1.notify_all();
            drop(st);
            self.ensure_worker_started();
        }
    }
    fn reset(&mut self) {
        let mut st = self.park_worker();
        st.queues = [None, None, None];
        st.kicked = false;
        self.shared.paused.store(false, Ordering::Release);
    }
    fn snapshot_pause(&mut self, queues: &mut [VirtQueue], mem: &GuestMemory) -> Vec<u8> {
        let st = self.park_worker();
        for (sq, q) in st.queues.iter().zip(queues.iter_mut()) {
            if let Some(sq) = sq {
                q.next_avail = sq.next_avail;
                q.next_used = sq.next_used;
                if q.ready {
                    q.set_no_notify(mem, false);
                }
            }
        }
        Vec::new()
    }
    fn snapshot_resume(&mut self) {
        self.shared.paused.store(false, Ordering::Release);
        let mut st = self.shared.state.0.lock().unwrap();
        st.kicked = true;
        self.shared.state.1.notify_all();
    }
    fn snapshot_restore(&mut self, _blob: &[u8], queues: &[VirtQueue]) {
        let mut any_ready = false;
        {
            let mut st = self.park_worker();
            for (slot, q) in st.queues.iter_mut().zip(queues.iter()) {
                *slot = q.ready.then(|| q.clone());
                any_ready |= q.ready;
            }
            self.shared.paused.store(false, Ordering::Release);
            st.kicked = any_ready;
            self.shared.state.1.notify_all();
        }
        if any_ready {
            self.ensure_worker_started();
        }
    }
    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], _mem: &GuestMemory) -> bool {
        if q_idx < 3 {
            {
                let mut st = self.shared.state.0.lock().unwrap();
                if st.queues[q_idx].is_none() {
                    st.queues[q_idx] = Some(queues[q_idx].clone());
                }
                st.kicked = true;
                self.shared.state.1.notify_one();
            }
            self.ensure_worker_started();
        }
        false
    }
}

impl Drop for VirtioBalloon {
    fn drop(&mut self) {
        self.shared.shutdown.store(true, Ordering::SeqCst);
        {
            let _st = self
                .shared
                .state
                .0
                .lock()
                .unwrap_or_else(|poison| poison.into_inner());
            self.shared.state.1.notify_all();
        }
        if let Some(h) = self.worker_handle.take() {
            let _ = h.join();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// How long a test waits for a device worker to complete a request: a
    /// failure bound, not a budget. Each wait ends as soon as the used ring
    /// moves; a loaded CI Mac can leave a worker thread unscheduled for
    /// seconds.
    const COMPLETION_BOUND: Duration = Duration::from_secs(30);

    #[test]
    fn split_ring_event_thresholds_cover_each_published_entry_across_wrap() {
        let mut backing = [0u64; 32];
        let mem = unsafe {
            GuestMemory::new(
                backing.as_mut_ptr().cast(),
                0,
                std::mem::size_of_val(&backing),
            )
        };
        let mut q = VirtQueue::new(4);
        q.ready = true;
        q.avail_addr = 32;
        q.used_addr = 128;
        let used_event = 44;
        let avail_event = 164;
        mem.write_u16(used_event, 37).unwrap();
        mem.write_u16(avail_event, 91).unwrap();
        q.set_no_notify(&mem, true);
        assert_eq!(mem.read_u16(q.used_addr), Some(1));
        assert_eq!(mem.read_u16(avail_event), Some(91));
        mem.write_u16(q.avail_addr, 1).unwrap();
        assert!(!q.guest_wants_irq_since(&mem, 0));

        q.next_avail = u16::MAX;
        q.configure_notifications(&mem, true);
        assert_eq!(mem.read_u16(q.used_addr), Some(0));
        assert_eq!(mem.read_u16(avail_event), Some(u16::MAX));
        q.next_avail = 0;
        q.set_no_notify(&mem, true);
        assert_eq!(mem.read_u16(avail_event), Some(u16::MAX));
        q.set_no_notify(&mem, false);
        assert_eq!(mem.read_u16(avail_event), Some(0));
        assert_eq!(mem.read_u16(used_event), Some(37));

        q.next_used = 1;
        let old = u16::MAX - 1;
        for (event, requested) in [
            (old - 1, false),
            (old, true),
            (u16::MAX, true),
            (0, true),
            (1, false),
        ] {
            mem.write_u16_release(used_event, event).unwrap();
            assert_eq!(q.guest_wants_irq_since(&mem, old), requested);
        }
        assert!(!q.guest_wants_irq_since(&mem, q.next_used));
    }

    #[test]
    fn storage_workers_complete_requests_after_rearming_and_snapshot_resume() {
        const AVAIL: u64 = 0x200;
        const USED: u64 = 0x300;
        const INPUT: u64 = 0x400;
        const OUTPUT: u64 = 0x500;
        const STATUS: u64 = 0x800;
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let file = File::open(std::env::current_exe().unwrap()).unwrap();
        let mut expected = [0; 32];
        file.read_exact_at(&mut expected, 0).unwrap();
        let block = VirtioBlk::new(file, true, Arc::default(), DiskFlush::default()).unwrap();
        let fs =
            virtiofs::VirtioFs::new("workspace", root.to_owned(), false, Arc::default()).unwrap();
        let devices: [Box<dyn VirtioBackend>; 2] = [Box::new(block), Box::new(fs)];

        for backend in devices {
            let is_fs = backend.device_id() == 26;
            let queue = u64::from(is_fs);
            let mut backing = [0u64; 512];
            let mem = Arc::new(unsafe {
                GuestMemory::new(
                    backing.as_mut_ptr().cast(),
                    0,
                    std::mem::size_of_val(&backing),
                )
            });
            let mut dev = VirtioMmioDevice::new(32, mem.clone(), backend);
            // One ordinary FUSE GETATTR or virtio-blk READ. Suppress guest IRQs.
            mem.write_u16(AVAIL, 1).unwrap();
            if is_fs {
                mem.write_u32(INPUT, 56).unwrap();
                mem.write_u32(INPUT + 4, 3).unwrap();
                mem.write_u32(INPUT + 8, 37).unwrap();
                mem.write_u32(INPUT + 16, 1).unwrap();
            }
            let descs = [
                (INPUT, if is_fs { 56 } else { 16 }, VIRTQ_DESC_F_NEXT),
                (
                    OUTPUT,
                    512,
                    if is_fs {
                        VIRTQ_DESC_F_WRITE
                    } else {
                        VIRTQ_DESC_F_WRITE | VIRTQ_DESC_F_NEXT
                    },
                ),
                (STATUS, 1, VIRTQ_DESC_F_WRITE),
            ];
            for (i, (addr, len, flags)) in descs.into_iter().enumerate() {
                let d = 0x100 + i as u64 * 16;
                mem.write_slice(d, 8)
                    .unwrap()
                    .copy_from_slice(&addr.to_le_bytes());
                mem.write_u32(d + 8, len).unwrap();
                mem.write_u16(d + 12, flags).unwrap();
                mem.write_u16(d + 14, i as u16 + 1).unwrap();
            }
            for (reg, value) in [
                (0x030, queue),
                (0x038, 4),
                (0x080, 0x100),
                (0x090, AVAIL),
                (0x0a0, USED),
                (0x044, 1),
            ] {
                dev.mmio_write(reg, 4, value);
            }
            for seq in 1..=96u16 {
                if seq % 8 == 0 {
                    thread::sleep(Duration::from_millis(1));
                }
                let paused = seq == 49;
                if paused {
                    assert_eq!(
                        dev.snapshot_pause().queues[queue as usize].next_used,
                        seq - 1
                    );
                }
                mem.write_slice(OUTPUT, 512).unwrap().fill(0xff);
                mem.write_slice(STATUS, 1).unwrap()[0] = 0xff;
                mem.write_u16_release(AVAIL + 2, seq).unwrap();
                std::sync::atomic::fence(Ordering::SeqCst);
                if mem.read_u16_acquire(USED).unwrap() & 1 == 0 {
                    dev.mmio_write(0x050, 4, queue);
                }
                if paused {
                    assert_eq!(mem.read_u16_acquire(USED + 2), Some(seq - 1));
                    dev.snapshot_resume();
                }
                let limit = Instant::now() + COMPLETION_BOUND;
                while mem.read_u16_acquire(USED + 2) != Some(seq) {
                    assert!(
                        Instant::now() < limit,
                        "queue {queue} stalled at request {seq}"
                    );
                    thread::yield_now();
                }
                if is_fs {
                    assert_eq!(mem.read_u32(OUTPUT + 4), Some(0));
                    assert_eq!(mem.read_u64(OUTPUT + 8), Some(37));
                } else {
                    assert_eq!(mem.read_slice(STATUS, 1).unwrap(), &[0]);
                    assert_eq!(mem.read_slice(OUTPUT, 32).unwrap(), expected);
                }
            }
        }
    }

    #[test]
    fn guest_memory_reclaim_aligns_inward() {
        let mut backing = vec![0u8; 64 * 1024];
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), 0x4000_0000, backing.len()) };
        assert_eq!(mem.reclaim(0x4000_0000, 4096), Reclaimed::default());
        assert_eq!(mem.reclaim(0x3000_0000, 32768), Reclaimed::default());
        assert_eq!(
            mem.reclaim(0x4000_0000 + 48 * 1024, 32768),
            Reclaimed::default()
        );
    }

    #[test]
    fn virtio_blk_descriptor_directions_are_enforced() {
        let read = DescBuf {
            addr: 0,
            len: 512,
            is_write: false,
        };
        let write = DescBuf {
            addr: 512,
            len: 512,
            is_write: true,
        };
        assert!(blk_data_direction_valid(VIRTIO_BLK_T_IN, &[write]));
        assert!(!blk_data_direction_valid(VIRTIO_BLK_T_IN, &[read]));
        assert!(blk_data_direction_valid(VIRTIO_BLK_T_OUT, &[read]));
        assert!(!blk_data_direction_valid(VIRTIO_BLK_T_OUT, &[write]));
        assert!(blk_data_direction_valid(VIRTIO_BLK_T_DISCARD, &[read]));
        assert!(blk_data_direction_valid(VIRTIO_BLK_T_FLUSH, &[]));
        assert!(!blk_data_direction_valid(VIRTIO_BLK_T_FLUSH, &[read]));
    }

    #[test]
    fn guest_memory_atomic_u16_accesses_reject_unaligned_addresses() {
        let mut backing = vec![0u8; 4096];
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), 0x4000_0000, backing.len()) };
        assert_eq!(mem.read_u16_acquire(0x4000_0001), None);
        assert_eq!(mem.write_u16_release(0x4000_0001, 1), None);
        assert!(mem.write_u16_release(0x4000_0002, 0x1234).is_some());
        assert_eq!(mem.read_u16_acquire(0x4000_0002), Some(0x1234));
    }

    /// A discard segment is checked against the disk before anything is
    /// punched: one past its end, or whose sector arithmetic overflows, is
    /// refused; a guest-chosen offset near u64::MAX punches nothing and
    /// never overflows.
    #[test]
    fn virtio_blk_discard_segments_stay_within_the_disk() {
        assert_eq!(discard_segment_bytes(8, 16, 64), Some((4096, 8192)));
        assert_eq!(discard_segment_bytes(48, 16, 64), Some((24576, 8192)));
        assert_eq!(
            discard_segment_bytes(49, 16, 64),
            None,
            "ends past the disk"
        );
        assert_eq!(
            discard_segment_bytes(u64::MAX - 1, 16, u64::MAX),
            None,
            "sector overflow"
        );
        assert_eq!(
            discard_segment_bytes(1 << 56, 8, u64::MAX),
            None,
            "byte offset overflow"
        );
        let path =
            std::env::temp_dir().join(format!("mp-blk-discard-edge-{}.img", std::process::id()));
        let f = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        assert_eq!(darwin_punch_hole(f.as_raw_fd(), u64::MAX - 100, 4096), 0);
        assert_eq!(darwin_punch_hole(f.as_raw_fd(), 1 << 63, u64::MAX), 0);
        drop(f);
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn virtio_blk_discard_punches_apfs_hole() {
        use std::io::Write;
        use std::os::unix::fs::MetadataExt;
        let path = std::env::temp_dir().join(format!("mp-blk-discard-{}.img", std::process::id()));
        let mut f = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let data = vec![0xABu8; 256 * 1024];
        f.write_all(&data).unwrap();
        f.sync_all().unwrap();
        let blocks_before = f.metadata().unwrap().blocks();
        let punched = darwin_punch_hole(f.as_raw_fd(), 16 * 1024, 128 * 1024);
        assert_eq!(punched, 128 * 1024);
        let blocks_after = f.metadata().unwrap().blocks();
        assert!(blocks_after <= blocks_before);
        // Verify punched range reads back as zeros
        let mut check = vec![0xFFu8; 16 * 1024];
        f.read_exact_at(&mut check, 16 * 1024).unwrap();
        assert!(check.iter().all(|&b| b == 0));
        drop(f);
        let _ = std::fs::remove_file(&path);
    }

    #[cfg(target_vendor = "apple")]
    #[test]
    fn virtio_blk_discard_on_apfs_clone_preserves_peer_and_reclaims_private_extents() {
        use std::ffi::CString;
        use std::io::Write;
        use std::os::unix::fs::MetadataExt;

        let pid = std::process::id();
        let base_path = std::env::temp_dir().join(format!("mp-blk-clone-base-{pid}.img"));
        let clone_path = std::env::temp_dir().join(format!("mp-blk-clone-peer-{pid}.img"));
        let _ = std::fs::remove_file(&base_path);
        let _ = std::fs::remove_file(&clone_path);

        let mut base = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&base_path)
            .unwrap();
        let pattern = vec![0xCDu8; 512 * 1024];
        base.write_all(&pattern).unwrap();
        base.sync_all().unwrap();

        let src_c = CString::new(base_path.to_str().unwrap()).unwrap();
        let dst_c = CString::new(clone_path.to_str().unwrap()).unwrap();
        let rc = unsafe { libc::clonefile(src_c.as_ptr(), dst_c.as_ptr(), 0) };
        assert_eq!(rc, 0, "APFS clonefile failed");

        let clone = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&clone_path)
            .unwrap();

        // Overwrite the second 256 KiB in the clone so those extents become private (CoW break).
        let private_bytes = vec![0x5Au8; 256 * 1024];
        clone.write_all_at(&private_bytes, 256 * 1024).unwrap();
        clone.sync_all().unwrap();
        let clone_blocks_before = clone.metadata().unwrap().blocks();

        // Discard both a shared extent (0..128 KiB) and a private extent (256..512 KiB) in the clone.
        assert_eq!(
            darwin_punch_hole(clone.as_raw_fd(), 0, 128 * 1024),
            128 * 1024
        );
        assert_eq!(
            darwin_punch_hole(clone.as_raw_fd(), 256 * 1024, 256 * 1024),
            256 * 1024
        );
        clone.sync_all().unwrap();
        let clone_blocks_after = clone.metadata().unwrap().blocks();
        assert!(
            clone_blocks_after < clone_blocks_before,
            "expected APFS punchhole to shrink clone blocks: before={clone_blocks_before} after={clone_blocks_after}"
        );

        // Punched ranges in clone read back as zeros.
        let mut z1 = vec![0xFFu8; 16 * 1024];
        let mut z2 = vec![0xFFu8; 16 * 1024];
        clone.read_exact_at(&mut z1, 0).unwrap();
        clone.read_exact_at(&mut z2, 256 * 1024).unwrap();
        assert!(z1.iter().all(|&b| b == 0));
        assert!(z2.iter().all(|&b| b == 0));

        // Base file remains completely intact (shared extents preserved for peer).
        let mut base_check = vec![0u8; 512 * 1024];
        base.read_exact_at(&mut base_check, 0).unwrap();
        assert_eq!(base_check, pattern);

        drop(clone);
        drop(base);
        let _ = std::fs::remove_file(&clone_path);
        let _ = std::fs::remove_file(&base_path);
    }

    /// The device offers multi-segment requests (`seg_max` 62) in indirect
    /// tables, and a request whose header, data segments and status all sit
    /// in an indirect table is written and read back as one vectored call,
    /// counted in the request-size histogram.
    #[test]
    fn virtio_blk_serves_multi_segment_requests_from_indirect_tables() {
        const AVAIL: u64 = 0x200;
        const USED: u64 = 0x300;
        const SEG: u32 = 4096;
        let path = std::env::temp_dir().join(format!("mp-blk-indirect-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);
        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::new(
            file.try_clone().unwrap(),
            false,
            metrics.clone(),
            DiskFlush::default(),
        )
        .unwrap();
        let mut backing = vec![0u64; 8192];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));
        let features = dev.mmio_read(0x010, 4);
        assert_ne!(features & VIRTIO_BLK_F_SEG_MAX, 0, "SEG_MAX offered");
        assert_ne!(
            features & VIRTIO_RING_F_INDIRECT_DESC,
            0,
            "indirect descriptors offered"
        );
        assert_eq!(dev.mmio_read(0x100 + 12, 4), u64::from(BLK_SEG_MAX));

        let write_desc = |at: u64, addr: u64, len: u32, flags: u16, next: u16| {
            mem.write_slice(at, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(at + 8, len).unwrap();
            mem.write_u16(at + 12, flags).unwrap();
            mem.write_u16(at + 14, next).unwrap();
        };
        // Request 0 writes three segments at sector 8; request 1 reads them
        // back into other pages. Each is ring descriptor `slot`, an indirect
        // table of header, three data segments and the status byte.
        let requests = [
            (
                0u16,
                VIRTIO_BLK_T_OUT,
                0x1000u64,
                0x1800u64,
                0x2000u64,
                0x5800u64,
            ),
            (1u16, VIRTIO_BLK_T_IN, 0x1100, 0x1880, 0x9000, 0xc000),
        ];
        for (seg, byte) in (0..3u64).zip([0x11u8, 0x22, 0x33]) {
            mem.write_slice(0x2000 + seg * u64::from(SEG), SEG as usize)
                .unwrap()
                .fill(byte);
        }
        for (slot, kind, table, header, data, status) in requests {
            mem.write_u32(header, kind).unwrap();
            mem.write_slice(header + 8, 8)
                .unwrap()
                .copy_from_slice(&8u64.to_le_bytes());
            mem.write_slice(status, 1).unwrap()[0] = 0xff;
            let data_flags = if kind == VIRTIO_BLK_T_IN {
                VIRTQ_DESC_F_WRITE | VIRTQ_DESC_F_NEXT
            } else {
                VIRTQ_DESC_F_NEXT
            };
            write_desc(table, header, 16, VIRTQ_DESC_F_NEXT, 1);
            for seg in 0..3u16 {
                write_desc(
                    table + 16 * u64::from(seg + 1),
                    data + u64::from(seg) * u64::from(SEG),
                    SEG,
                    data_flags,
                    seg + 2,
                );
            }
            write_desc(table + 64, status, 1, VIRTQ_DESC_F_WRITE, 0);
            write_desc(
                0x100 + 16 * u64::from(slot),
                table,
                5 * 16,
                VIRTQ_DESC_F_INDIRECT,
                0,
            );
            mem.write_u16(AVAIL + 4 + 2 * u64::from(slot), slot)
                .unwrap();
        }
        // The driver takes every offered feature, as Linux does.
        for (reg, value) in [
            (0x024, 0),
            (0x020, features),
            (0x024, 1),
            (0x020, VIRTIO_F_VERSION_1 >> 32),
            (0x030, 0),
            (0x038, 4),
            (0x080, 0x100),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }
        for done in 1..=2u16 {
            mem.write_u16_release(AVAIL + 2, done).unwrap();
            dev.mmio_write(0x050, 4, 0);
            let limit = Instant::now() + COMPLETION_BOUND;
            while mem.read_u16_acquire(USED + 2) != Some(done) {
                assert!(Instant::now() < limit, "request {done} never completed");
                thread::yield_now();
            }
        }
        for (_, _, _, _, _, status) in requests {
            assert_eq!(mem.read_slice(status, 1).unwrap(), &[0]);
        }
        let mut on_disk = vec![0u8; 3 * SEG as usize];
        file.read_exact_at(&mut on_disk, 8 * 512).unwrap();
        assert_eq!(mem.read_slice(0x2000, on_disk.len()).unwrap(), &on_disk[..]);
        assert_eq!(mem.read_slice(0x9000, on_disk.len()).unwrap(), &on_disk[..]);
        assert_eq!(on_disk[2 * SEG as usize], 0x33);
        // 12 KiB each: the second bucket (4-16 KiB).
        let counts = |sizes: &[AtomicU64]| -> Vec<u64> {
            sizes.iter().map(|c| c.load(Ordering::Relaxed)).collect()
        };
        assert_eq!(counts(&metrics.write_sizes), [0, 1, 0, 0, 0, 0, 0]);
        assert_eq!(counts(&metrics.read_sizes), [0, 1, 0, 0, 0, 0, 0]);
        assert_eq!(
            metrics.write_bytes.load(Ordering::Relaxed),
            3 * u64::from(SEG)
        );

        // A snapshot keeps the negotiated indirect descriptors, and a device
        // restored from it serves the next indirect request.
        let snap = dev.snapshot_pause();
        assert_ne!(snap.driver_features & VIRTIO_RING_F_INDIRECT_DESC, 0);
        drop(dev);
        let block = VirtioBlk::new(file, false, metrics.clone(), DiskFlush::default()).unwrap();
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));
        dev.snapshot_restore(&snap).unwrap();
        mem.write_slice(0x9000, on_disk.len()).unwrap().fill(0);
        mem.write_slice(0xc000, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL + 4 + 2 * 2, 1).unwrap();
        mem.write_u16_release(AVAIL + 2, 3).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(3) {
            assert!(
                Instant::now() < limit,
                "the restored device never completed"
            );
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(0xc000, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(0x9000, on_disk.len()).unwrap(), &on_disk[..]);
    }

    #[test]
    fn blk_request_sizes_fall_in_their_buckets() {
        let sizes: [AtomicU64; BLK_REQUEST_BYTES_BOUNDS.len() + 1] = Default::default();
        for bytes in [0, 512, 4096, 4097, 16384, 1 << 20, (4 << 20) + 1, u64::MAX] {
            BlkMetrics::record_request(&sizes, bytes);
        }
        let counts: Vec<u64> = sizes.iter().map(|c| c.load(Ordering::Relaxed)).collect();
        assert_eq!(counts, [3, 2, 0, 0, 1, 0, 2]);

        let metrics = BlkMetrics::default();
        for us in [10, 100, 101, 900, 150_000] {
            metrics.record_flush_sync(Duration::from_micros(us));
        }
        let syncs: Vec<u64> = metrics
            .flush_sync_hist
            .iter()
            .map(|c| c.load(Ordering::Relaxed))
            .collect();
        assert_eq!(syncs, [1, 1, 1, 0, 1, 0, 0, 0, 1]);
        assert_eq!(metrics.flush_sync_usec.load(Ordering::Relaxed), 151_111);
    }

    /// A guest's VIRTIO_BLK_T_FLUSH reaches the host as the device's flush
    /// mode, a barrier unless configured otherwise, and a failed host sync
    /// is the guest's VIRTIO_BLK_S_IOERR.
    #[test]
    fn guest_flushes_run_the_configured_host_sync() {
        use std::sync::atomic::AtomicU8;
        const AVAIL: u64 = 0x200;
        const USED: u64 = 0x300;
        const HEADER: u64 = 0x400;
        const STATUS: u64 = 0x800;
        // The host syncs each case's device ran (the tests share a process).
        static SEEN: Mutex<Vec<(u8, DiskFlush)>> = Mutex::new(Vec::new());
        static CASE: AtomicU8 = AtomicU8::new(0);
        fn record(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            SEEN.lock()
                .unwrap()
                .push((CASE.load(Ordering::SeqCst), mode));
            Ok(())
        }
        fn fail(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            SEEN.lock()
                .unwrap()
                .push((CASE.load(Ordering::SeqCst), mode));
            Err(std::io::Error::from_raw_os_error(libc::EIO))
        }
        let seen = |case: u8| -> Vec<DiskFlush> {
            SEEN.lock()
                .unwrap()
                .iter()
                .filter(|(c, _)| *c == case)
                .map(|(_, m)| *m)
                .collect()
        };
        let path =
            std::env::temp_dir().join(format!("mp-blk-flush-dev-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        let cases: [(u8, Option<DiskFlush>, blk_flush::SyncFn, DiskFlush, u8); 3] = [
            (1, None, record, DiskFlush::Barrier, 0),
            (2, Some(DiskFlush::Full), record, DiskFlush::Full, 0),
            (3, None, fail, DiskFlush::Barrier, 1),
        ];
        for (case, configured, sync, want_mode, want_status) in cases {
            CASE.store(case, Ordering::SeqCst);
            let block = VirtioBlk::with_flush_policy(
                file.try_clone().unwrap(),
                false,
                Arc::default(),
                FlushPolicy::with_sync(configured.unwrap_or_default(), sync),
            )
            .unwrap();
            let mut backing = [0u64; 512];
            let mem = Arc::new(unsafe {
                GuestMemory::new(
                    backing.as_mut_ptr().cast(),
                    0,
                    std::mem::size_of_val(&backing),
                )
            });
            let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));
            mem.write_u32(HEADER, VIRTIO_BLK_T_FLUSH).unwrap();
            mem.write_slice(STATUS, 1).unwrap()[0] = 0xff;
            for (i, (addr, len, flags)) in [
                (HEADER, 16, VIRTQ_DESC_F_NEXT),
                (STATUS, 1, VIRTQ_DESC_F_WRITE),
            ]
            .into_iter()
            .enumerate()
            {
                let d = 0x100 + i as u64 * 16;
                mem.write_slice(d, 8)
                    .unwrap()
                    .copy_from_slice(&addr.to_le_bytes());
                mem.write_u32(d + 8, len).unwrap();
                mem.write_u16(d + 12, flags).unwrap();
                mem.write_u16(d + 14, i as u16 + 1).unwrap();
            }
            for (reg, value) in [
                (0x030, 0),
                (0x038, 4),
                (0x080, 0x100),
                (0x090, AVAIL),
                (0x0a0, USED),
                (0x044, 1),
            ] {
                dev.mmio_write(reg, 4, value);
            }
            mem.write_u16_release(AVAIL + 2, 1).unwrap();
            dev.mmio_write(0x050, 4, 0);
            let limit = Instant::now() + COMPLETION_BOUND;
            while mem.read_u16_acquire(USED + 2) != Some(1) {
                assert!(
                    Instant::now() < limit,
                    "case {case}: the flush never completed"
                );
                thread::yield_now();
            }
            assert_eq!(
                mem.read_slice(STATUS, 1).unwrap(),
                &[want_status],
                "case {case}: status"
            );
            assert_eq!(seen(case), [want_mode], "case {case}: the guest's flush");
            // A writable device flushes once more when it goes, the same way.
            drop(dev);
            assert_eq!(
                seen(case),
                [want_mode, want_mode],
                "case {case}: the exit flush"
            );
        }
    }

    #[test]
    fn virtio_blk_elides_clean_flushes_and_retries_after_error() {
        const AVAIL: u64 = 0x200;
        const USED: u64 = 0x300;
        const HDR: u64 = 0x400;
        const DATA: u64 = 0x600;
        const STATUS: u64 = 0x800;

        static SYNCS: AtomicU64 = AtomicU64::new(0);
        static FAIL_NEXT: AtomicBool = AtomicBool::new(false);
        fn sync_fn(_fd: std::os::fd::RawFd, _mode: DiskFlush) -> std::io::Result<()> {
            SYNCS.fetch_add(1, Ordering::SeqCst);
            if FAIL_NEXT.swap(false, Ordering::SeqCst) {
                Err(std::io::Error::from_raw_os_error(libc::EIO))
            } else {
                Ok(())
            }
        }
        SYNCS.store(0, Ordering::SeqCst);
        FAIL_NEXT.store(false, Ordering::SeqCst);

        let path = std::env::temp_dir().join(format!("mp-blk-elide-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_flush_policy(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Barrier, sync_fn),
        )
        .unwrap();
        let mut backing = [0u64; 512];
        let mem = Arc::new(unsafe {
            GuestMemory::new(
                backing.as_mut_ptr().cast(),
                0,
                std::mem::size_of_val(&backing),
            )
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));
        let write_desc = |idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = 0x100 + idx * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };
        // Chain 0: FLUSH (desc 0 -> desc 1)
        write_desc(0, HDR, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(1, STATUS, 1, VIRTQ_DESC_F_WRITE, 0);
        // Chain 2: WRITE 512B (desc 2 -> desc 3 -> desc 4)
        write_desc(2, HDR + 32, 16, VIRTQ_DESC_F_NEXT, 3);
        write_desc(3, DATA, 512, VIRTQ_DESC_F_NEXT, 4);
        write_desc(4, STATUS + 1, 1, VIRTQ_DESC_F_WRITE, 0);
        mem.write_u32(HDR, VIRTIO_BLK_T_FLUSH).unwrap();
        mem.write_u32(HDR + 32, VIRTIO_BLK_T_OUT).unwrap();

        for (reg, value) in [
            (0x030, 0),
            (0x038, 8),
            (0x080, 0x100),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }

        let mut avail_idx: u16 = 0;
        let submit =
            |dev: &mut VirtioMmioDevice, head: u16, status_addr: u64, idx: &mut u16| -> u8 {
                mem.write_slice(status_addr, 1).unwrap()[0] = 0xff;
                let slot = (*idx % 8) as u64;
                mem.write_u16(AVAIL + 4 + 2 * slot, head).unwrap();
                *idx = idx.wrapping_add(1);
                mem.write_u16_release(AVAIL + 2, *idx).unwrap();
                dev.mmio_write(0x050, 4, 0);
                let limit = Instant::now() + COMPLETION_BOUND;
                while mem.read_u16_acquire(USED + 2) != Some(*idx) {
                    assert!(Instant::now() < limit, "req {} stalled", *idx);
                    thread::yield_now();
                }
                mem.read_slice(status_addr, 1).unwrap()[0]
            };

        // 1. First flush after open runs a host sync.
        assert_eq!(submit(&mut dev, 0, STATUS, &mut avail_idx), 0);
        assert_eq!(SYNCS.load(Ordering::SeqCst), 1);
        assert_eq!(metrics.flush_ops.load(Ordering::Relaxed), 1);
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 1);

        // 2. Second flush with zero intervening writes is elided.
        assert_eq!(submit(&mut dev, 0, STATUS, &mut avail_idx), 0);
        assert_eq!(SYNCS.load(Ordering::SeqCst), 1);
        assert_eq!(metrics.flush_ops.load(Ordering::Relaxed), 2);
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 1);

        // 3. Write followed by a failing flush does NOT advance flushed_epoch.
        assert_eq!(submit(&mut dev, 2, STATUS + 1, &mut avail_idx), 0);
        FAIL_NEXT.store(true, Ordering::SeqCst);
        assert_eq!(submit(&mut dev, 0, STATUS, &mut avail_idx), 1);
        assert_eq!(SYNCS.load(Ordering::SeqCst), 2);

        // 4. Retry flush after error still runs a host sync and succeeds.
        assert_eq!(submit(&mut dev, 0, STATUS, &mut avail_idx), 0);
        assert_eq!(SYNCS.load(Ordering::SeqCst), 3);
        assert_eq!(metrics.flush_ops.load(Ordering::Relaxed), 4);
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 3);

        // 5. Subsequent clean flush is elided again.
        assert_eq!(submit(&mut dev, 0, STATUS, &mut avail_idx), 0);
        assert_eq!(SYNCS.load(Ordering::SeqCst), 3);
    }

    /// A slow host flush must never head-of-line block reads/writes on the same
    /// virtqueue, and dirty flushes queued across multiple virtqueues while one
    /// host sync is in flight must coalesce into a single follow-up host sync.
    #[test]
    fn virtio_blk_async_flush_does_not_block_reads_and_coalesces_cross_queue() {
        static SYNC_CALLS: AtomicU64 = AtomicU64::new(0);
        static IN_FIRST_SYNC: AtomicBool = AtomicBool::new(false);
        static RELEASE_FIRST_SYNC: AtomicBool = AtomicBool::new(false);

        fn gated_sync(_fd: std::os::fd::RawFd, _mode: DiskFlush) -> std::io::Result<()> {
            let call = SYNC_CALLS.fetch_add(1, Ordering::SeqCst);
            if call == 0 {
                IN_FIRST_SYNC.store(true, Ordering::SeqCst);
                let limit = Instant::now() + COMPLETION_BOUND;
                while !RELEASE_FIRST_SYNC.load(Ordering::SeqCst) {
                    if Instant::now() >= limit {
                        return Err(std::io::Error::from_raw_os_error(libc::ETIMEDOUT));
                    }
                    thread::yield_now();
                }
            }
            Ok(())
        }

        SYNC_CALLS.store(0, Ordering::SeqCst);
        IN_FIRST_SYNC.store(false, Ordering::SeqCst);
        RELEASE_FIRST_SYNC.store(false, Ordering::SeqCst);

        let path =
            std::env::temp_dir().join(format!("mp-blk-async-flush-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        file.write_all_at(&[0x5Au8; 512], 0).unwrap();
        let _ = std::fs::remove_file(&path);

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_flush_policy(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Barrier, gated_sync),
        )
        .unwrap();
        let mut backing = vec![0u64; 4096];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

        // Queue 0 memory layout
        const DESC0: u64 = 0x100;
        const AVAIL0: u64 = 0x300;
        const USED0: u64 = 0x400;
        // Queue 1 memory layout
        const DESC1: u64 = 0x600;
        const AVAIL1: u64 = 0x800;
        const USED1: u64 = 0x900;
        // Request buffers
        const HDR_FLUSH0: u64 = 0x1000;
        const ST_FLUSH0: u64 = 0x1020;
        const HDR_READ0: u64 = 0x1040;
        const BUF_READ0: u64 = 0x1200;
        const ST_READ0: u64 = 0x1400;
        const HDR_WRITE0: u64 = 0x1420;
        const BUF_WRITE0: u64 = 0x1600;
        const ST_WRITE0: u64 = 0x1800;
        const HDR_FLUSH0B: u64 = 0x1820;
        const ST_FLUSH0B: u64 = 0x1840;
        const HDR_WRITE1: u64 = 0x1860;
        const BUF_WRITE1: u64 = 0x1a00;
        const ST_WRITE1: u64 = 0x1c00;
        const HDR_FLUSH1: u64 = 0x1c20;
        const ST_FLUSH1: u64 = 0x1c40;

        let write_desc = |base: u64, idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = base + idx * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };

        // Queue 0 descriptors:
        // Chain 0: FLUSH0 (0 -> 1)
        mem.write_u32(HDR_FLUSH0, VIRTIO_BLK_T_FLUSH).unwrap();
        write_desc(DESC0, 0, HDR_FLUSH0, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(DESC0, 1, ST_FLUSH0, 1, VIRTQ_DESC_F_WRITE, 0);
        // Chain 2: READ 512B from sector 0 (2 -> 3 -> 4)
        mem.write_u32(HDR_READ0, VIRTIO_BLK_T_IN).unwrap();
        write_desc(DESC0, 2, HDR_READ0, 16, VIRTQ_DESC_F_NEXT, 3);
        write_desc(
            DESC0,
            3,
            BUF_READ0,
            512,
            VIRTQ_DESC_F_WRITE | VIRTQ_DESC_F_NEXT,
            4,
        );
        write_desc(DESC0, 4, ST_READ0, 1, VIRTQ_DESC_F_WRITE, 0);
        // Chain 5: WRITE 512B to sector 2 (5 -> 6 -> 7)
        mem.write_u32(HDR_WRITE0, VIRTIO_BLK_T_OUT).unwrap();
        mem.write_slice(HDR_WRITE0 + 8, 8)
            .unwrap()
            .copy_from_slice(&2u64.to_le_bytes());
        mem.write_slice(BUF_WRITE0, 512).unwrap().fill(0xA1);
        write_desc(DESC0, 5, HDR_WRITE0, 16, VIRTQ_DESC_F_NEXT, 6);
        write_desc(DESC0, 6, BUF_WRITE0, 512, VIRTQ_DESC_F_NEXT, 7);
        write_desc(DESC0, 7, ST_WRITE0, 1, VIRTQ_DESC_F_WRITE, 0);
        // Chain 8: FLUSH0B (8 -> 9)
        mem.write_u32(HDR_FLUSH0B, VIRTIO_BLK_T_FLUSH).unwrap();
        write_desc(DESC0, 8, HDR_FLUSH0B, 16, VIRTQ_DESC_F_NEXT, 9);
        write_desc(DESC0, 9, ST_FLUSH0B, 1, VIRTQ_DESC_F_WRITE, 0);

        // Queue 1 descriptors:
        // Chain 0: WRITE 512B to sector 4 (0 -> 1 -> 2)
        mem.write_u32(HDR_WRITE1, VIRTIO_BLK_T_OUT).unwrap();
        mem.write_slice(HDR_WRITE1 + 8, 8)
            .unwrap()
            .copy_from_slice(&4u64.to_le_bytes());
        mem.write_slice(BUF_WRITE1, 512).unwrap().fill(0xB2);
        write_desc(DESC1, 0, HDR_WRITE1, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(DESC1, 1, BUF_WRITE1, 512, VIRTQ_DESC_F_NEXT, 2);
        write_desc(DESC1, 2, ST_WRITE1, 1, VIRTQ_DESC_F_WRITE, 0);
        // Chain 3: FLUSH1 (3 -> 4)
        mem.write_u32(HDR_FLUSH1, VIRTIO_BLK_T_FLUSH).unwrap();
        write_desc(DESC1, 3, HDR_FLUSH1, 16, VIRTQ_DESC_F_NEXT, 4);
        write_desc(DESC1, 4, ST_FLUSH1, 1, VIRTQ_DESC_F_WRITE, 0);

        // Configure both Queue 0 and Queue 1 (size 16)
        for (q, desc, avail, used) in [(0u64, DESC0, AVAIL0, USED0), (1u64, DESC1, AVAIL1, USED1)] {
            for (reg, value) in [
                (0x030, q),
                (0x038, 16),
                (0x080, desc),
                (0x090, avail),
                (0x0a0, used),
                (0x044, 1),
            ] {
                dev.mmio_write(reg, 4, value);
            }
        }

        // 1. Submit FLUSH0 on Queue 0 and wait until host sync #0 is actively blocked.
        mem.write_slice(ST_FLUSH0, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL0 + 4, 0).unwrap();
        mem.write_u16_release(AVAIL0 + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while !IN_FIRST_SYNC.load(Ordering::SeqCst) {
            assert!(
                Instant::now() < limit,
                "first flush never entered host sync"
            );
            thread::yield_now();
        }
        assert_eq!(mem.read_u16_acquire(USED0 + 2), Some(0));

        // 2. While FLUSH0 is STILL blocked inside host sync, submit READ on THE SAME
        // Queue 0 and verify it completes immediately without waiting for FLUSH0!
        mem.write_slice(ST_READ0, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL0 + 4 + 2, 2).unwrap();
        mem.write_u16_release(AVAIL0 + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED0 + 2) != Some(1) {
            assert!(
                Instant::now() < limit,
                "read on queue 0 stalled behind in-flight flush"
            );
            thread::yield_now();
        }
        // Used ring entry 0 must be descriptor head 2 (the read), NOT head 0 (still flushing).
        assert_eq!(mem.read_u32(USED0 + 4), Some(2));
        assert_eq!(mem.read_slice(ST_READ0, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(BUF_READ0, 512).unwrap(), &[0x5Au8; 512]);
        assert_eq!(mem.read_slice(ST_FLUSH0, 1).unwrap(), &[0xff]);

        // 3. Still while FLUSH0 is blocked, complete WRITE+FLUSH on BOTH Queue 0 and Queue 1.
        mem.write_slice(ST_WRITE0, 1).unwrap()[0] = 0xff;
        mem.write_slice(ST_FLUSH0B, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL0 + 4 + 4, 5).unwrap();
        mem.write_u16(AVAIL0 + 4 + 6, 8).unwrap();
        mem.write_u16_release(AVAIL0 + 2, 4).unwrap();
        dev.mmio_write(0x050, 4, 0);

        mem.write_slice(ST_WRITE1, 1).unwrap()[0] = 0xff;
        mem.write_slice(ST_FLUSH1, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL1 + 4, 0).unwrap();
        mem.write_u16(AVAIL1 + 4 + 2, 3).unwrap();
        mem.write_u16_release(AVAIL1 + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 1);

        // Both writes complete immediately while FLUSH0 is still blocked!
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED0 + 2) != Some(2)
            || mem.read_u16_acquire(USED1 + 2) != Some(1)
        {
            assert!(
                Instant::now() < limit,
                "writes stalled behind in-flight flush"
            );
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST_WRITE0, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(ST_WRITE1, 1).unwrap(), &[0]);
        // Wait until both dirty flushes are in flush_queue before releasing sync #0.
        let limit = Instant::now() + COMPLETION_BOUND;
        while metrics.flush_ops.load(Ordering::Acquire) < 3 {
            assert!(Instant::now() < limit, "queued flushes never registered");
            thread::yield_now();
        }

        // 4. Release host sync #0: FLUSH0 completes, and FLUSH0B + FLUSH1 coalesce into ONE
        // single follow-up host sync (#1), totaling 2 syncs for 3 flushes across 2 queues!
        RELEASE_FIRST_SYNC.store(true, Ordering::SeqCst);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED0 + 2) != Some(4)
            || mem.read_u16_acquire(USED1 + 2) != Some(2)
        {
            assert!(Instant::now() < limit, "coalesced flushes never completed");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST_FLUSH0, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(ST_FLUSH0B, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(ST_FLUSH1, 1).unwrap(), &[0]);
        assert_eq!(metrics.flush_ops.load(Ordering::Relaxed), 3);
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 2);
        assert_eq!(SYNC_CALLS.load(Ordering::SeqCst), 2);
    }

    /// `snapshot_pause` must wait for any in-flight async flush to finish and
    /// commit its completion into the virtqueue used ring before snapshotting.
    #[test]
    fn virtio_blk_snapshot_pause_drains_in_flight_flush() {
        static ENTERED: AtomicBool = AtomicBool::new(false);
        static RELEASE: AtomicBool = AtomicBool::new(false);

        fn slow_sync(_fd: std::os::fd::RawFd, _mode: DiskFlush) -> std::io::Result<()> {
            if !ENTERED.swap(true, Ordering::SeqCst) {
                let limit = Instant::now() + COMPLETION_BOUND;
                while !RELEASE.load(Ordering::SeqCst) {
                    if Instant::now() >= limit {
                        return Err(std::io::Error::from_raw_os_error(libc::ETIMEDOUT));
                    }
                    thread::yield_now();
                }
            }
            Ok(())
        }

        ENTERED.store(false, Ordering::SeqCst);
        RELEASE.store(false, Ordering::SeqCst);

        let path =
            std::env::temp_dir().join(format!("mp-blk-snap-flush-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        let block = VirtioBlk::with_flush_policy(
            file,
            false,
            Arc::default(),
            FlushPolicy::with_sync(DiskFlush::Barrier, slow_sync),
        )
        .unwrap();
        let mut backing = [0u64; 512];
        let mem = Arc::new(unsafe {
            GuestMemory::new(
                backing.as_mut_ptr().cast(),
                0,
                std::mem::size_of_val(&backing),
            )
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

        const DESC: u64 = 0x100;
        const AVAIL: u64 = 0x200;
        const USED: u64 = 0x300;
        const HDR: u64 = 0x400;
        const STATUS: u64 = 0x800;

        mem.write_u32(HDR, VIRTIO_BLK_T_FLUSH).unwrap();
        mem.write_slice(STATUS, 1).unwrap()[0] = 0xff;
        for (i, (addr, len, flags)) in [
            (HDR, 16, VIRTQ_DESC_F_NEXT),
            (STATUS, 1, VIRTQ_DESC_F_WRITE),
        ]
        .into_iter()
        .enumerate()
        {
            let d = DESC + i as u64 * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, i as u16 + 1).unwrap();
        }
        for (reg, value) in [
            (0x030, 0),
            (0x038, 4),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }

        mem.write_u16_release(AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while !ENTERED.load(Ordering::SeqCst) {
            assert!(Instant::now() < limit, "flush never entered host sync");
            thread::yield_now();
        }

        let releaser = thread::spawn(|| {
            thread::sleep(Duration::from_millis(20));
            RELEASE.store(true, Ordering::SeqCst);
        });
        let snap = dev.snapshot_pause();
        releaser.join().unwrap();

        assert_eq!(snap.queues[0].next_avail, 1);
        assert_eq!(snap.queues[0].next_used, 1);
        assert_eq!(mem.read_u16_acquire(USED + 2), Some(1));
        assert_eq!(mem.read_slice(STATUS, 1).unwrap(), &[0]);

        // Resume and submit a second clean flush to verify lq.next_used stayed in sync.
        dev.snapshot_resume();
        mem.write_slice(STATUS, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL + 4 + 2, 0).unwrap();
        mem.write_u16_release(AVAIL + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(2) {
            assert!(Instant::now() < limit, "post-resume flush stalled");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(STATUS, 1).unwrap(), &[0]);
    }

    #[test]
    fn virtio_blk_multi_queue_write_zeroes_and_unique_id() {
        let path = std::env::temp_dir().join(format!("mp-blk-mq-wz-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(256 * 1024).unwrap();
        file.write_all_at(&vec![0xCCu8; 64 * 1024], 0).unwrap();
        let _ = std::fs::remove_file(&path);

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_queues_and_id(
            file.try_clone().unwrap(),
            false,
            metrics.clone(),
            DiskFlush::default(),
            4,
            "micropod-vmm-blk1",
        )
        .unwrap();
        let mut backing = vec![0u64; 4096];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));
        let features = dev.mmio_read(0x010, 4);
        assert_ne!(features & VIRTIO_BLK_F_MQ, 0);
        assert_ne!(features & VIRTIO_BLK_F_WRITE_ZEROES, 0);
        assert_eq!(dev.mmio_read(0x100 + 34, 2), 4);

        let write_desc = |base: u64, idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = base + idx * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };

        // Configure queue 2 (multi-queue!) to run GET_ID + WRITE_ZEROES.
        const DESC: u64 = 0x100;
        const AVAIL: u64 = 0x300;
        const USED: u64 = 0x400;
        const HDR_ID: u64 = 0x500;
        const BUF_ID: u64 = 0x520;
        const ST_ID: u64 = 0x540;
        const HDR_WZ: u64 = 0x560;
        const SEG_WZ: u64 = 0x580;
        const ST_WZ: u64 = 0x5a0;

        mem.write_u32(HDR_ID, VIRTIO_BLK_T_GET_ID).unwrap();
        write_desc(DESC, 0, HDR_ID, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(
            DESC,
            1,
            BUF_ID,
            20,
            VIRTQ_DESC_F_WRITE | VIRTQ_DESC_F_NEXT,
            2,
        );
        write_desc(DESC, 2, ST_ID, 1, VIRTQ_DESC_F_WRITE, 0);

        // Zero unaligned range: sector 1 (offset 512) for 20 sectors (10240 bytes -> crosses 4K hole + edges)
        mem.write_u32(HDR_WZ, VIRTIO_BLK_T_WRITE_ZEROES).unwrap();
        let mut seg = [0u8; 16];
        seg[0..8].copy_from_slice(&1u64.to_le_bytes());
        seg[8..12].copy_from_slice(&20u32.to_le_bytes());
        seg[12..16].copy_from_slice(&VIRTIO_BLK_WRITE_ZEROES_FLAG_UNMAP.to_le_bytes());
        mem.write_slice(SEG_WZ, 16).unwrap().copy_from_slice(&seg);
        write_desc(DESC, 3, HDR_WZ, 16, VIRTQ_DESC_F_NEXT, 4);
        write_desc(DESC, 4, SEG_WZ, 16, VIRTQ_DESC_F_NEXT, 5);
        write_desc(DESC, 5, ST_WZ, 1, VIRTQ_DESC_F_WRITE, 0);

        mem.write_u16(AVAIL + 4, 0).unwrap();
        mem.write_u16(AVAIL + 6, 3).unwrap();
        for (reg, value) in [
            (0x030, 2),
            (0x038, 8),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }
        mem.write_u16_release(AVAIL + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 2);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(2) {
            assert!(Instant::now() < limit, "queue 2 stalled");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST_ID, 1).unwrap(), &[0]);
        assert_eq!(mem.read_slice(BUF_ID, 17).unwrap(), b"micropod-vmm-blk1");
        assert_eq!(mem.read_slice(ST_WZ, 1).unwrap(), &[0]);

        let mut verify = vec![0xFFu8; 12 * 1024];
        file.read_exact_at(&mut verify, 0).unwrap();
        assert!(verify[..512].iter().all(|&b| b == 0xCC));
        assert!(verify[512..512 + 10240].iter().all(|&b| b == 0));
        assert!(verify[512 + 10240..].iter().all(|&b| b == 0xCC));
    }

    #[test]
    fn virtio_balloon_coalesces_4k_inflate_pfns_and_reclaims_async() {
        let mut ranges = vec![
            (0x4000_2000, 4096),
            (0x4000_0000, 4096),
            (0x4000_3000, 4096),
            (0x4000_1000, 4096),
            (0x4001_0000, 16384),
        ];
        coalesce_ranges(&mut ranges);
        assert_eq!(ranges, vec![(0x4000_0000, 16384), (0x4001_0000, 16384)]);

        let mut backing = vec![0u8; 128 * 1024];
        let mem =
            Arc::new(unsafe { GuestMemory::new(backing.as_mut_ptr(), 0x4000_0000, backing.len()) });
        let metrics = Arc::new(BalloonMetrics::default());
        let mut dev = VirtioMmioDevice::new(
            32,
            mem.clone(),
            Box::new(VirtioBalloon::new(metrics.clone())),
        );
        const BASE: u64 = 0x4000_0000;
        const DESC: u64 = BASE + 0x100;
        const AVAIL: u64 = BASE + 0x200;
        const USED: u64 = BASE + 0x300;
        const PFNS: u64 = BASE + 0x400;
        // 4 contiguous 4 KiB PFNs at 0x4001_0000..0x4001_4000 (out of order!)
        let start_pfn = ((BASE + 0x10000) / 4096) as u32;
        for (i, pfn) in [start_pfn + 2, start_pfn, start_pfn + 3, start_pfn + 1]
            .into_iter()
            .enumerate()
        {
            mem.write_u32(PFNS + i as u64 * 4, pfn).unwrap();
        }
        mem.write_slice(DESC, 8)
            .unwrap()
            .copy_from_slice(&PFNS.to_le_bytes());
        mem.write_u32(DESC + 8, 16).unwrap();
        mem.write_u16(DESC + 12, 0).unwrap();
        mem.write_u16(AVAIL + 4, 0).unwrap();
        for (reg, value) in [
            (0x030, 0),
            (0x038, 4),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }
        mem.write_u16_release(AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(1) {
            assert!(Instant::now() < limit, "balloon inflate stalled");
            thread::yield_now();
        }
        assert_eq!(metrics.reclaimed_bytes.load(Ordering::Relaxed), 16384);
    }

    #[test]
    fn coalesce_discard_ranges_merges_adjacent_and_overlapping() {
        let mut ranges = vec![
            (8192, 4096),
            (0, 4096),
            (4096, 4096),
            (20480, 8192),
            (24576, 8192),
            (40960, 4096),
        ];
        coalesce_discard_ranges(&mut ranges);
        assert_eq!(ranges, vec![(0, 12288), (20480, 12288), (40960, 4096)]);

        let mut single = vec![(4096, 4096)];
        coalesce_discard_ranges(&mut single);
        assert_eq!(single, vec![(4096, 4096)]);
    }

    #[test]
    fn virtio_blk_proactive_ubc_drain_preserves_barrier_ordering() {
        static CALLS: Mutex<Vec<DiskFlush>> = Mutex::new(Vec::new());
        fn record_sync(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            CALLS.lock().unwrap().push(mode);
            Ok(())
        }
        CALLS.lock().unwrap().clear();

        let path =
            std::env::temp_dir().join(format!("mp-blk-proactive-bar-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_flush_policy_and_proactive_bytes(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Barrier, record_sync),
            1024,
        )
        .unwrap();
        let mut backing = vec![0u64; 1024];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

        const DESC: u64 = 0x100;
        const AVAIL: u64 = 0x300;
        const USED: u64 = 0x400;
        const HDR_W: u64 = 0x500;
        const HDR_F: u64 = 0x520;
        const DATA: u64 = 0x600;
        const ST_W: u64 = 0xA00;
        const ST_F: u64 = 0xA01;

        let write_desc = |idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = DESC + idx * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };
        mem.write_u32(HDR_W, VIRTIO_BLK_T_OUT).unwrap();
        mem.write_slice(DATA, 1024).unwrap().fill(0x3C);
        write_desc(0, HDR_W, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(1, DATA, 1024, VIRTQ_DESC_F_NEXT, 2);
        write_desc(2, ST_W, 1, VIRTQ_DESC_F_WRITE, 0);

        mem.write_u32(HDR_F, VIRTIO_BLK_T_FLUSH).unwrap();
        write_desc(3, HDR_F, 16, VIRTQ_DESC_F_NEXT, 4);
        write_desc(4, ST_F, 1, VIRTQ_DESC_F_WRITE, 0);

        for (reg, value) in [
            (0x030, 0),
            (0x038, 8),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }

        // Write 1024B (>= threshold) without any guest FLUSH.
        mem.write_slice(ST_W, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL + 4, 0).unwrap();
        mem.write_u16_release(AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);

        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(1) {
            assert!(Instant::now() < limit, "write stalled");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST_W, 1).unwrap(), &[0]);

        // Wait for background proactive UBC fsync drain.
        let limit = Instant::now() + COMPLETION_BOUND;
        while metrics.proactive_flushes.load(Ordering::Acquire) < 1 {
            assert!(Instant::now() < limit, "proactive UBC drain never ran");
            thread::yield_now();
        }
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 0);
        assert_eq!(*CALLS.lock().unwrap(), vec![DiskFlush::Fsync]);

        // Subsequent guest FLUSH must STILL run a real Barrier (proactive Fsync
        // must not advance flushed_epoch on a Barrier disk).
        mem.write_slice(ST_F, 1).unwrap()[0] = 0xff;
        mem.write_u16(AVAIL + 4 + 2, 3).unwrap();
        mem.write_u16_release(AVAIL + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 0);

        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(2) {
            assert!(Instant::now() < limit, "guest flush stalled");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST_F, 1).unwrap(), &[0]);
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 1);
        assert_eq!(
            *CALLS.lock().unwrap(),
            vec![DiskFlush::Fsync, DiskFlush::Barrier]
        );
    }

    #[test]
    fn virtio_blk_proactive_ubc_drain_elides_fsync_flush_and_skips_ephemeral() {
        static CALLS: Mutex<Vec<DiskFlush>> = Mutex::new(Vec::new());
        fn record_sync(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            CALLS.lock().unwrap().push(mode);
            Ok(())
        }
        CALLS.lock().unwrap().clear();

        let path =
            std::env::temp_dir().join(format!("mp-blk-proactive-fsync-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        // 1. Fsync policy: proactive UBC drain satisfies the next clean guest FLUSH.
        {
            let metrics = Arc::new(BlkMetrics::default());
            let block = VirtioBlk::with_flush_policy_and_proactive_bytes(
                file.try_clone().unwrap(),
                false,
                metrics.clone(),
                FlushPolicy::with_sync(DiskFlush::Fsync, record_sync),
                1024,
            )
            .unwrap();
            let mut backing = vec![0u64; 1024];
            let mem = Arc::new(unsafe {
                GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
            });
            let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

            const DESC: u64 = 0x100;
            const AVAIL: u64 = 0x300;
            const USED: u64 = 0x400;
            const HDR_W: u64 = 0x500;
            const HDR_F: u64 = 0x520;
            const DATA: u64 = 0x600;
            const ST_W: u64 = 0xA00;
            const ST_F: u64 = 0xA01;

            let write_desc = |idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
                let d = DESC + idx * 16;
                mem.write_slice(d, 8)
                    .unwrap()
                    .copy_from_slice(&addr.to_le_bytes());
                mem.write_u32(d + 8, len).unwrap();
                mem.write_u16(d + 12, flags).unwrap();
                mem.write_u16(d + 14, next).unwrap();
            };
            mem.write_u32(HDR_W, VIRTIO_BLK_T_OUT).unwrap();
            write_desc(0, HDR_W, 16, VIRTQ_DESC_F_NEXT, 1);
            write_desc(1, DATA, 1024, VIRTQ_DESC_F_NEXT, 2);
            write_desc(2, ST_W, 1, VIRTQ_DESC_F_WRITE, 0);
            mem.write_u32(HDR_F, VIRTIO_BLK_T_FLUSH).unwrap();
            write_desc(3, HDR_F, 16, VIRTQ_DESC_F_NEXT, 4);
            write_desc(4, ST_F, 1, VIRTQ_DESC_F_WRITE, 0);

            for (reg, value) in [
                (0x030, 0),
                (0x038, 8),
                (0x080, DESC),
                (0x090, AVAIL),
                (0x0a0, USED),
                (0x044, 1),
            ] {
                dev.mmio_write(reg, 4, value);
            }

            mem.write_u16(AVAIL + 4, 0).unwrap();
            mem.write_u16_release(AVAIL + 2, 1).unwrap();
            dev.mmio_write(0x050, 4, 0);
            let limit = Instant::now() + COMPLETION_BOUND;
            while metrics.proactive_flushes.load(Ordering::Acquire) < 1 {
                assert!(Instant::now() < limit, "fsync proactive drain never ran");
                thread::yield_now();
            }

            // Guest FLUSH with no intervening writes is now elided!
            mem.write_slice(ST_F, 1).unwrap()[0] = 0xff;
            mem.write_u16(AVAIL + 4 + 2, 3).unwrap();
            mem.write_u16_release(AVAIL + 2, 2).unwrap();
            dev.mmio_write(0x050, 4, 0);
            let limit = Instant::now() + COMPLETION_BOUND;
            while mem.read_u16_acquire(USED + 2) != Some(2) {
                assert!(Instant::now() < limit, "elided guest flush stalled");
                thread::yield_now();
            }
            assert_eq!(mem.read_slice(ST_F, 1).unwrap(), &[0]);
            assert_eq!(metrics.flush_ops.load(Ordering::Relaxed), 1);
            assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 0);
            assert_eq!(*CALLS.lock().unwrap(), vec![DiskFlush::Fsync]);
        }

        // 2. Ephemeral disk never triggers proactive drains (nor Drop flush).
        CALLS.lock().unwrap().clear();
        {
            let metrics = Arc::new(BlkMetrics::default());
            let block = VirtioBlk::with_flush_policy_and_proactive_bytes(
                file,
                false,
                metrics.clone(),
                FlushPolicy::with_sync(DiskFlush::Barrier, record_sync),
                1024,
            )
            .unwrap()
            .with_ephemeral(true);
            let mut backing = vec![0u64; 1024];
            let mem = Arc::new(unsafe {
                GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
            });
            let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

            const DESC: u64 = 0x100;
            const AVAIL: u64 = 0x300;
            const USED: u64 = 0x400;
            const HDR_W: u64 = 0x500;
            const DATA: u64 = 0x600;
            const ST_W: u64 = 0xA00;
            let write_desc = |idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
                let d = DESC + idx * 16;
                mem.write_slice(d, 8)
                    .unwrap()
                    .copy_from_slice(&addr.to_le_bytes());
                mem.write_u32(d + 8, len).unwrap();
                mem.write_u16(d + 12, flags).unwrap();
                mem.write_u16(d + 14, next).unwrap();
            };
            mem.write_u32(HDR_W, VIRTIO_BLK_T_OUT).unwrap();
            write_desc(0, HDR_W, 16, VIRTQ_DESC_F_NEXT, 1);
            write_desc(1, DATA, 1024, VIRTQ_DESC_F_NEXT, 2);
            write_desc(2, ST_W, 1, VIRTQ_DESC_F_WRITE, 0);
            for (reg, value) in [
                (0x030, 0),
                (0x038, 8),
                (0x080, DESC),
                (0x090, AVAIL),
                (0x0a0, USED),
                (0x044, 1),
            ] {
                dev.mmio_write(reg, 4, value);
            }
            mem.write_u16(AVAIL + 4, 0).unwrap();
            mem.write_u16_release(AVAIL + 2, 1).unwrap();
            dev.mmio_write(0x050, 4, 0);
            let limit = Instant::now() + COMPLETION_BOUND;
            while mem.read_u16_acquire(USED + 2) != Some(1) {
                assert!(Instant::now() < limit, "ephemeral write stalled");
                thread::yield_now();
            }
            assert_eq!(metrics.proactive_flushes.load(Ordering::Relaxed), 0);
        }
        assert!(CALLS.lock().unwrap().is_empty());
    }

    #[test]
    fn virtio_blk_proactive_drain_respects_cooldown_after_guest_flush() {
        static CALLS: Mutex<Vec<DiskFlush>> = Mutex::new(Vec::new());
        fn record_sync(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            CALLS.lock().unwrap().push(mode);
            Ok(())
        }
        CALLS.lock().unwrap().clear();

        let path = std::env::temp_dir().join(format!(
            "mp-blk-proactive-cooldown-{}.img",
            std::process::id()
        ));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        file.set_len(1 << 20).unwrap();
        let _ = std::fs::remove_file(&path);

        let metrics = Arc::new(BlkMetrics::default());
        // 1 KiB threshold, 60 s cooldown -> normal 1 KiB writes after a real
        // guest flush must NOT launch a proactive drain, whereas crossing 2x
        // (2 KiB emergency watermark) MUST still drain.
        let block = VirtioBlk::with_flush_policy_and_proactive_config(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Barrier, record_sync),
            1024,
            60_000,
        )
        .unwrap();
        let mut backing = vec![0u64; 1024];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

        const DESC: u64 = 0x100;
        const AVAIL: u64 = 0x300;
        const USED: u64 = 0x400;
        const HDR_W: u64 = 0x500;
        const HDR_F: u64 = 0x520;
        const DATA: u64 = 0x600;
        const ST_W: u64 = 0xA00;
        const ST_F: u64 = 0xA01;

        let write_desc = |idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = DESC + idx * 16;
            mem.write_slice(d, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };
        mem.write_u32(HDR_W, VIRTIO_BLK_T_OUT).unwrap();
        write_desc(0, HDR_W, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(1, DATA, 1024, VIRTQ_DESC_F_NEXT, 2);
        write_desc(2, ST_W, 1, VIRTQ_DESC_F_WRITE, 0);

        mem.write_u32(HDR_F, VIRTIO_BLK_T_FLUSH).unwrap();
        write_desc(3, HDR_F, 16, VIRTQ_DESC_F_NEXT, 4);
        write_desc(4, ST_F, 1, VIRTQ_DESC_F_WRITE, 0);

        for (reg, value) in [
            (0x030, 0),
            (0x038, 8),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }

        // 1. Real guest FLUSH establishes `last_host_sync_ms` (starts the 60s cooldown).
        mem.write_u16(AVAIL + 4, 3).unwrap();
        mem.write_u16_release(AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(1) {
            assert!(Instant::now() < limit, "initial guest flush stalled");
            thread::yield_now();
        }
        assert_eq!(metrics.flush_syncs.load(Ordering::Relaxed), 1);
        assert_eq!(metrics.proactive_flushes.load(Ordering::Relaxed), 0);

        // 2. First 1 KiB write meets the 1x threshold, but falls inside cooldown -> no proactive drain.
        mem.write_u16(AVAIL + 4 + 2, 0).unwrap();
        mem.write_u16_release(AVAIL + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(2) {
            assert!(Instant::now() < limit, "first write stalled");
            thread::yield_now();
        }
        thread::sleep(Duration::from_millis(30));
        assert_eq!(
            metrics.proactive_flushes.load(Ordering::Acquire),
            0,
            "proactive drain must stay suppressed inside cooldown after a guest flush"
        );

        // 3. Second 1 KiB write crosses the 2x (2 KiB) emergency watermark -> drains even inside cooldown.
        mem.write_u16(AVAIL + 4 + 4, 0).unwrap();
        mem.write_u16_release(AVAIL + 2, 3).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while metrics.proactive_flushes.load(Ordering::Acquire) < 1 {
            assert!(
                Instant::now() < limit,
                "emergency 2x proactive drain never ran inside cooldown"
            );
            thread::yield_now();
        }
        assert_eq!(
            *CALLS.lock().unwrap(),
            vec![DiskFlush::Barrier, DiskFlush::Fsync]
        );
    }

    #[test]
    fn virtio_blk_fsync_proactive_drain_uses_wider_backoff_and_4x_watermark() {
        static CALLS: Mutex<Vec<DiskFlush>> = Mutex::new(Vec::new());
        fn record(_fd: std::os::fd::RawFd, mode: DiskFlush) -> std::io::Result<()> {
            CALLS.lock().unwrap().push(mode);
            Ok(())
        }
        CALLS.lock().unwrap().clear();

        let path =
            std::env::temp_dir().join(format!("mp-blk-fsync-proactive-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let _ = std::fs::remove_file(&path);
        file.set_len(64 * 1024).unwrap();

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_flush_policy_and_proactive_config(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Fsync, record),
            1024,
            500, // 8x = 4000ms cooldown on Fsync; 4x = 4096B emergency watermark
        )
        .unwrap();
        block.shared.record_host_sync_completed();
        assert!(!block.shared.proactive_drain_due(1024));
        assert!(!block.shared.proactive_drain_due(2048));
        assert!(!block.shared.proactive_drain_due(3072));
        assert!(block.shared.proactive_drain_due(4096));
    }

    #[test]
    fn virtio_blk_adaptive_burst_coalesces_rapid_flushes_across_queues() {
        static SYNCS: AtomicU64 = AtomicU64::new(0);
        fn count_sync(_fd: std::os::fd::RawFd, _mode: DiskFlush) -> std::io::Result<()> {
            SYNCS.fetch_add(1, Ordering::AcqRel);
            Ok(())
        }
        SYNCS.store(0, Ordering::Release);

        let path =
            std::env::temp_dir().join(format!("mp-blk-burst-coalesce-{}.img", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let _ = std::fs::remove_file(&path);
        file.set_len(64 * 1024).unwrap();

        let metrics = Arc::new(BlkMetrics::default());
        let block = VirtioBlk::with_flush_coalesce_config(
            file,
            false,
            metrics.clone(),
            FlushPolicy::with_sync(DiskFlush::Fsync, count_sync),
            500,    // 500ms burst window
            40_000, // 40ms coalesce wait for deterministic test scheduling
        )
        .unwrap();

        let mut backing = vec![0u64; 8192];
        let mem = Arc::new(unsafe {
            GuestMemory::new(backing.as_mut_ptr().cast(), 0x4000_0000, backing.len() * 8)
        });
        let mut dev = VirtioMmioDevice::new(32, mem.clone(), Box::new(block));

        // Configure queue 0 and queue 1.
        const Q0_DESC: u64 = 0x4000_1000;
        const Q0_AVAIL: u64 = 0x4000_2000;
        const Q0_USED: u64 = 0x4000_3000;
        const Q1_DESC: u64 = 0x4000_4000;
        const Q1_AVAIL: u64 = 0x4000_5000;
        const Q1_USED: u64 = 0x4000_6000;
        const REQ_HDR: u64 = 0x4000_7000;
        const STATUS0: u64 = 0x4000_7100;
        const STATUS1: u64 = 0x4000_7110;
        const STATUS2: u64 = 0x4000_7120;
        const DATA_BUF: u64 = 0x4000_8000;

        for (q, desc, avail, used) in [
            (0u64, Q0_DESC, Q0_AVAIL, Q0_USED),
            (1u64, Q1_DESC, Q1_AVAIL, Q1_USED),
        ] {
            dev.mmio_write(0x030, 4, q);
            dev.mmio_write(0x038, 4, 16);
            dev.mmio_write(0x080, 4, desc & 0xffff_ffff);
            dev.mmio_write(0x084, 4, desc >> 32);
            dev.mmio_write(0x090, 4, avail & 0xffff_ffff);
            dev.mmio_write(0x094, 4, avail >> 32);
            dev.mmio_write(0x0a0, 4, used & 0xffff_ffff);
            dev.mmio_write(0x0a4, 4, used >> 32);
            dev.mmio_write(0x044, 4, 1);
        }

        // Write helper descriptor on Q0 (indices 0,1,2) and flush descriptors on Q0 (3,4) and Q1 (0,1).
        let write_hdr = [1u32, 0, 0, 0]; // VIRTIO_BLK_T_OUT
        for (i, &w) in write_hdr.iter().enumerate() {
            mem.write_u32(REQ_HDR + (i as u64) * 4, w).unwrap();
        }
        let flush_hdr = [4u32, 0, 0, 0]; // VIRTIO_BLK_T_FLUSH
        for (i, &w) in flush_hdr.iter().enumerate() {
            mem.write_u32(REQ_HDR + 32 + (i as u64) * 4, w).unwrap();
        }
        let put_desc = |base: u64, idx: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let a = base + idx * 16;
            mem.write_slice(a, 8)
                .unwrap()
                .copy_from_slice(&addr.to_le_bytes());
            mem.write_u32(a + 8, len).unwrap();
            mem.write_u16(a + 12, flags).unwrap();
            mem.write_u16(a + 14, next).unwrap();
        };
        // Q0: write at desc 0..2, flush at desc 3..4
        put_desc(Q0_DESC, 0, REQ_HDR, 16, 1, 1);
        put_desc(Q0_DESC, 1, DATA_BUF, 512, 1, 2);
        put_desc(Q0_DESC, 2, STATUS0, 1, 2, 0);
        put_desc(Q0_DESC, 3, REQ_HDR + 32, 16, 1, 4);
        put_desc(Q0_DESC, 4, STATUS1, 1, 2, 0);
        // Q1: flush at desc 0..1
        put_desc(Q1_DESC, 0, REQ_HDR + 32, 16, 1, 1);
        put_desc(Q1_DESC, 1, STATUS2, 1, 2, 0);

        // 1. Initial idle flush executes immediately (1 host sync) and arms the burst window.
        mem.write_u16(Q0_AVAIL + 4, 3).unwrap();
        mem.write_u16_release(Q0_AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 0);
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(Q0_USED + 2) != Some(1) {
            assert!(Instant::now() < limit, "idle flush stalled");
            thread::yield_now();
        }
        assert_eq!(SYNCS.load(Ordering::Acquire), 1);

        // 2. Dirty the disk, then submit a flush on Q0 and 5ms later a flush on Q1:
        // both arrive inside the 40ms burst coalescing window and must share 1 host sync.
        mem.write_u16(Q0_AVAIL + 6, 0).unwrap();
        mem.write_u16_release(Q0_AVAIL + 2, 2).unwrap();
        dev.mmio_write(0x050, 4, 0);
        while mem.read_u16_acquire(Q0_USED + 2) != Some(2) {
            assert!(Instant::now() < limit, "write stalled");
            thread::yield_now();
        }

        mem.write_u16(Q0_AVAIL + 8, 3).unwrap();
        mem.write_u16_release(Q0_AVAIL + 2, 3).unwrap();
        dev.mmio_write(0x050, 4, 0);
        thread::sleep(Duration::from_millis(5));
        mem.write_u16(Q1_AVAIL + 4, 0).unwrap();
        mem.write_u16_release(Q1_AVAIL + 2, 1).unwrap();
        dev.mmio_write(0x050, 4, 1);

        while mem.read_u16_acquire(Q0_USED + 2) != Some(3)
            || mem.read_u16_acquire(Q1_USED + 2) != Some(1)
        {
            assert!(Instant::now() < limit, "coalesced burst flushes stalled");
            thread::yield_now();
        }
        assert_eq!(
            SYNCS.load(Ordering::Acquire),
            2,
            "two flushes arriving 5ms apart during a burst must coalesce into one host sync"
        );
    }

    #[test]
    fn preadv_and_pwritev_exact_roundtrip_multi_iovec() {
        let path = std::env::temp_dir().join(format!("mp-iov-exact-{}", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let _ = std::fs::remove_file(&path);
        file.set_len(8192).unwrap();
        let fd = file.as_raw_fd();

        let a = [0x11u8; 1024];
        let b = [0x22u8; 2048];
        let c = [0x33u8; 512];
        let mut wiov = [
            libc::iovec {
                iov_base: a.as_ptr() as *mut libc::c_void,
                iov_len: a.len(),
            },
            libc::iovec {
                iov_base: b.as_ptr() as *mut libc::c_void,
                iov_len: b.len(),
            },
            libc::iovec {
                iov_base: c.as_ptr() as *mut libc::c_void,
                iov_len: c.len(),
            },
        ];
        assert!(pwritev_exact(fd, &mut wiov, 3584, 512));

        let mut ra = [0u8; 1024];
        let mut rb = [0u8; 2048];
        let mut rc = [0u8; 512];
        let mut riov = [
            libc::iovec {
                iov_base: ra.as_mut_ptr().cast(),
                iov_len: ra.len(),
            },
            libc::iovec {
                iov_base: rb.as_mut_ptr().cast(),
                iov_len: rb.len(),
            },
            libc::iovec {
                iov_base: rc.as_mut_ptr().cast(),
                iov_len: rc.len(),
            },
        ];
        assert!(preadv_exact(fd, &mut riov, 3584, 512));
        assert_eq!(ra, a);
        assert_eq!(rb, b);
        assert_eq!(rc, c);
    }

    #[test]
    fn virtio_blk_fast_kick_gates_until_ready_and_completes_io() {
        let path = std::env::temp_dir().join(format!("mp-blk-fk-{}", std::process::id()));
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let _ = std::fs::remove_file(&path);
        file.set_len(64 * 1024).unwrap();

        let metrics = Arc::new(BlkMetrics::default());
        let blk = VirtioBlk::with_queues_and_id(
            file,
            false,
            metrics.clone(),
            DiskFlush::Fsync,
            2,
            "fast-kick-test",
        )
        .unwrap();
        let mut backing = vec![0u8; 64 * 1024];
        let mem =
            Arc::new(unsafe { GuestMemory::new(backing.as_mut_ptr(), 0x1000, backing.len()) });
        let mut dev = VirtioMmioDevice::new(48, mem.clone(), Box::new(blk));
        let fk = dev.fast_kick().expect("VirtioBlk provides FastQueueKick");

        // Before queue_ready, fast_kick returns false so setup falls back to mmio_write.
        assert!(!fk.try_kick(0));
        assert!(!fk.try_kick(99));

        const DESC: u64 = 0x1000;
        const AVAIL: u64 = 0x2000;
        const USED: u64 = 0x3000;
        const HDR: u64 = 0x4000;
        const DATA: u64 = 0x5000;
        const ST: u64 = 0x6000;

        let write_desc = |i: u64, addr: u64, len: u32, flags: u16, next: u16| {
            let d = DESC + i * 16;
            mem.write_u32(d, addr as u32).unwrap();
            mem.write_u32(d + 4, (addr >> 32) as u32).unwrap();
            mem.write_u32(d + 8, len).unwrap();
            mem.write_u16(d + 12, flags).unwrap();
            mem.write_u16(d + 14, next).unwrap();
        };
        mem.write_u32(HDR, VIRTIO_BLK_T_OUT).unwrap();
        mem.write_slice(DATA, 512).unwrap().fill(0xAB);
        write_desc(0, HDR, 16, VIRTQ_DESC_F_NEXT, 1);
        write_desc(1, DATA, 512, VIRTQ_DESC_F_NEXT, 2);
        write_desc(2, ST, 1, VIRTQ_DESC_F_WRITE, 0);

        for (reg, value) in [
            (0x030, 0),
            (0x038, 8),
            (0x080, DESC),
            (0x090, AVAIL),
            (0x0a0, USED),
            (0x044, 1),
        ] {
            dev.mmio_write(reg, 4, value);
        }

        // Now queue 0 is ready: kick via FastQueueKick without locking VirtioMmioDevice.
        mem.write_u16(AVAIL + 4, 0).unwrap();
        mem.write_u16_release(AVAIL + 2, 1).unwrap();
        assert!(fk.try_kick(0));
        let limit = Instant::now() + COMPLETION_BOUND;
        while mem.read_u16_acquire(USED + 2) != Some(1) {
            assert!(Instant::now() < limit, "fast_kick block write stalled");
            thread::yield_now();
        }
        assert_eq!(mem.read_slice(ST, 1).unwrap()[0], 0);
        assert_eq!(metrics.write_ops.load(Ordering::Relaxed), 1);

        // Reset disables fast_kick again until re-armed.
        dev.mmio_write(0x070, 4, 0);
        assert!(!fk.try_kick(0));
    }

    #[test]
    fn virtio_blk_online_grow_updates_capacity_config_gen_and_irq() {
        let mut path = std::env::temp_dir();
        path.push(format!("mp-vmm-blk-grow-{}.img", std::process::id()));
        let f = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        f.set_len(64 * 1024).unwrap();
        let metrics = Arc::new(BlkMetrics::default());
        let blk = VirtioBlk::with_queues_and_id(
            f,
            false,
            metrics,
            DiskFlush::Fsync,
            1,
            "micropod-grow-test",
        )
        .unwrap();
        let resizer = blk.resize_handle();
        let mut ram = vec![0u8; 64 * 1024];
        let mem = Arc::new(unsafe { GuestMemory::new(ram.as_mut_ptr(), 0x4000_0000, ram.len()) });
        let dev = VirtioMmioDevice::new(0, mem, Box::new(blk));

        let before_gen = dev.mmio_read(0x0fc, 4);
        assert_eq!(resizer.capacity_bytes(), 64 * 1024);

        // Shrink and unaligned sizes must fail cleanly.
        assert!(resizer.grow(32 * 1024).is_err());
        assert!(resizer.grow(64 * 1024 + 512).is_err());

        // Live online grow to 128 KiB updates file size, config space, config_generation, and IRQ status.
        let after = resizer.grow(128 * 1024).unwrap();
        assert_eq!(after, 128 * 1024);
        assert_eq!(resizer.capacity_bytes(), 128 * 1024);
        assert_eq!(std::fs::metadata(&path).unwrap().len(), 128 * 1024);
        let cap_lo = dev.mmio_read(0x100, 4) as u64;
        let cap_hi = dev.mmio_read(0x104, 4) as u64;
        assert_eq!((cap_hi << 32) | cap_lo, (128 * 1024) / 512);
        assert_eq!(dev.mmio_read(0x0fc, 4), before_gen.wrapping_add(1));
        assert_ne!(
            dev.mmio_read(0x060, 4) & 0x2,
            0,
            "expected VIRTIO_MMIO_INT_CONFIG"
        );
        let _ = std::fs::remove_file(&path);
    }
}
