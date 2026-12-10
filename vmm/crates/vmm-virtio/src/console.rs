//! Zero-alloc Virtio-Console (Device ID 3, `hvc0`) with interactive PTY/stdin
//! input, dynamic terminal resize (`VIRTIO_CONSOLE_F_SIZE`), and batched TX.
//!
//! Eliminates PL011 byte-by-byte MMIO traps during Linux boot and provides a
//! high-throughput, resize-capable interactive console for Linux VMs.

use std::collections::VecDeque;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};

use crate::{
    DescBuf, GuestMemory, IrqLine, VIRTIO_F_EVENT_IDX, VIRTIO_RING_F_INDIRECT_DESC, VirtQueue,
    VirtioBackend, scatter_writable,
};

const VIRTIO_CONSOLE_F_SIZE: u64 = 1 << 0;
const VIRTIO_CONSOLE_F_EMERG_WRITE: u64 = 1 << 2;

/// Maximum queued host-to-guest input bytes before dropping oldest input.
const MAX_RX_PENDING: usize = 64 * 1024;

pub type ConsoleOutputFn = Arc<dyn Fn(&[u8]) + Send + Sync>;

struct ConsoleRxState {
    rx_queue: Option<VirtQueue>,
    mem: Option<Arc<GuestMemory>>,
    irq: Option<IrqLine>,
    pending: VecDeque<u8>,
    desc_scratch: Vec<DescBuf>,
    cols: u16,
    rows: u16,
}

impl ConsoleRxState {
    fn drain_rx(&mut self) -> bool {
        if self.pending.is_empty() {
            return false;
        }
        let (Some(mem), Some(rxq)) = (self.mem.as_ref(), self.rx_queue.as_mut()) else {
            return false;
        };
        let mut pushed = false;
        while !self.pending.is_empty() {
            let Some(head) = rxq.pop_into(mem, &mut self.desc_scratch) else {
                rxq.arm_notify(mem);
                break;
            };
            let cap: usize = self
                .desc_scratch
                .iter()
                .filter(|b| b.is_write)
                .map(|b| b.len as usize)
                .sum();
            if cap == 0 {
                rxq.push_used(mem, head, 0);
                pushed = true;
                continue;
            }
            let take = cap.min(self.pending.len());
            let mut chunk = Vec::with_capacity(take);
            for _ in 0..take {
                if let Some(b) = self.pending.pop_front() {
                    chunk.push(b);
                }
            }
            let written = scatter_writable(&self.desc_scratch, mem, &chunk);
            rxq.push_used(mem, head, written);
            pushed = true;
        }
        pushed
    }

    fn raise_irq_if_wanted(&mut self) {
        if let (Some(mem), Some(rxq), Some(irq)) = (
            self.mem.as_ref(),
            self.rx_queue.as_mut(),
            self.irq.as_ref(),
        ) && rxq.guest_wants_irq_mut(mem)
        {
            irq.raise_used_buffer();
        }
    }
}

/// Cloneable host-side handle for injecting interactive stdin/PTY bytes and
/// forwarding terminal resize events (`SIGWINCH`) into the running guest.
#[derive(Clone)]
pub struct ConsoleHandle {
    state: Arc<Mutex<ConsoleRxState>>,
    config_gen: Arc<AtomicU32>,
}

impl ConsoleHandle {
    /// Push host input bytes into the guest's `hvc0` RX ring immediately.
    pub fn inject_input(&self, data: &[u8]) {
        if data.is_empty() {
            return;
        }
        let mut st = self.state.lock().unwrap();
        let avail = MAX_RX_PENDING.saturating_sub(st.pending.len());
        if data.len() > avail {
            let drop_n = data.len() - avail;
            for _ in 0..drop_n {
                st.pending.pop_front();
            }
        }
        st.pending.extend(data.iter().copied());
        if st.drain_rx() {
            st.raise_irq_if_wanted();
        }
    }

    /// Update terminal dimensions (`cols`, `rows`) and notify the guest driver
    /// via a Virtio-MMIO configuration-change interrupt (`SIGWINCH`).
    pub fn resize(&self, cols: u16, rows: u16) {
        let cols = cols.max(1);
        let rows = rows.max(1);
        let mut st = self.state.lock().unwrap();
        if st.cols == cols && st.rows == rows {
            return;
        }
        st.cols = cols;
        st.rows = rows;
        self.config_gen.fetch_add(1, Ordering::Release);
        if let Some(ref irq) = st.irq {
            irq.raise_config_change();
        }
    }
}

pub struct VirtioConsole {
    state: Arc<Mutex<ConsoleRxState>>,
    config_gen: Arc<AtomicU32>,
    on_output: ConsoleOutputFn,
    tx_desc_scratch: Vec<DescBuf>,
}

impl VirtioConsole {
    pub fn new(cols: u16, rows: u16, on_output: ConsoleOutputFn) -> (Self, ConsoleHandle) {
        let state = Arc::new(Mutex::new(ConsoleRxState {
            rx_queue: None,
            mem: None,
            irq: None,
            pending: VecDeque::with_capacity(256),
            desc_scratch: Vec::with_capacity(8),
            cols: cols.max(1),
            rows: rows.max(1),
        }));
        let config_gen = Arc::new(AtomicU32::new(0));
        let handle = ConsoleHandle {
            state: state.clone(),
            config_gen: config_gen.clone(),
        };
        let dev = Self {
            state,
            config_gen,
            on_output,
            tx_desc_scratch: Vec::with_capacity(8),
        };
        (dev, handle)
    }
}

impl VirtioBackend for VirtioConsole {
    fn device_id(&self) -> u32 {
        3
    }

    fn features(&self) -> u64 {
        VIRTIO_CONSOLE_F_SIZE
            | VIRTIO_CONSOLE_F_EMERG_WRITE
            | VIRTIO_F_EVENT_IDX
            | VIRTIO_RING_F_INDIRECT_DESC
    }

    fn num_queues(&self) -> usize {
        2 // 0 = receiveq (host->guest), 1 = transmitq (guest->host)
    }

    fn queue_max_size(&self, _q: usize) -> u16 {
        128
    }

    fn config_generation(&self) -> u32 {
        self.config_gen.load(Ordering::Acquire)
    }

    fn read_config(&self, offset: u64, data: &mut [u8]) {
        let (cols, rows) = {
            let st = self.state.lock().unwrap();
            (st.cols, st.rows)
        };
        let mut cfg = [0u8; 12];
        cfg[0..2].copy_from_slice(&cols.to_le_bytes());
        cfg[2..4].copy_from_slice(&rows.to_le_bytes());
        cfg[4..8].copy_from_slice(&1u32.to_le_bytes()); // max_nr_ports = 1
        let start = offset as usize;
        for (i, b) in data.iter_mut().enumerate() {
            *b = cfg.get(start + i).copied().unwrap_or(0);
        }
    }

    fn write_config(&mut self, offset: u64, data: &[u8]) {
        // emerg_wr sits at config offset 8 (write low byte directly to host output).
        if offset == 8 && !data.is_empty() {
            (self.on_output)(&data[..1]);
        }
    }

    fn attach(&mut self, mem: Arc<GuestMemory>, irq: IrqLine) {
        let mut st = self.state.lock().unwrap();
        st.mem = Some(mem);
        st.irq = Some(irq);
    }

    fn queue_ready(&mut self, q_idx: usize, q: &VirtQueue) {
        if q_idx == 0 {
            let mut st = self.state.lock().unwrap();
            st.rx_queue = Some(q.clone());
            if st.drain_rx() {
                st.raise_irq_if_wanted();
            }
        }
    }

    fn reset(&mut self) {
        let mut st = self.state.lock().unwrap();
        st.rx_queue = None;
        st.pending.clear();
    }

    fn snapshot_pause(&mut self, queues: &mut [VirtQueue], _mem: &GuestMemory) -> Vec<u8> {
        let st = self.state.lock().unwrap();
        if let Some(ref rxq) = st.rx_queue {
            queues[0].next_avail = rxq.next_avail;
            queues[0].next_used = rxq.next_used;
        }
        let mut blob = Vec::with_capacity(4);
        blob.extend_from_slice(&st.cols.to_le_bytes());
        blob.extend_from_slice(&st.rows.to_le_bytes());
        blob
    }

    fn snapshot_restore(&mut self, blob: &[u8], queues: &[VirtQueue]) {
        let mut st = self.state.lock().unwrap();
        if blob.len() >= 4 {
            st.cols = u16::from_le_bytes([blob[0], blob[1]]).max(1);
            st.rows = u16::from_le_bytes([blob[2], blob[3]]).max(1);
        }
        if let Some(rxq) = queues.first()
            && rxq.ready
        {
            st.rx_queue = Some(rxq.clone());
            if st.drain_rx() {
                st.raise_irq_if_wanted();
            }
        }
    }

    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], mem: &GuestMemory) -> bool {
        if q_idx == 0 {
            let mut st = self.state.lock().unwrap();
            if let Some(ref mut rxq) = st.rx_queue {
                rxq.ready = queues[0].ready;
                rxq.size = queues[0].size;
                rxq.desc_addr = queues[0].desc_addr;
                rxq.avail_addr = queues[0].avail_addr;
                rxq.used_addr = queues[0].used_addr;
            } else {
                st.rx_queue = Some(queues[0].clone());
            }
            if st.drain_rx() {
                st.raise_irq_if_wanted();
            }
            return false;
        }
        if q_idx == 1 {
            let q = &mut queues[1];
            let old_used = q.next_used;
            let mut used_any = false;
            loop {
                while let Some(head) = q.pop_into(mem, &mut self.tx_desc_scratch) {
                    for b in &self.tx_desc_scratch {
                        if !b.is_write
                            && b.len > 0
                            && let Some(slice) = mem.read_slice(b.addr, b.len as usize)
                        {
                            (self.on_output)(slice);
                        }
                    }
                    q.push_used(mem, head, 0);
                    used_any = true;
                }
                q.arm_notify(mem);
                if !q.has_avail(mem) {
                    break;
                }
            }
            return used_any && q.guest_wants_irq_since(mem, old_used);
        }
        false
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn virtio_console_config_size_and_emerg_write() {
        let captured = Arc::new(Mutex::new(Vec::<u8>::new()));
        let cap_c = captured.clone();
        let (mut dev, handle) = VirtioConsole::new(
            120,
            40,
            Arc::new(move |bytes| {
                cap_c.lock().unwrap().extend_from_slice(bytes);
            }),
        );
        let mut cfg = [0u8; 8];
        dev.read_config(0, &mut cfg);
        assert_eq!(u16::from_le_bytes([cfg[0], cfg[1]]), 120);
        assert_eq!(u16::from_le_bytes([cfg[2], cfg[3]]), 40);
        assert_eq!(u32::from_le_bytes([cfg[4], cfg[5], cfg[6], cfg[7]]), 1);

        dev.write_config(8, b"X");
        assert_eq!(&*captured.lock().unwrap(), b"X");

        let gen0 = dev.config_generation();
        handle.resize(132, 50);
        assert_eq!(dev.config_generation(), gen0.wrapping_add(1));
        dev.read_config(0, &mut cfg);
        assert_eq!(u16::from_le_bytes([cfg[0], cfg[1]]), 132);
        assert_eq!(u16::from_le_bytes([cfg[2], cfg[3]]), 50);
    }
}
