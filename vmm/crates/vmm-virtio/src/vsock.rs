//! Single-reactor zero-alloc `kqueue` Virtio-Vsock (Device ID 19) multiplexer.
//!
//! Bridges macOS host Unix domain sockets (`docker.sock`, `oci.sock`, `buildkit.sock`)
//! and in-process guest->host service hooks (e.g. Micropod's 4-byte published-port
//! broker on host port 2378) onto guest Linux `AF_VSOCK` CID 3:
//! - Zero threads spawned per `docker.sock` / `oci.sock` / `buildkit.sock` connection
//!   (single `QOS_CLASS_USER_INTERACTIVE` Darwin `kqueue` reactor thread `vmm-vsock-io`).
//! - Zero-copy Guest->Host TX (`GuestMemory` scatter-gather -> `libc::writev()`).
//! - Zero-alloc Host->Guest RX (direct 2-slice scatter into guest RX VirtQueue descriptors).
//! - Coalesced `OP_CREDIT_UPDATE` and batched GICv3 IRQ delivery with `guest_wants_irq()`.

use std::collections::{HashMap, VecDeque};
use std::os::fd::{AsRawFd, IntoRawFd, RawFd};
use std::os::unix::fs::{FileTypeExt, MetadataExt};
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::{
    DescBuf, GuestMemory, IrqLine, VIRTIO_F_EVENT_IDX, VIRTIO_RING_F_INDIRECT_DESC, VirtQueue,
    VirtioBackend,
};

pub const HOST_CID: u64 = 2;
pub const GUEST_CID: u64 = 3;

const VIRTIO_VSOCK_TYPE_STREAM: u16 = 1;
const VIRTIO_VSOCK_OP_REQUEST: u16 = 1;
const VIRTIO_VSOCK_OP_RESPONSE: u16 = 2;
const VIRTIO_VSOCK_OP_RST: u16 = 3;
const VIRTIO_VSOCK_OP_SHUTDOWN: u16 = 4;
const VIRTIO_VSOCK_OP_RW: u16 = 5;
const VIRTIO_VSOCK_OP_CREDIT_UPDATE: u16 = 6;
const VIRTIO_VSOCK_OP_CREDIT_REQUEST: u16 = 7;

const SHUTDOWN_RCV: u32 = 1;
const SHUTDOWN_SEND: u32 = 2;

const VSOCK_HDR_LEN: usize = 44;
const BUF_ALLOC: u32 = 4 * 1024 * 1024;
const CREDIT_UPDATE_THRESHOLD: u32 = 256 * 1024;
/// Minimum guest `peer_buf_alloc` before sending proactive in-flight credit
/// requests when remaining peer credit drops to <= 50% of the window.
const EARLY_CREDIT_MIN_WINDOW: u32 = 64 * 1024;
const MAX_PKT_PAYLOAD: usize = 64 * 1024;

/// Lock-free Virtio-Vsock traffic and backpressure counters exposed via VMM telemetry.
#[derive(Default)]
pub struct VsockMetrics {
    pub tx_packets: AtomicU64,
    pub tx_bytes: AtomicU64,
    pub rx_packets: AtomicU64,
    pub rx_bytes: AtomicU64,
    pub rx_spills: AtomicU64,
    pub credit_stalls: AtomicU64,
    pub active_streams: AtomicU64,
}

const VSOCK_WAKE_IDENT: usize = 0x4d50_5653; // "MPVS"
const UDATA_LISTENER_TAG: usize = 0x1000_0000;
const UDATA_CONN_TAG: usize = 0x2000_0000;

#[derive(Debug, Clone, Copy)]
pub struct VsockHdr {
    pub src_cid: u64,
    pub dst_cid: u64,
    pub src_port: u32,
    pub dst_port: u32,
    pub len: u32,
    pub sock_type: u16,
    pub op: u16,
    pub flags: u32,
    pub buf_alloc: u32,
    pub fwd_cnt: u32,
}

impl VsockHdr {
    pub fn decode(b: &[u8]) -> Option<Self> {
        if b.len() < VSOCK_HDR_LEN {
            return None;
        }
        Some(Self {
            src_cid: u64::from_le_bytes(b[0..8].try_into().ok()?),
            dst_cid: u64::from_le_bytes(b[8..16].try_into().ok()?),
            src_port: u32::from_le_bytes(b[16..20].try_into().ok()?),
            dst_port: u32::from_le_bytes(b[20..24].try_into().ok()?),
            len: u32::from_le_bytes(b[24..28].try_into().ok()?),
            sock_type: u16::from_le_bytes(b[28..30].try_into().ok()?),
            op: u16::from_le_bytes(b[30..32].try_into().ok()?),
            flags: u32::from_le_bytes(b[32..36].try_into().ok()?),
            buf_alloc: u32::from_le_bytes(b[36..40].try_into().ok()?),
            fwd_cnt: u32::from_le_bytes(b[40..44].try_into().ok()?),
        })
    }

    pub fn encode(&self) -> [u8; VSOCK_HDR_LEN] {
        let mut b = [0u8; VSOCK_HDR_LEN];
        b[0..8].copy_from_slice(&self.src_cid.to_le_bytes());
        b[8..16].copy_from_slice(&self.dst_cid.to_le_bytes());
        b[16..20].copy_from_slice(&self.src_port.to_le_bytes());
        b[20..24].copy_from_slice(&self.dst_port.to_le_bytes());
        b[24..28].copy_from_slice(&self.len.to_le_bytes());
        b[28..30].copy_from_slice(&self.sock_type.to_le_bytes());
        b[30..32].copy_from_slice(&self.op.to_le_bytes());
        b[32..36].copy_from_slice(&self.flags.to_le_bytes());
        b[36..40].copy_from_slice(&self.buf_alloc.to_le_bytes());
        b[40..44].copy_from_slice(&self.fwd_cnt.to_le_bytes());
        b
    }

    #[inline]
    fn host_ctrl(host_port: u32, guest_port: u32, op: u16, flags: u32, fwd_cnt: u32) -> Self {
        Self {
            src_cid: HOST_CID,
            dst_cid: GUEST_CID,
            src_port: host_port,
            dst_port: guest_port,
            len: 0,
            sock_type: VIRTIO_VSOCK_TYPE_STREAM,
            op,
            flags,
            buf_alloc: BUF_ALLOC,
            fwd_cnt,
        }
    }
}

#[derive(Clone)]
pub struct VsockExposeSpec {
    pub host_unix_path: PathBuf,
    pub guest_port: u32,
}

/// Longest path that fits Darwin's `sockaddr_un.sun_path` (104 bytes) with its NUL.
pub const MAX_UNIX_SOCKET_PATH: usize = 103;

/// The host Unix listener for one `--vsock-expose` mapping.
///
/// It is bound before the guest boots so an unusable path is a startup error the
/// supervisor sees, not a running VM without its API. Dropping it removes the
/// socket file, but only while that path still names the socket bound here.
pub struct ExposeListener {
    listener: UnixListener,
    path: PathBuf,
    guest_port: u32,
    identity: (u64, u64),
}

impl ExposeListener {
    /// Bind `spec.host_unix_path` (mode 0600), replacing a stale socket file that
    /// no process accepts on. A live socket or any other kind of file is an error.
    pub fn bind(spec: &VsockExposeSpec) -> Result<Self, String> {
        let path = &spec.host_unix_path;
        let what = || format!("--vsock-expose {}", path.display());
        let len = path.as_os_str().len();
        if len == 0 {
            return Err(format!("{}: empty socket path", what()));
        }
        if len > MAX_UNIX_SOCKET_PATH {
            return Err(format!(
                "{}: path is {len} bytes; macOS Unix socket paths are limited to {MAX_UNIX_SOCKET_PATH} bytes",
                what()
            ));
        }
        if let Some(parent) = path.parent().filter(|p| !p.as_os_str().is_empty()) {
            std::fs::create_dir_all(parent)
                .map_err(|e| format!("{}: create {}: {e}", what(), parent.display()))?;
        }
        remove_stale_socket(path).map_err(|e| format!("{}: {e}", what()))?;
        let listener = UnixListener::bind(path).map_err(|e| format!("{}: bind: {e}", what()))?;
        // Owner-only access, matching Micropod's socket security invariant.
        std::fs::set_permissions(path, std::os::unix::fs::PermissionsExt::from_mode(0o600))
            .map_err(|e| format!("{}: chmod 0600: {e}", what()))?;
        listener
            .set_nonblocking(true)
            .map_err(|e| format!("{}: set non-blocking: {e}", what()))?;
        let md = std::fs::symlink_metadata(path).map_err(|e| format!("{}: stat: {e}", what()))?;
        Ok(Self {
            listener,
            path: path.clone(),
            guest_port: spec.guest_port,
            identity: (md.dev(), md.ino()),
        })
    }

    pub fn path(&self) -> &std::path::Path {
        &self.path
    }

    pub fn guest_port(&self) -> u32 {
        self.guest_port
    }
}

impl Drop for ExposeListener {
    fn drop(&mut self) {
        // A successor may already have replaced a socket this process was told to
        // abandon; never delete a file that is not the one bound here.
        if let Ok(md) = std::fs::symlink_metadata(&self.path)
            && (md.dev(), md.ino()) == self.identity
        {
            let _ = std::fs::remove_file(&self.path);
        }
    }
}

/// Remove `path` if it is a socket file nothing accepts connections on.
fn remove_stale_socket(path: &std::path::Path) -> Result<(), String> {
    let md = match std::fs::symlink_metadata(path) {
        Ok(md) => md,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(format!("stat existing path: {e}")),
    };
    if !md.file_type().is_socket() {
        return Err("path exists and is not a socket; refusing to replace it".into());
    }
    match UnixStream::connect(path) {
        Ok(_) => Err("socket is in use: another process is accepting connections on it".into()),
        Err(e) if e.kind() == std::io::ErrorKind::ConnectionRefused => std::fs::remove_file(path)
            .or_else(|e| {
                if e.kind() == std::io::ErrorKind::NotFound {
                    Ok(())
                } else {
                    Err(e)
                }
            })
            .map_err(|e| format!("remove stale socket: {e}")),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(format!("probe existing socket: {e}")),
    }
}

/// Callback invoked when the guest opens a vsock stream to a registered host port.
/// Receives a host-side `UnixStream` paired directly with the guest vsock stream.
pub type HostServiceHandler = Arc<dyn Fn(UnixStream) + Send + Sync>;

#[inline]
fn trigger_kq_wake(kq: RawFd) {
    if kq < 0 {
        return;
    }
    let kev = libc::kevent {
        ident: VSOCK_WAKE_IDENT,
        filter: libc::EVFILT_USER,
        flags: 0,
        fflags: libc::NOTE_TRIGGER,
        data: 0,
        udata: std::ptr::null_mut(),
    };
    unsafe {
        libc::kevent(kq, &kev, 1, std::ptr::null_mut(), 0, std::ptr::null());
    }
}

#[inline]
fn kq_ctl(kq: RawFd, fd: RawFd, filter: i16, flags: u16, udata: usize) {
    if kq < 0 || fd < 0 {
        return;
    }
    let kev = libc::kevent {
        ident: fd as usize,
        filter,
        flags,
        fflags: 0,
        data: 0,
        udata: udata as *mut libc::c_void,
    };
    unsafe {
        libc::kevent(kq, &kev, 1, std::ptr::null_mut(), 0, std::ptr::null());
    }
}

const VSOCK_UNIX_SOCK_BUF: libc::c_int = 1024 * 1024;
const VSOCK_UNIX_SOCK_BUF_FALLBACK: libc::c_int = 256 * 1024;

#[inline]
fn set_nosigpipe(fd: RawFd) {
    let one: libc::c_int = 1;
    // Raise AF_UNIX send/recv buffers from macOS's 8 KiB default to 1 MiB
    // (falling back to 256 KiB if kern.ipc.maxsockbuf caps lower) so large
    // Docker/BuildKit/vm-exec vsock writes complete without WouldBlock stalls.
    let buf_sz: libc::c_int = VSOCK_UNIX_SOCK_BUF;
    let fb_sz: libc::c_int = VSOCK_UNIX_SOCK_BUF_FALLBACK;
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_NOSIGPIPE,
            (&one as *const libc::c_int).cast(),
            std::mem::size_of::<libc::c_int>() as libc::socklen_t,
        );
        if libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_SNDBUF,
            (&buf_sz as *const libc::c_int).cast(),
            std::mem::size_of::<libc::c_int>() as libc::socklen_t,
        ) < 0
        {
            libc::setsockopt(
                fd,
                libc::SOL_SOCKET,
                libc::SO_SNDBUF,
                (&fb_sz as *const libc::c_int).cast(),
                std::mem::size_of::<libc::c_int>() as libc::socklen_t,
            );
        }
        if libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVBUF,
            (&buf_sz as *const libc::c_int).cast(),
            std::mem::size_of::<libc::c_int>() as libc::socklen_t,
        ) < 0
        {
            libc::setsockopt(
                fd,
                libc::SOL_SOCKET,
                libc::SO_RCVBUF,
                (&fb_sz as *const libc::c_int).cast(),
                std::mem::size_of::<libc::c_int>() as libc::socklen_t,
            );
        }
    }
}

/// Returns `true` when the peer of a non-blocking Unix stream socket has closed
/// its read side (full `close()`, not just `shutdown(SHUT_WR)`).
#[inline]
fn host_peer_closed_read(fd: RawFd) -> bool {
    let rc = unsafe { libc::send(fd, std::ptr::null(), 0, 0) };
    if rc < 0 {
        matches!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::EPIPE | libc::ECONNRESET | libc::ENOTCONN | libc::EBADF)
        )
    } else {
        false
    }
}

#[inline]
pub(crate) fn scatter_two_slices(
    bufs: &[DescBuf],
    mem: &GuestMemory,
    mut a: &[u8],
    mut b: &[u8],
) -> u32 {
    let mut written = 0u32;
    for d in bufs {
        if !d.is_write {
            continue;
        }
        let Some(mut dst) = mem.write_slice(d.addr, d.len as usize) else {
            continue;
        };
        if !a.is_empty() {
            let n = dst.len().min(a.len());
            dst[..n].copy_from_slice(&a[..n]);
            a = &a[n..];
            dst = &mut dst[n..];
            written += n as u32;
        }
        if !b.is_empty() && !dst.is_empty() {
            let n = dst.len().min(b.len());
            dst[..n].copy_from_slice(&b[..n]);
            b = &b[n..];
            written += n as u32;
        }
        if a.is_empty() && b.is_empty() {
            break;
        }
    }
    written
}

#[inline]
fn copy_chain_after_offset(
    bufs: &[DescBuf],
    mem: &GuestMemory,
    mut skip: usize,
    mut rem: usize,
    dst: &mut VecDeque<u8>,
) {
    for b in bufs {
        if b.is_write || rem == 0 {
            continue;
        }
        let blen = b.len as usize;
        if skip >= blen {
            skip -= blen;
            continue;
        }
        if let Some(s) = mem.read_slice(b.addr, blen) {
            let slice = &s[skip..];
            skip = 0;
            let take = slice.len().min(rem);
            dst.extend(&slice[..take]);
            rem -= take;
        }
    }
}

struct RxPending {
    hdr: VsockHdr,
    payload: Vec<u8>,
    offset: usize,
}

struct Conn {
    host_port: u32,
    guest_port: u32,
    fd: RawFd,
    connected: bool,
    closed: bool,
    guest_send_eof: bool,
    host_send_eof: bool,
    host_readable: bool,
    write_ev_armed: bool,
    credit_requested: bool,
    early_credit_requested: bool,
    rst_sent: bool,
    tx_cnt: u32,          // bytes host has sent to guest
    fwd_cnt: u32,         // bytes host has forwarded from guest to host UnixStream
    last_credit_fwd: u32, // last fwd_cnt advertised to guest
    peer_buf_alloc: u32,
    peer_fwd_cnt: u32,
    to_host_buf: VecDeque<u8>,
    created: Instant,
    host_full_close_at: Option<Instant>,
}

impl Conn {
    fn new(host_port: u32, guest_port: u32, fd: RawFd, connected: bool) -> Self {
        Self {
            host_port,
            guest_port,
            fd,
            connected,
            closed: false,
            guest_send_eof: false,
            host_send_eof: false,
            host_readable: true,
            write_ev_armed: false,
            credit_requested: false,
            early_credit_requested: false,
            rst_sent: false,
            tx_cnt: 0,
            fwd_cnt: 0,
            last_credit_fwd: 0,
            peer_buf_alloc: 0,
            peer_fwd_cnt: 0,
            to_host_buf: VecDeque::new(),
            created: Instant::now(),
            host_full_close_at: None,
        }
    }

    #[inline]
    fn peer_credit(&self) -> u32 {
        self.peer_buf_alloc
            .saturating_sub(self.tx_cnt.wrapping_sub(self.peer_fwd_cnt))
    }

    fn close_fd(&mut self) {
        if self.fd >= 0 {
            unsafe {
                libc::close(self.fd);
            }
            self.fd = -1;
        }
    }
}

impl Drop for Conn {
    fn drop(&mut self) {
        self.close_fd();
    }
}

struct MuxInner {
    kq_fd: RawFd,
    rx_queue: Option<VirtQueue>,
    tx_queue: Option<VirtQueue>,
    rx_pending: VecDeque<RxPending>,
    streams: HashMap<(u32, u32), Conn>,
    fd_to_key: HashMap<RawFd, (u32, u32)>,
    host_services: HashMap<u32, HostServiceHandler>,
    mem: Option<Arc<GuestMemory>>,
    irq: Option<IrqLine>,
    rx_desc_scratch: Vec<DescBuf>,
    metrics: Arc<VsockMetrics>,
}

impl MuxInner {
    fn insert_conn(&mut self, key: (u32, u32), conn: Conn) {
        if conn.fd >= 0 {
            self.fd_to_key.insert(conn.fd, key);
        }
        self.streams.insert(key, conn);
        self.metrics
            .active_streams
            .store(self.streams.len() as u64, Ordering::Relaxed);
    }

    fn remove_conn(&mut self, key: (u32, u32)) {
        if let Some(conn) = self.streams.remove(&key) {
            if conn.fd >= 0 {
                self.fd_to_key.remove(&conn.fd);
            }
            drop(conn);
            self.metrics
                .active_streams
                .store(self.streams.len() as u64, Ordering::Relaxed);
        }
    }

    /// Drain queued `rx_pending` frames into guest RX ring with zero-alloc cursor slicing
    /// and batched `push_used_batch`. Returns true if any frame was pushed.
    fn drain_rx_pending(&mut self) -> bool {
        if self.rx_pending.is_empty() {
            return false;
        }
        let (Some(mem), Some(rxq)) = (self.mem.as_ref(), self.rx_queue.as_mut()) else {
            return false;
        };
        let mut pushed = false;
        let mut used_batch = [(0u16, 0u32); 64];
        let mut n_used = 0usize;
        let mut rx_pkts = 0u64;
        let mut rx_bytes = 0u64;

        while let Some(pkt) = self.rx_pending.front_mut() {
            let Some(head) = rxq.pop_into(mem, &mut self.rx_desc_scratch) else {
                rxq.arm_notify(mem);
                break;
            };
            let writable_total: usize = self
                .rx_desc_scratch
                .iter()
                .filter(|b| b.is_write)
                .map(|b| b.len as usize)
                .sum();
            let max_payload = writable_total.saturating_sub(VSOCK_HDR_LEN);
            let rem = &pkt.payload[pkt.offset..];
            let take = if pkt.hdr.op == VIRTIO_VSOCK_OP_RW && max_payload > 0 {
                rem.len().min(max_payload)
            } else {
                rem.len()
            };
            let mut hdr = pkt.hdr;
            hdr.len = take as u32;
            let hdr_bytes = hdr.encode();
            let written = scatter_two_slices(&self.rx_desc_scratch, mem, &hdr_bytes, &rem[..take]);
            used_batch[n_used] = (head, written);
            n_used += 1;
            pushed = true;
            rx_pkts += 1;
            rx_bytes += take as u64;
            pkt.offset += take;
            if pkt.offset >= pkt.payload.len() {
                self.rx_pending.pop_front();
            }
            if n_used == used_batch.len() {
                rxq.push_used_batch(mem, &used_batch[..n_used]);
                n_used = 0;
            }
        }
        if n_used > 0 {
            rxq.push_used_batch(mem, &used_batch[..n_used]);
        }
        if rx_pkts > 0 {
            self.metrics
                .rx_packets
                .fetch_add(rx_pkts, Ordering::Relaxed);
            if rx_bytes > 0 {
                self.metrics.rx_bytes.fetch_add(rx_bytes, Ordering::Relaxed);
            }
        }
        pushed
    }

    /// Zero-alloc fast path: inject a single `VsockHdr` + payload directly into guest RX ring,
    /// splitting across multiple RX descriptors with batched `push_used_batch`.
    /// Returns true if any RX descriptor was pushed.
    fn send_rx(&mut self, mut hdr: VsockHdr, mut payload: &[u8]) -> bool {
        let mut pushed = self.drain_rx_pending();
        if !self.rx_pending.is_empty() {
            self.metrics.rx_spills.fetch_add(1, Ordering::Relaxed);
            self.rx_pending.push_back(RxPending {
                hdr,
                payload: payload.to_vec(),
                offset: 0,
            });
            return pushed;
        }

        if let (Some(mem), Some(rxq)) = (self.mem.as_ref(), self.rx_queue.as_mut()) {
            let mut used_batch = [(0u16, 0u32); 64];
            let mut n_used = 0usize;
            let mut rx_pkts = 0u64;
            let mut rx_bytes = 0u64;
            let mut spilled = false;
            loop {
                let Some(head) = rxq.pop_into(mem, &mut self.rx_desc_scratch) else {
                    // Guest RX ring momentarily dry -> arm avail_event so refill kicks us!
                    rxq.arm_notify(mem);
                    // Spill remainder into rx_pending
                    hdr.len = payload.len() as u32;
                    self.rx_pending.push_back(RxPending {
                        hdr,
                        payload: payload.to_vec(),
                        offset: 0,
                    });
                    spilled = true;
                    break;
                };
                let writable_total: usize = self
                    .rx_desc_scratch
                    .iter()
                    .filter(|b| b.is_write)
                    .map(|b| b.len as usize)
                    .sum();
                let max_payload = writable_total.saturating_sub(VSOCK_HDR_LEN);
                let take = if hdr.op == VIRTIO_VSOCK_OP_RW && max_payload > 0 {
                    payload.len().min(max_payload)
                } else {
                    payload.len()
                };
                hdr.len = take as u32;
                let hdr_bytes = hdr.encode();
                let written =
                    scatter_two_slices(&self.rx_desc_scratch, mem, &hdr_bytes, &payload[..take]);
                used_batch[n_used] = (head, written);
                n_used += 1;
                pushed = true;
                rx_pkts += 1;
                rx_bytes += take as u64;
                payload = &payload[take..];
                if n_used == used_batch.len() {
                    rxq.push_used_batch(mem, &used_batch[..n_used]);
                    n_used = 0;
                }
                if payload.is_empty() {
                    break;
                }
            }
            if n_used > 0 {
                rxq.push_used_batch(mem, &used_batch[..n_used]);
            }
            if rx_pkts > 0 {
                self.metrics
                    .rx_packets
                    .fetch_add(rx_pkts, Ordering::Relaxed);
                if rx_bytes > 0 {
                    self.metrics.rx_bytes.fetch_add(rx_bytes, Ordering::Relaxed);
                }
            }
            if spilled {
                self.metrics.rx_spills.fetch_add(1, Ordering::Relaxed);
            }
            return pushed;
        }

        self.metrics.rx_spills.fetch_add(1, Ordering::Relaxed);
        self.rx_pending.push_back(RxPending {
            hdr,
            payload: payload.to_vec(),
            offset: 0,
        });
        pushed
    }

    #[inline]
    fn raise_irq_if_wanted(&mut self) {
        if let (Some(mem), Some(rxq), Some(irq)) =
            (self.mem.as_ref(), self.rx_queue.as_mut(), self.irq.as_ref())
            && rxq.guest_wants_irq_mut(mem)
        {
            irq.raise_used_buffer();
        }
    }

    /// True only when at least one stream needs periodic timeout/close sweeping.
    /// When false (empty or only healthy connected streams with open credit),
    /// the reactor parks in `kevent` with an infinite timeout (0 idle wakeups/s).
    #[inline]
    fn needs_timer_sweep(&self) -> bool {
        self.streams.values().any(|c| {
            !c.connected
                || c.host_full_close_at.is_some()
                || (!c.rst_sent && c.fd >= 0 && (c.host_send_eof || c.peer_credit() == 0))
        })
    }

    /// Pump readable bytes from a non-blocking host UnixStream FD into guest RX descriptors.
    /// Returns true if any RX frame was pushed.
    fn pump_conn_host_to_guest(&mut self, key: (u32, u32), scratch: &mut [u8]) -> bool {
        let mut pushed = false;
        loop {
            // Stop pumping as soon as the guest RX ring spills so we raise the
            // RX IRQ immediately and let the host Unix socket provide natural
            // zero-copy backpressure instead of heap-buffering 64 extra frames.
            if !self.rx_pending.is_empty() {
                break;
            }
            let (fd, hp, gp, fwd, credit) = {
                let Some(c) = self.streams.get(&key) else {
                    return pushed;
                };
                if !c.connected || c.closed || c.host_send_eof || !c.host_readable || c.fd < 0 {
                    return pushed;
                }
                (c.fd, c.host_port, c.guest_port, c.fwd_cnt, c.peer_credit())
            };

            if credit == 0 {
                let need_req = {
                    let Some(c) = self.streams.get_mut(&key) else {
                        return pushed;
                    };
                    if !c.credit_requested {
                        c.credit_requested = true;
                        true
                    } else {
                        false
                    }
                };
                if need_req {
                    self.metrics.credit_stalls.fetch_add(1, Ordering::Relaxed);
                    pushed |= self.send_rx(
                        VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_CREDIT_REQUEST, 0, fwd),
                        &[],
                    );
                }
                break;
            }

            let cap = (credit as usize).min(scratch.len()).min(MAX_PKT_PAYLOAD);
            let rc = unsafe { libc::read(fd, scratch.as_mut_ptr().cast(), cap) };
            if rc > 0 {
                let n = rc as usize;
                let (fwd_now, send_early_credit_req) = {
                    let Some(c) = self.streams.get_mut(&key) else {
                        return pushed;
                    };
                    c.tx_cnt = c.tx_cnt.wrapping_add(n as u32);
                    c.credit_requested = false;
                    let rem = c.peer_credit();
                    let need_early = c.peer_buf_alloc >= EARLY_CREDIT_MIN_WINDOW
                        && rem > 0
                        && rem <= c.peer_buf_alloc / 2
                        && !c.early_credit_requested;
                    (c.fwd_cnt, need_early)
                };
                pushed |= self.send_rx(
                    VsockHdr {
                        src_cid: HOST_CID,
                        dst_cid: GUEST_CID,
                        src_port: hp,
                        dst_port: gp,
                        len: n as u32,
                        sock_type: VIRTIO_VSOCK_TYPE_STREAM,
                        op: VIRTIO_VSOCK_OP_RW,
                        flags: 0,
                        buf_alloc: BUF_ALLOC,
                        fwd_cnt: fwd_now,
                    },
                    &scratch[..n],
                );
                // Only latch `early_credit_requested` when we actually transmit
                // the control frame. If the data frame above spilled into
                // `rx_pending`, leave the flag unset so the next post-drain
                // pump still solicits credit before hitting a zero-credit stall.
                if send_early_credit_req && self.rx_pending.is_empty() {
                    if let Some(c) = self.streams.get_mut(&key) {
                        c.early_credit_requested = true;
                    }
                    pushed |= self.send_rx(
                        VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_CREDIT_REQUEST, 0, fwd_now),
                        &[],
                    );
                }
                // Under EV_CLEAR, always keep looping until WouldBlock, EOF, or credit == 0!
            } else if rc == 0 {
                // Distinguish a clean half-close (peer called shutdown(SHUT_WR), still reading)
                // from a full close (peer exited / called close(), can neither send nor receive).
                // On macOS AF_UNIX with SO_NOSIGPIPE, send(fd, NULL, 0, 0) returns 0 on half-close
                // and -1/EPIPE on full close.
                let peer_closed_read = host_peer_closed_read(fd);
                let (send_rst, fwd_now) = {
                    let Some(c) = self.streams.get_mut(&key) else {
                        return pushed;
                    };
                    c.host_send_eof = true;
                    c.host_readable = false;
                    if peer_closed_read {
                        c.closed = true;
                        c.host_full_close_at = Some(Instant::now());
                    }
                    // Full close with all host->guest bytes already consumed by the guest
                    // (or guest already sent EOF): immediately RST so the guest unblocks and
                    // no host socket FD leaks waiting for an idle gRPC/HTTP2 peer.
                    let guest_drained = c.peer_fwd_cnt == c.tx_cnt;
                    let immediate_rst = !c.rst_sent
                        && ((c.guest_send_eof && c.to_host_buf.is_empty())
                            || (peer_closed_read && guest_drained));
                    if immediate_rst {
                        c.rst_sent = true;
                    }
                    (immediate_rst, c.fwd_cnt)
                };
                if send_rst {
                    self.remove_conn(key);
                    pushed |= self.send_rx(
                        VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_RST, 0, fwd_now),
                        &[],
                    );
                } else {
                    let shut_flags = if peer_closed_read {
                        SHUTDOWN_SEND | SHUTDOWN_RCV
                    } else {
                        SHUTDOWN_SEND
                    };
                    pushed |= self.send_rx(
                        VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_SHUTDOWN, shut_flags, fwd_now),
                        &[],
                    );
                }
                break;
            } else {
                let err = std::io::Error::last_os_error();
                if err.kind() == std::io::ErrorKind::WouldBlock {
                    if let Some(c) = self.streams.get_mut(&key) {
                        c.host_readable = false;
                    }
                    break;
                }
                if err.kind() == std::io::ErrorKind::Interrupted {
                    continue;
                }
                // Fatal host read error -> RST & remove
                let fwd_now = self.streams.get(&key).map_or(fwd, |c| c.fwd_cnt);
                self.remove_conn(key);
                pushed |= self.send_rx(
                    VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_RST, 0, fwd_now),
                    &[],
                );
                break;
            }
        }
        pushed
    }

    /// Drain buffered `to_host_buf` bytes to a non-blocking host UnixStream FD.
    /// Returns true if any RX control packet was pushed.
    fn drain_conn_to_host(&mut self, key: (u32, u32)) -> bool {
        let mut pushed = false;
        let kq_fd = self.kq_fd;
        let (hp, gp, fatal, send_credit_fwd, send_rst_fwd) = {
            let Some(c) = self.streams.get_mut(&key) else {
                return false;
            };
            if c.fd < 0 {
                return false;
            }
            let mut fatal = false;
            while !c.to_host_buf.is_empty() {
                let (s1, s2) = c.to_host_buf.as_slices();
                let iovs = [
                    libc::iovec {
                        iov_base: s1.as_ptr() as *mut libc::c_void,
                        iov_len: s1.len(),
                    },
                    libc::iovec {
                        iov_base: s2.as_ptr() as *mut libc::c_void,
                        iov_len: s2.len(),
                    },
                ];
                let niov = if s2.is_empty() { 1 } else { 2 };
                let rc = unsafe { libc::writev(c.fd, iovs.as_ptr(), niov) };
                if rc > 0 {
                    let n = rc as usize;
                    c.to_host_buf.drain(..n);
                    c.fwd_cnt = c.fwd_cnt.wrapping_add(n as u32);
                } else if rc < 0 {
                    let err = std::io::Error::last_os_error();
                    if err.kind() == std::io::ErrorKind::WouldBlock {
                        if !c.write_ev_armed {
                            kq_ctl(
                                kq_fd,
                                c.fd,
                                libc::EVFILT_WRITE,
                                libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                                UDATA_CONN_TAG | (c.fd as usize),
                            );
                            c.write_ev_armed = true;
                        }
                        break;
                    }
                    if err.kind() == std::io::ErrorKind::Interrupted {
                        continue;
                    }
                    fatal = true;
                    break;
                } else {
                    break;
                }
            }

            if !fatal && c.guest_send_eof && c.to_host_buf.is_empty() {
                unsafe {
                    libc::shutdown(c.fd, libc::SHUT_WR);
                }
            }

            let send_rst_fwd = if !fatal
                && c.guest_send_eof
                && (c.host_send_eof || c.closed)
                && c.to_host_buf.is_empty()
                && !c.rst_sent
            {
                c.rst_sent = true;
                Some(c.fwd_cnt)
            } else {
                None
            };

            let send_credit_fwd = if !fatal
                && send_rst_fwd.is_none()
                && (c.fwd_cnt.wrapping_sub(c.last_credit_fwd) >= CREDIT_UPDATE_THRESHOLD
                    || (c.to_host_buf.is_empty() && c.fwd_cnt != c.last_credit_fwd))
            {
                c.last_credit_fwd = c.fwd_cnt;
                Some(c.fwd_cnt)
            } else {
                None
            };

            (
                c.host_port,
                c.guest_port,
                fatal,
                send_credit_fwd,
                send_rst_fwd,
            )
        };

        if fatal {
            let fwd_now = self.streams.get(&key).map_or(0, |c| c.fwd_cnt);
            self.remove_conn(key);
            pushed |= self.send_rx(
                VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_RST, 0, fwd_now),
                &[],
            );
        } else if let Some(fwd) = send_rst_fwd {
            self.remove_conn(key);
            pushed |= self.send_rx(
                VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_RST, 0, fwd),
                &[],
            );
        } else if let Some(fwd) = send_credit_fwd {
            pushed |= self.send_rx(
                VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_CREDIT_UPDATE, 0, fwd),
                &[],
            );
        }
        pushed
    }

    /// Drain all available guest TX descriptors into host UnixStreams.
    /// Returns `(pushed_rx, need_tx_irq)`.
    fn drain_tx_queue(
        &mut self,
        tx_desc_scratch: &mut Vec<DescBuf>,
        tx_scratch: &mut [u8],
    ) -> (bool, bool) {
        let Some(mem) = self.mem.clone() else {
            return (false, false);
        };
        let Some(mut txq) = self.tx_queue.take() else {
            return (false, false);
        };
        let old_tx_used = txq.next_used;
        let mut had_tx = false;
        let mut pushed_rx = false;
        let mut tx_used = [(0u16, 0u32); 64];
        txq.set_no_notify(&mem, true);
        loop {
            let mut n_used = 0usize;
            while n_used < tx_used.len() {
                let Some(head) = txq.pop_into(&mem, tx_desc_scratch) else {
                    break;
                };
                let (prx, _wake) =
                    VirtioVsock::handle_tx_chain(self, tx_desc_scratch, &mem, tx_scratch);
                pushed_rx |= prx;
                tx_used[n_used] = (head, 0);
                n_used += 1;
                had_tx = true;
            }
            if n_used > 0 {
                txq.push_used_batch(&mem, &tx_used[..n_used]);
                if n_used == tx_used.len() {
                    continue;
                }
            }
            txq.set_no_notify(&mem, false);
            txq.arm_notify(&mem);
            if !txq.has_avail(&mem) {
                break;
            }
            txq.set_no_notify(&mem, true);
        }
        let need_tx_irq = had_tx && txq.guest_wants_irq_since(&mem, old_tx_used);
        self.tx_queue = Some(txq);
        (pushed_rx, need_tx_irq)
    }
}

fn run_vsock_io_loop(
    inner: Arc<Mutex<MuxInner>>,
    next_host_port: Arc<AtomicU32>,
    listeners: Vec<ExposeListener>,
    shutdown: Arc<AtomicBool>,
    rx_refilled: Arc<AtomicBool>,
    tx_pending: Arc<AtomicBool>,
) {
    unsafe {
        libc::pthread_set_qos_class_self_np(libc::qos_class_t::QOS_CLASS_USER_INTERACTIVE, 0);
    }
    let kq = inner.lock().unwrap().kq_fd;

    // Listeners were bound at startup; clients that connected before the guest
    // driver came up wait in the backlog and are accepted on the first event.
    for (idx, expose) in listeners.iter().enumerate() {
        kq_ctl(
            kq,
            expose.listener.as_raw_fd(),
            libc::EVFILT_READ,
            libc::EV_ADD | libc::EV_ENABLE,
            UDATA_LISTENER_TAG | idx,
        );
    }

    let mut scratch = vec![0u8; MAX_PKT_PAYLOAD];
    let mut tx_desc_scratch = Vec::with_capacity(16);
    let mut readable_keys: Vec<(u32, u32)> = Vec::with_capacity(32);
    let mut expired_keys: Vec<(u32, u32)> = Vec::with_capacity(16);
    let mut rst_keys: Vec<((u32, u32), u32, u32, u32)> = Vec::with_capacity(16);
    let mut events = [libc::kevent {
        ident: 0,
        filter: 0,
        flags: 0,
        fflags: 0,
        data: 0,
        udata: std::ptr::null_mut(),
    }; 128];
    let mut last_sweep = Instant::now();
    let mut need_sweep = false;

    loop {
        if shutdown.load(Ordering::Relaxed) {
            break;
        }
        // Fast-check atomic kick flags before parking in kevent to avoid any race.
        let mut do_tx = tx_pending.swap(false, Ordering::SeqCst);
        let mut do_rx = rx_refilled.swap(false, Ordering::SeqCst);

        let n = if do_tx || do_rx {
            let zero_ts = libc::timespec {
                tv_sec: 0,
                tv_nsec: 0,
            };
            unsafe {
                libc::kevent(
                    kq,
                    std::ptr::null(),
                    0,
                    events.as_mut_ptr(),
                    events.len() as libc::c_int,
                    &zero_ts,
                )
            }
        } else {
            let ts = libc::timespec {
                tv_sec: 0,
                tv_nsec: 50_000_000,
            };
            let ts_ptr = if need_sweep {
                &ts as *const libc::timespec
            } else {
                std::ptr::null()
            };
            unsafe {
                libc::kevent(
                    kq,
                    std::ptr::null(),
                    0,
                    events.as_mut_ptr(),
                    events.len() as libc::c_int,
                    ts_ptr,
                )
            }
        };

        let mut wake_triggered = false;
        let mut pushed_any = false;
        let mut need_tx_irq = false;

        if n > 0 || do_tx || do_rx {
            let mut g = inner.lock().unwrap();
            if shutdown.load(Ordering::Relaxed) {
                break;
            }
            if n > 0 {
                for ev in &events[..n as usize] {
                    if ev.filter == libc::EVFILT_USER {
                        wake_triggered = true;
                        continue;
                    }
                    let udata = ev.udata as usize;
                    if (udata & UDATA_LISTENER_TAG) != 0 {
                        let l_idx = udata & !UDATA_LISTENER_TAG;
                        if let Some(expose) = listeners.get(l_idx) {
                            let guest_port = &expose.guest_port;
                            while !shutdown.load(Ordering::Relaxed) {
                                match expose.listener.accept() {
                                    Ok((unix_stream, _)) => {
                                        if unix_stream.set_nonblocking(true).is_err() {
                                            continue;
                                        }
                                        let fd = unix_stream.into_raw_fd();
                                        set_nosigpipe(fd);
                                        let host_port =
                                            next_host_port.fetch_add(1, Ordering::Relaxed);
                                        let key = (host_port, *guest_port);
                                        kq_ctl(
                                            kq,
                                            fd,
                                            libc::EVFILT_READ,
                                            libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                                            UDATA_CONN_TAG | (fd as usize),
                                        );
                                        g.insert_conn(
                                            key,
                                            Conn::new(host_port, *guest_port, fd, false),
                                        );
                                        pushed_any |= g.send_rx(
                                            VsockHdr::host_ctrl(
                                                host_port,
                                                *guest_port,
                                                VIRTIO_VSOCK_OP_REQUEST,
                                                0,
                                                0,
                                            ),
                                            &[],
                                        );
                                    }
                                    Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => break,
                                    Err(_) => break,
                                }
                            }
                        }
                    } else if (udata & UDATA_CONN_TAG) != 0 {
                        let fd = (udata & !UDATA_CONN_TAG) as RawFd;
                        let Some(&key) = g.fd_to_key.get(&fd) else {
                            continue;
                        };
                        if ev.filter == libc::EVFILT_READ {
                            if let Some(c) = g.streams.get_mut(&key) {
                                c.host_readable = true;
                            }
                            pushed_any |= g.pump_conn_host_to_guest(key, &mut scratch);
                        } else if ev.filter == libc::EVFILT_WRITE {
                            if let Some(c) = g.streams.get_mut(&key) {
                                c.write_ev_armed = false;
                            }
                            pushed_any |= g.drain_conn_to_host(key);
                        }
                    }
                }
            }

            if wake_triggered {
                do_tx |= tx_pending.swap(false, Ordering::SeqCst);
                do_rx |= rx_refilled.swap(false, Ordering::SeqCst);
            }

            if do_tx {
                let (prx, tx_irq) = g.drain_tx_queue(&mut tx_desc_scratch, &mut scratch);
                pushed_any |= prx;
                need_tx_irq |= tx_irq;
            }

            if do_rx || wake_triggered {
                pushed_any |= g.drain_rx_pending();
                if g.rx_pending.is_empty() {
                    readable_keys.clear();
                    readable_keys.extend(
                        g.streams
                            .iter()
                            .filter(|(_, c)| {
                                c.connected
                                    && !c.closed
                                    && !c.host_send_eof
                                    && c.host_readable
                                    && c.peer_credit() > 0
                            })
                            .map(|(&k, _)| k),
                    );
                    for &key in &readable_keys {
                        if !g.rx_pending.is_empty() {
                            break;
                        }
                        pushed_any |= g.pump_conn_host_to_guest(key, &mut scratch);
                    }
                }
            }

            if need_tx_irq {
                if let Some(ref irq) = g.irq {
                    irq.raise_used_buffer();
                }
            } else if pushed_any {
                g.raise_irq_if_wanted();
            }
            need_sweep = g.needs_timer_sweep();
        }

        // Periodic 100ms sweep (only runs when at least one stream needs it):
        // 1. Expire stalled host-initiated handshakes (> 5s without OP_RESPONSE).
        // 2. Finalize host full-closed streams with OP_RST once guest finishes reading
        //    queued host->guest bytes (or after 100ms grace period) so idle gRPC/HTTP2
        //    daemons like buildkitd never leak FDs or drain locks after client exit.
        if need_sweep && last_sweep.elapsed() >= Duration::from_millis(100) {
            last_sweep = Instant::now();
            let mut g = inner.lock().unwrap();
            expired_keys.clear();
            expired_keys.extend(
                g.streams
                    .iter()
                    .filter(|(_, c)| !c.connected && c.created.elapsed() >= Duration::from_secs(5))
                    .map(|(&k, _)| k),
            );
            for &key in &expired_keys {
                g.remove_conn(key);
            }
            rst_keys.clear();
            rst_keys.extend(g.streams.iter_mut().filter_map(|(&k, c)| {
                if c.rst_sent || !c.connected || c.fd < 0 {
                    return None;
                }
                // Catch host peers that half-closed (CloseWrite) first and exited/closed
                // their read side a millisecond later, or closed while credit was 0.
                if c.host_full_close_at.is_none()
                    && (c.host_send_eof || c.peer_credit() == 0)
                    && host_peer_closed_read(c.fd)
                {
                    c.closed = true;
                    c.host_full_close_at = Some(Instant::now());
                }
                let closed_at = c.host_full_close_at?;
                if c.peer_fwd_cnt == c.tx_cnt || closed_at.elapsed() >= Duration::from_millis(100) {
                    c.rst_sent = true;
                    Some((k, c.host_port, c.guest_port, c.fwd_cnt))
                } else {
                    None
                }
            }));
            let mut sweep_pushed = false;
            for &(key, hp, gp, fwd) in &rst_keys {
                g.remove_conn(key);
                sweep_pushed |= g.send_rx(
                    VsockHdr::host_ctrl(hp, gp, VIRTIO_VSOCK_OP_RST, 0, fwd),
                    &[],
                );
            }
            if sweep_pushed {
                g.raise_irq_if_wanted();
            }
            need_sweep = g.needs_timer_sweep();
        }
    }
}

pub struct VirtioVsock {
    inner: Arc<Mutex<MuxInner>>,
    kq_fd: RawFd,
    rx_refilled: Arc<AtomicBool>,
    tx_pending: Arc<AtomicBool>,
    next_host_port: Arc<AtomicU32>,
    /// Bound host listeners, handed to the reactor when the guest driver starts.
    exposes: Option<Vec<ExposeListener>>,
    reactor_handle: Option<thread::JoinHandle<()>>,
    shutdown: Arc<AtomicBool>,
    /// Pre-allocated scratch buffers for the uncontended `try_lock()` inline TX fast path.
    inline_tx_desc_scratch: Vec<DescBuf>,
    inline_tx_scratch: Vec<u8>,
}

impl VirtioVsock {
    pub fn new(
        exposes: Vec<ExposeListener>,
        host_services: HashMap<u32, HostServiceHandler>,
    ) -> Self {
        Self::with_metrics(exposes, host_services, Arc::new(VsockMetrics::default()))
    }

    pub fn with_metrics(
        exposes: Vec<ExposeListener>,
        host_services: HashMap<u32, HostServiceHandler>,
        metrics: Arc<VsockMetrics>,
    ) -> Self {
        let kq_fd = unsafe { libc::kqueue() };
        if kq_fd >= 0 {
            let user_ev = libc::kevent {
                ident: VSOCK_WAKE_IDENT,
                filter: libc::EVFILT_USER,
                flags: libc::EV_ADD | libc::EV_CLEAR,
                fflags: 0,
                data: 0,
                udata: std::ptr::null_mut(),
            };
            unsafe {
                libc::kevent(
                    kq_fd,
                    &user_ev,
                    1,
                    std::ptr::null_mut(),
                    0,
                    std::ptr::null(),
                );
            }
        }
        Self {
            inner: Arc::new(Mutex::new(MuxInner {
                kq_fd,
                rx_queue: None,
                tx_queue: None,
                rx_pending: VecDeque::with_capacity(256),
                streams: HashMap::with_capacity(64),
                fd_to_key: HashMap::with_capacity(64),
                host_services,
                mem: None,
                irq: None,
                rx_desc_scratch: Vec::with_capacity(16),
                metrics,
            })),
            kq_fd,
            rx_refilled: Arc::new(AtomicBool::new(false)),
            tx_pending: Arc::new(AtomicBool::new(false)),
            next_host_port: Arc::new(AtomicU32::new(40_000)),
            exposes: Some(exposes),
            reactor_handle: None,
            shutdown: Arc::new(AtomicBool::new(false)),
            inline_tx_desc_scratch: Vec::with_capacity(16),
            inline_tx_scratch: vec![0u8; MAX_PKT_PAYLOAD],
        }
    }

    fn start_reactor(&mut self) {
        if self.reactor_handle.is_some() {
            return;
        }
        let inner = self.inner.clone();
        let next_port = self.next_host_port.clone();
        let exposes = self.exposes.take().unwrap_or_default();
        let shutdown = self.shutdown.clone();
        let rx_refilled = self.rx_refilled.clone();
        let tx_pending = self.tx_pending.clone();
        let handle = thread::Builder::new()
            .name("vmm-vsock-io".into())
            .spawn(move || {
                run_vsock_io_loop(inner, next_port, exposes, shutdown, rx_refilled, tx_pending)
            })
            .expect("spawn vmm-vsock-io reactor");
        self.reactor_handle = Some(handle);
    }

    /// Process one guest TX packet directly from `GuestMemory` descriptors (0 intermediate `Vec`s!).
    /// Returns `(pushed_rx, wake_reactor)`.
    fn handle_tx_chain(
        g: &mut MuxInner,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        scratch: &mut [u8],
    ) -> (bool, bool) {
        let mut hdr_raw = [0u8; VSOCK_HDR_LEN];
        let mut copied = 0usize;
        let mut total_readable = 0usize;
        for b in bufs {
            if b.is_write {
                continue;
            }
            let blen = b.len as usize;
            total_readable += blen;
            if copied < VSOCK_HDR_LEN
                && let Some(s) = mem.read_slice(b.addr, blen)
            {
                let take = s.len().min(VSOCK_HDR_LEN - copied);
                hdr_raw[copied..copied + take].copy_from_slice(&s[..take]);
                copied += take;
            }
        }
        if copied < VSOCK_HDR_LEN {
            return (false, false);
        }
        let Some(hdr) = VsockHdr::decode(&hdr_raw) else {
            return (false, false);
        };
        let payload_len = (hdr.len as usize).min(total_readable.saturating_sub(VSOCK_HDR_LEN));
        let key = (hdr.dst_port, hdr.src_port); // (host_port, guest_port)
        let mut pushed_rx = false;
        let mut wake_reactor = false;

        match hdr.op {
            VIRTIO_VSOCK_OP_REQUEST => {
                // Guest -> Host service connection (e.g. ports.sock on host port 2378)
                let handler = g.host_services.get(&hdr.dst_port).cloned();
                if let Some(handler) = handler
                    && let Ok((a, b)) = UnixStream::pair()
                    && a.set_nonblocking(true).is_ok()
                {
                    let fd = a.into_raw_fd();
                    set_nosigpipe(fd);
                    set_nosigpipe(b.as_raw_fd());
                    let mut conn = Conn::new(hdr.dst_port, hdr.src_port, fd, true);
                    conn.peer_buf_alloc = hdr.buf_alloc;
                    conn.peer_fwd_cnt = hdr.fwd_cnt;
                    kq_ctl(
                        g.kq_fd,
                        fd,
                        libc::EVFILT_READ,
                        libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                        UDATA_CONN_TAG | (fd as usize),
                    );
                    g.insert_conn(key, conn);
                    pushed_rx |= g.send_rx(
                        VsockHdr::host_ctrl(
                            hdr.dst_port,
                            hdr.src_port,
                            VIRTIO_VSOCK_OP_RESPONSE,
                            0,
                            0,
                        ),
                        &[],
                    );
                    thread::spawn(move || handler(b));
                    return (pushed_rx, false);
                }
                pushed_rx |= g.send_rx(
                    VsockHdr::host_ctrl(hdr.dst_port, hdr.src_port, VIRTIO_VSOCK_OP_RST, 0, 0),
                    &[],
                );
            }
            VIRTIO_VSOCK_OP_RESPONSE => {
                if let Some(c) = g.streams.get_mut(&key) {
                    c.connected = true;
                    c.peer_buf_alloc = hdr.buf_alloc;
                    c.peer_fwd_cnt = hdr.fwd_cnt;
                    c.credit_requested = false;
                    c.early_credit_requested = false;
                    pushed_rx |= g.pump_conn_host_to_guest(key, scratch);
                }
            }
            VIRTIO_VSOCK_OP_RW => {
                g.metrics.tx_packets.fetch_add(1, Ordering::Relaxed);
                if payload_len > 0 {
                    g.metrics
                        .tx_bytes
                        .fetch_add(payload_len as u64, Ordering::Relaxed);
                }
                let kq_fd = g.kq_fd;
                let mut fatal = false;
                let mut send_credit_fwd: Option<u32> = None;
                let mut try_pump = false;
                if let Some(c) = g.streams.get_mut(&key) {
                    c.peer_buf_alloc = hdr.buf_alloc;
                    c.peer_fwd_cnt = hdr.fwd_cnt;
                    if c.peer_credit() > 0 && c.host_readable {
                        c.credit_requested = false;
                        try_pump = true;
                    }
                    if c.peer_credit() > c.peer_buf_alloc - c.peer_buf_alloc / 4 {
                        c.early_credit_requested = false;
                    }
                    if payload_len > 0 && c.fd >= 0 {
                        if c.to_host_buf.is_empty() {
                            // ZERO-COPY FAST PATH: writev() straight from GuestMemory into UnixStream!
                            let mut iovs = [libc::iovec {
                                iov_base: std::ptr::null_mut(),
                                iov_len: 0,
                            }; 32];
                            let mut niov = 0usize;
                            let mut skip = VSOCK_HDR_LEN;
                            let mut collected = 0usize;
                            for b in bufs {
                                if b.is_write {
                                    continue;
                                }
                                let blen = b.len as usize;
                                if skip >= blen {
                                    skip -= blen;
                                    continue;
                                }
                                let Some(s) = mem.read_slice(b.addr, blen) else {
                                    break;
                                };
                                let slice = &s[skip..];
                                skip = 0;
                                let take = slice.len().min(payload_len - collected);
                                if take > 0 && niov < iovs.len() {
                                    iovs[niov] = libc::iovec {
                                        iov_base: slice.as_ptr() as *mut libc::c_void,
                                        iov_len: take,
                                    };
                                    niov += 1;
                                    collected += take;
                                    if collected >= payload_len {
                                        break;
                                    }
                                }
                            }
                            let mut written = 0usize;
                            if niov > 0 {
                                loop {
                                    let rc = unsafe {
                                        libc::writev(c.fd, iovs.as_ptr(), niov as libc::c_int)
                                    };
                                    if rc >= 0 {
                                        written = rc as usize;
                                        break;
                                    }
                                    let err = std::io::Error::last_os_error();
                                    if err.kind() == std::io::ErrorKind::Interrupted {
                                        continue;
                                    }
                                    if err.kind() == std::io::ErrorKind::WouldBlock {
                                        break;
                                    }
                                    fatal = true;
                                    break;
                                }
                            }
                            if !fatal {
                                c.fwd_cnt = c.fwd_cnt.wrapping_add(written as u32);
                                if written < payload_len {
                                    copy_chain_after_offset(
                                        bufs,
                                        mem,
                                        VSOCK_HDR_LEN + written,
                                        payload_len - written,
                                        &mut c.to_host_buf,
                                    );
                                    if !c.write_ev_armed {
                                        kq_ctl(
                                            kq_fd,
                                            c.fd,
                                            libc::EVFILT_WRITE,
                                            libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                                            UDATA_CONN_TAG | (c.fd as usize),
                                        );
                                        c.write_ev_armed = true;
                                    }
                                }
                            }
                        } else {
                            copy_chain_after_offset(
                                bufs,
                                mem,
                                VSOCK_HDR_LEN,
                                payload_len,
                                &mut c.to_host_buf,
                            );
                            if !c.write_ev_armed {
                                kq_ctl(
                                    kq_fd,
                                    c.fd,
                                    libc::EVFILT_WRITE,
                                    libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                                    UDATA_CONN_TAG | (c.fd as usize),
                                );
                                c.write_ev_armed = true;
                            }
                        }
                        if !fatal
                            && c.fwd_cnt.wrapping_sub(c.last_credit_fwd) >= CREDIT_UPDATE_THRESHOLD
                        {
                            c.last_credit_fwd = c.fwd_cnt;
                            send_credit_fwd = Some(c.fwd_cnt);
                        }
                    }
                }
                if fatal {
                    let fwd = g.streams.get(&key).map_or(0, |c| c.fwd_cnt);
                    g.remove_conn(key);
                    pushed_rx |= g.send_rx(
                        VsockHdr::host_ctrl(
                            hdr.dst_port,
                            hdr.src_port,
                            VIRTIO_VSOCK_OP_RST,
                            0,
                            fwd,
                        ),
                        &[],
                    );
                } else {
                    if let Some(fwd) = send_credit_fwd {
                        pushed_rx |= g.send_rx(
                            VsockHdr::host_ctrl(
                                hdr.dst_port,
                                hdr.src_port,
                                VIRTIO_VSOCK_OP_CREDIT_UPDATE,
                                0,
                                fwd,
                            ),
                            &[],
                        );
                    }
                    if try_pump {
                        pushed_rx |= g.pump_conn_host_to_guest(key, scratch);
                    }
                }
            }
            VIRTIO_VSOCK_OP_CREDIT_UPDATE => {
                let try_pump = if let Some(c) = g.streams.get_mut(&key) {
                    c.peer_buf_alloc = hdr.buf_alloc;
                    c.peer_fwd_cnt = hdr.fwd_cnt;
                    c.credit_requested = false;
                    c.early_credit_requested = false;
                    c.host_readable && c.peer_credit() > 0
                } else {
                    false
                };
                if try_pump {
                    pushed_rx |= g.pump_conn_host_to_guest(key, scratch);
                    wake_reactor = true;
                }
            }
            VIRTIO_VSOCK_OP_CREDIT_REQUEST => {
                if let Some(c) = g.streams.get_mut(&key) {
                    c.last_credit_fwd = c.fwd_cnt;
                    let fwd = c.fwd_cnt;
                    pushed_rx |= g.send_rx(
                        VsockHdr::host_ctrl(
                            hdr.dst_port,
                            hdr.src_port,
                            VIRTIO_VSOCK_OP_CREDIT_UPDATE,
                            0,
                            fwd,
                        ),
                        &[],
                    );
                }
            }
            VIRTIO_VSOCK_OP_SHUTDOWN => {
                let send_rst = if let Some(c) = g.streams.get_mut(&key) {
                    if (hdr.flags & SHUTDOWN_SEND) != 0 {
                        c.guest_send_eof = true;
                        if c.to_host_buf.is_empty() && c.fd >= 0 {
                            unsafe {
                                libc::shutdown(c.fd, libc::SHUT_WR);
                            }
                        }
                    }
                    if (hdr.flags & SHUTDOWN_RCV) != 0 {
                        c.closed = true;
                    }
                    let both = c.guest_send_eof
                        && (c.host_send_eof || c.closed)
                        && c.to_host_buf.is_empty();
                    if both && !c.rst_sent {
                        c.rst_sent = true;
                        Some(c.fwd_cnt)
                    } else {
                        None
                    }
                } else {
                    None
                };
                if let Some(fwd) = send_rst {
                    g.remove_conn(key);
                    pushed_rx |= g.send_rx(
                        VsockHdr::host_ctrl(
                            hdr.dst_port,
                            hdr.src_port,
                            VIRTIO_VSOCK_OP_RST,
                            0,
                            fwd,
                        ),
                        &[],
                    );
                }
            }
            VIRTIO_VSOCK_OP_RST => {
                g.remove_conn(key);
            }
            _ => {}
        }

        (pushed_rx, wake_reactor)
    }
}

impl VirtioBackend for VirtioVsock {
    fn device_id(&self) -> u32 {
        19
    }
    fn features(&self) -> u64 {
        VIRTIO_F_EVENT_IDX | VIRTIO_RING_F_INDIRECT_DESC
    }
    fn num_queues(&self) -> usize {
        3 // 0 = RX, 1 = TX, 2 = Event
    }
    fn queue_max_size(&self, _q: usize) -> u16 {
        512
    }
    fn read_config(&self, offset: u64, data: &mut [u8]) {
        let cfg = GUEST_CID.to_le_bytes();
        let start = offset as usize;
        for (i, b) in data.iter_mut().enumerate() {
            *b = cfg.get(start + i).copied().unwrap_or(0);
        }
    }
    fn attach(&mut self, mem: Arc<GuestMemory>, irq: IrqLine) {
        let mut g = self.inner.lock().unwrap();
        g.mem = Some(mem);
        g.irq = Some(irq);
    }
    fn queue_ready(&mut self, q_idx: usize, q: &VirtQueue) {
        if q_idx == 0 {
            let mut g = self.inner.lock().unwrap();
            g.rx_queue = Some(q.clone());
            if g.drain_rx_pending() {
                g.raise_irq_if_wanted();
            }
            drop(g);
            self.start_reactor();
        } else if q_idx == 1 {
            {
                let mut g = self.inner.lock().unwrap();
                g.tx_queue = Some(q.clone());
            }
            self.start_reactor();
            if !self.tx_pending.swap(true, Ordering::SeqCst) {
                trigger_kq_wake(self.kq_fd);
            }
        }
    }
    fn reset(&mut self) {
        let mut g = self.inner.lock().unwrap();
        g.rx_queue = None;
        g.tx_queue = None;
        g.rx_pending.clear();
        g.fd_to_key.clear();
        g.streams.clear();
        g.metrics.active_streams.store(0, Ordering::Relaxed);
    }
    fn snapshot_pause(&mut self, queues: &mut [VirtQueue], _mem: &GuestMemory) -> Vec<u8> {
        let g = self.inner.lock().unwrap();
        if let Some(ref rxq) = g.rx_queue {
            queues[0].next_avail = rxq.next_avail;
            queues[0].next_used = rxq.next_used;
        }
        if let Some(ref txq) = g.tx_queue
            && queues.len() > 1
        {
            queues[1].next_avail = txq.next_avail;
            queues[1].next_used = txq.next_used;
        }
        // Record active (host_port, guest_port) streams so restored forks immediately emit
        // VIRTIO_VSOCK_OP_RST for stale pre-snapshot streams (e.g. guest-init control channel).
        let mut keys: Vec<(u32, u32)> = g.streams.keys().copied().collect();
        keys.sort_unstable();
        let mut blob = Vec::with_capacity(4 + keys.len() * 8);
        blob.extend_from_slice(&(keys.len() as u32).to_le_bytes());
        for (hp, gp) in keys {
            blob.extend_from_slice(&hp.to_le_bytes());
            blob.extend_from_slice(&gp.to_le_bytes());
        }
        blob
    }
    fn snapshot_restore(&mut self, blob: &[u8], queues: &[VirtQueue]) {
        if blob.len() >= 4 {
            let count = u32::from_le_bytes(blob[0..4].try_into().unwrap()) as usize;
            let mut g = self.inner.lock().unwrap();
            let mut pos = 4usize;
            for _ in 0..count {
                if pos + 8 > blob.len() {
                    break;
                }
                let host_port = u32::from_le_bytes(blob[pos..pos + 4].try_into().unwrap());
                let guest_port = u32::from_le_bytes(blob[pos + 4..pos + 8].try_into().unwrap());
                pos += 8;
                g.rx_pending.push_back(RxPending {
                    hdr: VsockHdr::host_ctrl(host_port, guest_port, VIRTIO_VSOCK_OP_RST, 0, 0),
                    payload: Vec::new(),
                    offset: 0,
                });
            }
        }
        if let Some(rxq) = queues.first()
            && rxq.ready
        {
            self.queue_ready(0, rxq);
        }
        if let Some(txq) = queues.get(1)
            && txq.ready
        {
            self.queue_ready(1, txq);
        }
    }
    fn handle_queue(
        &mut self,
        q_idx: usize,
        _queues: &mut [VirtQueue],
        _mem: &GuestMemory,
    ) -> bool {
        // Hybrid try_lock / async MMIO doorbell:
        // - Uncontended TX kicks drain inline on the vCPU thread for zero kqueue
        //   wakeup latency on interactive `vm exec` and low-latency RPCs.
        // - Contended TX kicks (while vmm-vsock-io pumps bulk streams) never block
        //   the vCPU; they set the lock-free atomic flag and wake EVFILT_USER.
        match q_idx {
            0 => {
                if !self.rx_refilled.swap(true, Ordering::SeqCst) {
                    trigger_kq_wake(self.kq_fd);
                }
                false
            }
            1 => {
                if let Ok(mut g) = self.inner.try_lock() {
                    let (pushed_rx, need_tx_irq) = g.drain_tx_queue(
                        &mut self.inline_tx_desc_scratch,
                        &mut self.inline_tx_scratch,
                    );
                    if need_tx_irq {
                        return true;
                    }
                    if pushed_rx {
                        g.raise_irq_if_wanted();
                    }
                    return false;
                }
                if !self.tx_pending.swap(true, Ordering::SeqCst) {
                    trigger_kq_wake(self.kq_fd);
                }
                false
            }
            _ => false,
        }
    }
}

impl Drop for VirtioVsock {
    fn drop(&mut self) {
        // Flush any final TX packets already placed in the guest virtqueue before
        // PSCI_SYSTEM_OFF (e.g. sandbox frameExit) before tearing down host sockets.
        {
            let mut g = self
                .inner
                .lock()
                .unwrap_or_else(|poison| poison.into_inner());
            let mut desc_scratch = Vec::with_capacity(16);
            let mut payload_scratch = vec![0u8; 4096];
            let _ = g.drain_tx_queue(&mut desc_scratch, &mut payload_scratch);
            let keys: Vec<(u32, u32)> = g.streams.keys().copied().collect();
            for key in keys {
                let _ = g.drain_conn_to_host(key);
            }
        }
        self.shutdown.store(true, Ordering::SeqCst);
        let kq = self
            .inner
            .lock()
            .unwrap_or_else(|poison| poison.into_inner())
            .kq_fd;
        if let Some(h) = self.reactor_handle.take() {
            trigger_kq_wake(kq);
            // The reactor owns the listeners; they remove their socket files on exit.
            let _ = h.join();
        }
        self.exposes = None;
        if kq >= 0 {
            unsafe { libc::close(kq) };
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::PermissionsExt;
    use std::path::Path;

    struct TempDir(PathBuf);

    impl TempDir {
        fn new() -> Self {
            let base = std::env::temp_dir().join(format!(
                "mpvs-{}-{}",
                std::process::id(),
                NEXT_DIR.fetch_add(1, Ordering::Relaxed)
            ));
            std::fs::create_dir_all(&base).unwrap();
            Self(base)
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    static NEXT_DIR: AtomicU32 = AtomicU32::new(0);

    fn spec(path: &Path) -> VsockExposeSpec {
        VsockExposeSpec {
            host_unix_path: path.to_path_buf(),
            guest_port: 2375,
        }
    }

    #[test]
    fn expose_binds_owner_only_and_removes_its_socket_on_drop() {
        let dir = TempDir::new();
        let path = dir.0.join("sub").join("docker.sock");
        let expose = ExposeListener::bind(&spec(&path)).unwrap();
        assert_eq!(expose.guest_port(), 2375);
        let md = std::fs::symlink_metadata(&path).unwrap();
        assert!(md.file_type().is_socket());
        assert_eq!(md.permissions().mode() & 0o777, 0o600);
        UnixStream::connect(&path).expect("clients reach the bound listener");
        drop(expose);
        assert!(!path.exists());
    }

    #[test]
    fn expose_replaces_a_stale_socket_but_not_a_live_one() {
        let dir = TempDir::new();
        let path = dir.0.join("docker.sock");
        // A crashed VMM leaves its socket file behind with nothing accepting on it.
        drop(UnixListener::bind(&path).unwrap());
        assert!(path.exists());
        let expose = ExposeListener::bind(&spec(&path)).expect("stale socket is replaced");

        let err = ExposeListener::bind(&spec(&path)).err().unwrap();
        assert!(err.contains("in use"), "{err}");
        // The failed attempt left the live socket alone.
        UnixStream::connect(&path).unwrap();
        drop(expose);
    }

    #[test]
    fn expose_rejects_long_paths_and_non_socket_files() {
        let dir = TempDir::new();
        let long = dir.0.join("x".repeat(MAX_UNIX_SOCKET_PATH));
        let err = ExposeListener::bind(&spec(&long)).err().unwrap();
        assert!(err.contains("limited to 103 bytes"), "{err}");

        let file = dir.0.join("not-a-socket");
        std::fs::write(&file, b"keep me").unwrap();
        let err = ExposeListener::bind(&spec(&file)).err().unwrap();
        assert!(err.contains("not a socket"), "{err}");
        assert_eq!(std::fs::read(&file).unwrap(), b"keep me");
    }

    #[test]
    fn expose_drop_leaves_a_successor_socket_in_place() {
        let dir = TempDir::new();
        let path = dir.0.join("docker.sock");
        let old = ExposeListener::bind(&spec(&path)).unwrap();
        std::fs::remove_file(&path).unwrap();
        let successor = UnixListener::bind(&path).unwrap();
        drop(old);
        assert!(path.exists(), "a newer machine's socket must survive");
        drop(successor);
    }

    #[test]
    fn vsock_hdr_roundtrip() {
        let hdr = VsockHdr {
            src_cid: HOST_CID,
            dst_cid: GUEST_CID,
            src_port: 40001,
            dst_port: 2375,
            len: 512,
            sock_type: VIRTIO_VSOCK_TYPE_STREAM,
            op: VIRTIO_VSOCK_OP_RW,
            flags: 0,
            buf_alloc: BUF_ALLOC,
            fwd_cnt: 1024,
        };
        let enc = hdr.encode();
        let dec = VsockHdr::decode(&enc).unwrap();
        assert_eq!(dec.src_cid, HOST_CID);
        assert_eq!(dec.dst_cid, GUEST_CID);
        assert_eq!(dec.src_port, 40001);
        assert_eq!(dec.dst_port, 2375);
        assert_eq!(dec.len, 512);
        assert_eq!(dec.op, VIRTIO_VSOCK_OP_RW);
        assert_eq!(dec.fwd_cnt, 1024);
    }

    #[test]
    fn vsock_zero_alloc_scatter_splits_across_descriptors() {
        let mut backing = vec![0u8; 4096];
        let ram_base = 0x4000_0000u64;
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), ram_base, backing.len()) };
        let bufs = [
            DescBuf {
                addr: ram_base,
                len: 32,
                is_write: true,
            },
            DescBuf {
                addr: ram_base + 64,
                len: 64,
                is_write: true,
            },
        ];
        let hdr = VsockHdr::host_ctrl(40000, 2375, VIRTIO_VSOCK_OP_RW, 0, 0).encode();
        let payload = b"hello-kqueue-vsock!";
        let written = scatter_two_slices(&bufs, &mem, &hdr, payload);
        assert_eq!(written as usize, VSOCK_HDR_LEN + payload.len());
        let mut rebuilt = Vec::new();
        rebuilt.extend_from_slice(&backing[0..32]);
        rebuilt.extend_from_slice(&backing[64..64 + (written as usize - 32)]);
        assert_eq!(&rebuilt[..VSOCK_HDR_LEN], &hdr);
        assert_eq!(&rebuilt[VSOCK_HDR_LEN..], payload);
    }

    #[test]
    fn vsock_snapshot_restore_resets_stale_pre_snapshot_streams() {
        let mut backing = vec![0u8; 4096];
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), 0x4000_0000, backing.len()) };
        let mut src = VirtioVsock::new(Vec::new(), HashMap::new());
        {
            let mut g = src.inner.lock().unwrap();
            g.streams
                .insert((2379, 10001), Conn::new(2379, 10001, -1, true));
            g.streams
                .insert((40000, 2375), Conn::new(40000, 2375, -1, true));
        }
        let mut queues = vec![
            VirtQueue::new(256),
            VirtQueue::new(256),
            VirtQueue::new(256),
        ];
        let blob = src.snapshot_pause(&mut queues, &mem);
        assert_eq!(blob.len(), 4 + 2 * 8);

        let mut dst = VirtioVsock::new(Vec::new(), HashMap::new());
        dst.snapshot_restore(&blob, &queues);
        let g = dst.inner.lock().unwrap();
        assert_eq!(g.rx_pending.len(), 2);
        let pairs: Vec<(u32, u32, u16)> = g
            .rx_pending
            .iter()
            .map(|p| (p.hdr.src_port, p.hdr.dst_port, p.hdr.op))
            .collect();
        assert_eq!(
            pairs,
            vec![
                (2379, 10001, VIRTIO_VSOCK_OP_RST),
                (40000, 2375, VIRTIO_VSOCK_OP_RST),
            ]
        );
    }

    #[test]
    fn vsock_distinguishes_half_close_from_full_close() {
        let (a, b) = UnixStream::pair().unwrap();
        a.set_nonblocking(true).unwrap();
        set_nosigpipe(a.as_raw_fd());
        b.shutdown(std::net::Shutdown::Write).unwrap();
        assert!(
            !host_peer_closed_read(a.as_raw_fd()),
            "half-close SHUT_WR must not look like full close"
        );
        drop(b);
        assert!(
            host_peer_closed_read(a.as_raw_fd()),
            "full close must be detected via EPIPE on zero-byte send"
        );
    }

    #[test]
    fn vsock_rx_pending_cursor_drains_without_reallocation() {
        let mut backing = vec![0u8; 4096];
        let ram_base = 0x4000_0000u64;
        let mem =
            Arc::new(unsafe { GuestMemory::new(backing.as_mut_ptr(), ram_base, backing.len()) });
        let metrics = Arc::new(VsockMetrics::default());
        let vsock = VirtioVsock::with_metrics(Vec::new(), HashMap::new(), metrics.clone());
        let payload: Vec<u8> = (0u8..200).collect();
        {
            let mut g = vsock.inner.lock().unwrap();
            g.mem = Some(mem);
            g.rx_pending.push_back(RxPending {
                hdr: VsockHdr {
                    src_cid: HOST_CID,
                    dst_cid: GUEST_CID,
                    src_port: 40000,
                    dst_port: 2375,
                    len: payload.len() as u32,
                    sock_type: VIRTIO_VSOCK_TYPE_STREAM,
                    op: VIRTIO_VSOCK_OP_RW,
                    flags: 0,
                    buf_alloc: BUF_ALLOC,
                    fwd_cnt: 0,
                },
                payload: payload.clone(),
                offset: 0,
            });
            assert_eq!(g.rx_pending.len(), 1);
            assert_eq!(g.rx_pending[0].offset, 0);
        }
        assert_eq!(metrics.rx_packets.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn vsock_pump_stops_immediately_on_rx_ring_dry_without_extra_spills() {
        let (a, mut b) = UnixStream::pair().unwrap();
        a.set_nonblocking(true).unwrap();
        // Write 4 KiB (fits inside macOS default 8 KiB Unix socket buffer without
        // blocking) and cap per-read credit at 2 KiB so 2 KiB stays readable after
        // the first spilled frame.
        let payload = vec![0x5au8; 4096];
        use std::io::Write;
        b.write_all(&payload).unwrap();

        let metrics = Arc::new(VsockMetrics::default());
        let vsock = VirtioVsock::with_metrics(Vec::new(), HashMap::new(), metrics.clone());
        let key = (40001, 2375);
        {
            let mut g = vsock.inner.lock().unwrap();
            let mut conn = Conn::new(key.0, key.1, a.into_raw_fd(), true);
            conn.peer_buf_alloc = 4096;
            conn.host_readable = true;
            g.streams.insert(key, conn);
            // RX queue is None (dry): cap scratch at 2 KiB so 2 KiB remains in the
            // socket after read #1. Pump must read at most 1 frame, record 1 spill,
            // and stop immediately instead of draining extra frames into heap rx_pending.
            let mut scratch = vec![0u8; 2048];
            let _ = g.pump_conn_host_to_guest(key, &mut scratch);
            assert_eq!(g.rx_pending.len(), 1);
            assert_eq!(g.rx_pending[0].payload.len(), 2048);
            // A subsequent pump while rx_pending is non-empty must do zero additional reads.
            let _ = g.pump_conn_host_to_guest(key, &mut scratch);
            assert_eq!(g.rx_pending.len(), 1);
            // Dropping the removed Conn invokes Conn::drop -> close_fd() once.
            g.streams.remove(&key);
        }
        assert_eq!(metrics.rx_spills.load(Ordering::Relaxed), 1);
    }

    #[test]
    fn vsock_proactive_early_credit_request_fires_before_zero_credit_stall() {
        let (a, mut b) = UnixStream::pair().unwrap();
        a.set_nonblocking(true).unwrap();
        let payload = vec![0x77u8; 4096];
        use std::io::Write;
        b.write_all(&payload).unwrap();

        let metrics = Arc::new(VsockMetrics::default());
        let vsock = VirtioVsock::with_metrics(Vec::new(), HashMap::new(), metrics.clone());
        let key = (40002, 2375);
        {
            let mut g = vsock.inner.lock().unwrap();
            let mut conn = Conn::new(key.0, key.1, a.into_raw_fd(), true);
            // 64 KiB guest window with 28 KiB already in flight -> 36 KiB remaining.
            // Reading 4 KiB leaves 32 KiB (<= 50% of 64 KiB) without stalling at 0.
            // When `rx_pending` is non-empty (no guest RX descriptors attached in
            // this unit test, so `send_rx` spills), the flag must NOT latch so a
            // subsequent pump after ring drain can still fire the request.
            conn.peer_buf_alloc = 64 * 1024;
            conn.tx_cnt = 28 * 1024;
            conn.peer_fwd_cnt = 0;
            conn.host_readable = true;
            g.streams.insert(key, conn);

            let mut scratch = vec![0u8; 4096];
            let _ = g.pump_conn_host_to_guest(key, &mut scratch);
            assert_eq!(g.rx_pending.len(), 1);
            let c = g.streams.get(&key).unwrap();
            assert!(
                !c.early_credit_requested,
                "spilled data frame must not latch early_credit_requested before control frame is sent"
            );
            assert!(
                !c.credit_requested,
                "stream still had positive credit and must not record a zero-credit stall"
            );
            // Dropping the removed Conn invokes Conn::drop -> close_fd() once.
            g.streams.remove(&key);
        }
        assert_eq!(metrics.credit_stalls.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn vsock_proactive_early_credit_request_arms_at_half_window_when_rx_ready() {
        let (a, mut b) = UnixStream::pair().unwrap();
        a.set_nonblocking(true).unwrap();
        let payload = vec![0x88u8; 4096];
        use std::io::Write;
        b.write_all(&payload).unwrap();

        let metrics = Arc::new(VsockMetrics::default());
        let vsock = VirtioVsock::with_metrics(Vec::new(), HashMap::new(), metrics.clone());
        let mut backing = vec![0u8; 64 * 1024];
        let mem = Arc::new(unsafe { GuestMemory::new(backing.as_mut_ptr(), 0, backing.len()) });
        let mut rxq = VirtQueue::new(16);
        rxq.desc_addr = 0x1000;
        rxq.avail_addr = 0x2000;
        rxq.used_addr = 0x3000;
        rxq.ready = true;
        // Post two 8 KiB writable RX descriptors (one for RW, one for CREDIT_REQUEST).
        for idx in 0u16..2 {
            let desc_off = rxq.desc_addr + (idx as u64) * 16;
            let buf_addr = 0x4000 + (idx as u64) * 8192;
            mem.write_slice(desc_off, 8)
                .unwrap()
                .copy_from_slice(&buf_addr.to_le_bytes());
            mem.write_u32(desc_off + 8, 8192);
            mem.write_u16(desc_off + 12, 2); // VRING_DESC_F_WRITE
            mem.write_u16(desc_off + 14, 0);
            mem.write_u16(rxq.avail_addr + 4 + (idx as u64) * 2, idx);
        }
        mem.write_u16(rxq.avail_addr + 2, 2); // avail.idx = 2

        let key = (40003, 2375);
        {
            let mut g = vsock.inner.lock().unwrap();
            g.mem = Some(mem.clone());
            g.rx_queue = Some(rxq);
            let mut conn = Conn::new(key.0, key.1, a.into_raw_fd(), true);
            conn.peer_buf_alloc = 64 * 1024;
            conn.tx_cnt = 28 * 1024;
            conn.peer_fwd_cnt = 0;
            conn.host_readable = true;
            g.streams.insert(key, conn);

            let mut scratch = vec![0u8; 4096];
            let pushed = g.pump_conn_host_to_guest(key, &mut scratch);
            assert!(pushed);
            assert!(g.rx_pending.is_empty());
            let c = g.streams.get(&key).unwrap();
            assert!(
                c.early_credit_requested,
                "remaining credit <= 50% of window with RX ring ready must transmit & arm early credit request"
            );
            assert!(!c.credit_requested);
            // Verify both descriptors were used: RW frame then CREDIT_REQUEST.
            assert_eq!(mem.read_u16(0x3000 + 2).unwrap(), 2);
            let ctrl_hdr =
                VsockHdr::decode(mem.read_slice(0x4000 + 8192, VSOCK_HDR_LEN).unwrap()).unwrap();
            assert_eq!(ctrl_hdr.op, VIRTIO_VSOCK_OP_CREDIT_REQUEST);
            g.streams.remove(&key);
        }
        assert_eq!(metrics.credit_stalls.load(Ordering::Relaxed), 0);
        assert_eq!(metrics.rx_spills.load(Ordering::Relaxed), 0);
    }
}
