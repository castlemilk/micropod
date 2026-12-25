//! Zero-`vmnet`, zero-TCC outbound egress gateway for `eth0` (`10.42.0.2/24 -> 10.42.0.1`).
//!
//! Translates guest IPv4 packets directly into host Darwin sockets over `kqueue`:
//! - ARP (`10.42.0.1`): immediate reply with host gateway MAC.
//! - ICMP Echo (`10.42.0.1` + external unprivileged `SOCK_DGRAM / IPPROTO_ICMP`).
//! - UDP + DNS proxy (`10.42.0.1:53` -> host `/etc/resolv.conf` resolver, fallback `1.1.1.1`).
//! - Outbound TCP: non-blocking `connect()` + zero-copy `GuestMemory -> libc::writev()`
//!   + `VIRTIO_NET_F_HOST_TSO4` + strict host-loopback/link-local isolation.
//! - Host isolation: no TCP, UDP or ICMP to this Mac's own addresses, or to a
//!   network only it reaches (a route out of an interface other than the default
//!   route's: a vmnet bridge, a VPN tunnel) (`host_addrs.rs`); the gateway
//!   forwards only DNS and the `--allow-host-port` list. IPv6 frames are not
//!   forwarded.

use std::collections::{HashMap, VecDeque};
use std::net::Ipv4Addr;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use vmm_virtio::{
    DescBuf, FastQueueKick, GuestMemory, IrqLine, VIRTIO_F_EVENT_IDX, VIRTIO_RING_F_INDIRECT_DESC,
    VirtQueue, VirtioBackend,
};

use crate::host_addrs::{HostAddrs, HostRefusal};
use crate::{
    HOST_WS_SHIFT, MAX_GUEST_TSO4_PAYLOAD, NetConfig, NetMetrics, RxRingState, TCP_ACK, TCP_FIN,
    TCP_PSH, TCP_RST, TCP_SYN, VIRTIO_NET_F_CSUM, VIRTIO_NET_F_GUEST_CSUM, VIRTIO_NET_F_GUEST_TSO4,
    VIRTIO_NET_F_HOST_TSO4, VIRTIO_NET_F_MAC, VIRTIO_NET_F_MRG_RXBUF, VIRTIO_NET_F_MTU,
    VIRTIO_NET_F_STATUS, VIRTIO_NET_HDR_F_DATA_VALID, VIRTIO_NET_HDR_F_NEEDS_CSUM,
    VIRTIO_NET_HDR_GSO_TCPV4, VIRTIO_NET_HDR_LEN, build_arp_reply_for_request,
    copy_chain_slice_into, create_wake_queue, ipv4_checksum, kq_ctl, parse_tcp_syn_options,
    tcp_ipv4_pseudo_csum, trigger_kq_event,
};

const EGRESS_WAKE_IDENT: usize = 0x4d50_4547; // "MPEG"
const UDATA_TCP_TAG: usize = 0x1000_0000;
const UDATA_UDP_TAG: usize = 0x2000_0000;
const UDATA_ICMP_TAG: usize = 0x3000_0000;
const UDATA_ROUTE_TAG: usize = 0x4000_0000;

const EGRESS_MAX_TCP_FLOWS: usize = 2048;
const EGRESS_MAX_UDP_FLOWS: usize = 512;
const EGRESS_MAX_ICMP_FLOWS: usize = 64;
const EGRESS_RCV_WND: usize = 2 * 1024 * 1024;
const EGRESS_TX_INFLIGHT: usize = 2 * 1024 * 1024;
const EGRESS_ACK_COALESCE: usize = 256 * 1024;
const EGRESS_SOCK_BUF: libc::c_int = 2 * 1024 * 1024;
const EGRESS_SHRINK_THRESHOLD: usize = 64 * 1024;
const EGRESS_MAX_COALESCE_IOVS: usize = 64;
const EGRESS_MAX_COALESCE_BYTES: usize = 512 * 1024;

/// Where egress connects a guest connection.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EgressTarget {
    /// The gateway's DNS port: the host's upstream resolver.
    Dns(Ipv4Addr),
    /// An `--allow-host-port` port at the gateway: host loopback, the one
    /// way the guest reaches a service of this Mac.
    HostPort,
    /// Any other destination, as the guest named it.
    Remote(Ipv4Addr),
}

impl EgressTarget {
    /// The address the host socket connects to.
    #[inline]
    pub fn ip(self) -> Ipv4Addr {
        match self {
            Self::Dns(ip) | Self::Remote(ip) => ip,
            Self::HostPort => Ipv4Addr::LOCALHOST,
        }
    }
}

/// Why egress refused a guest connection.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EgressRefusal {
    /// Loopback, unspecified, link-local, broadcast or multicast.
    Blocked,
    /// This Mac: one of its own addresses, the gateway on a port it does
    /// not forward, or a network only it reaches. Counted and logged
    /// (`HostAddrs::note_refused`).
    Host(HostRefusal),
}

/// Resolve the host IPv4 connect target for a guest outbound TCP SYN.
#[inline]
pub fn resolve_egress_tcp_target(
    cfg: &NetConfig,
    dst_ip: Ipv4Addr,
    remote_port: u16,
    upstream_dns: Ipv4Addr,
    host: &HostAddrs,
) -> Result<EgressTarget, EgressRefusal> {
    if dst_ip == cfg.host_ip && cfg.host_loopback_ports.contains(&remote_port) && remote_port != 53
    {
        return Ok(EgressTarget::HostPort);
    }
    resolve_egress_udp_target(cfg, dst_ip, remote_port, upstream_dns, host)
}

const HOST_QNAME: &[u8] = b"\x04host\x08micropod\x08internal\x00";
// Header + wire name + type/class + one compressed IPv4 answer.
const HOST_DNS_REPLY_LEN: usize = 12 + HOST_QNAME.len() + 4 + 16;

/// Authoritative local DNS answer for `host.micropod.internal` on the egress
/// gateway (`10.42.0.1:53`). Ensures HVF containers on both the default bridge
/// and user-defined bridges resolve the host gateway consistently without
/// leaking `.internal` queries upstream, while actual port reachability remains
/// gated by `allowHostPorts` and `hostReach` (#175).
fn try_local_host_dns_reply<'a>(
    query: &[u8],
    host_ip: Ipv4Addr,
    out: &'a mut [u8; HOST_DNS_REPLY_LEN],
) -> Option<&'a [u8]> {
    if query.len() < 12 {
        return None;
    }
    let flags = u16::from_be_bytes([query[2], query[3]]);
    // Must be a standard query (QR=0, OPCODE=0) with exactly 1 question.
    if (flags & 0xF800) != 0 {
        return None;
    }
    let qdcount = u16::from_be_bytes([query[4], query[5]]);
    if qdcount != 1 {
        return None;
    }
    // Match the uncompressed wire name directly. Its length bytes and root
    // terminator distinguish label boundaries without allocating on misses.
    let off = 12 + HOST_QNAME.len();
    if query.len() < off + 4 || !query[12..off].eq_ignore_ascii_case(HOST_QNAME) {
        return None;
    }
    let qtype = u16::from_be_bytes([query[off], query[off + 1]]);
    let qclass = u16::from_be_bytes([query[off + 2], query[off + 3]]);
    let qend = off + 4;
    if qclass != 1 && qclass != 255 {
        return None;
    }

    let answer_a = qtype == 1 || qtype == 255;
    let rd = flags & 0x0100;
    // QR=1 (0x8000) | AA=1 (0x0400) | RD (copied) | RA=1 (0x0080) | RCODE=0
    let resp_flags = 0x8480 | rd;
    // Echo the transaction ID and original question (including case).
    // Additional records such as EDNS options are not part of this reply.
    out[..qend].copy_from_slice(&query[..qend]);
    out[2..4].copy_from_slice(&resp_flags.to_be_bytes());
    out[6..12].fill(0);
    if !answer_a {
        return Some(&out[..qend]);
    }
    out[7] = 1; // ANCOUNT
    // Pointer to QNAME, type A, class IN, TTL 60s, RDLENGTH 4.
    out[qend..qend + 12].copy_from_slice(&[0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4]);
    out[qend + 12..].copy_from_slice(&host_ip.octets());
    Some(out)
}

/// Resolve the host IPv4 target for a guest UDP datagram (TCP adds the
/// allowlisted host ports, which are TCP only).
#[inline]
pub fn resolve_egress_udp_target(
    cfg: &NetConfig,
    dst_ip: Ipv4Addr,
    remote_port: u16,
    upstream_dns: Ipv4Addr,
    host: &HostAddrs,
) -> Result<EgressTarget, EgressRefusal> {
    if dst_ip == cfg.host_ip {
        if remote_port == 53 {
            return Ok(EgressTarget::Dns(upstream_dns));
        }
        return Err(EgressRefusal::Host(HostRefusal::GatewayPort));
    }
    if is_blocked_egress_ip(dst_ip) {
        return Err(EgressRefusal::Blocked);
    }
    if host.is_host(dst_ip) {
        return Err(EgressRefusal::Host(HostRefusal::HostAddress));
    }
    Ok(EgressTarget::Remote(dst_ip))
}

/// Security guard: reject outbound guest connections targeting host loopback,
/// link-local, unspecified, broadcast, or multicast IPv4 addresses.
#[inline]
pub fn is_blocked_egress_ip(ip: Ipv4Addr) -> bool {
    ip.is_loopback()
        || ip.is_unspecified()
        || ip.is_link_local()
        || ip.is_broadcast()
        || ip.is_multicast()
}

/// Close `fd` with a reset (`SO_LINGER` 0) rather than an orderly FIN.
fn abort_close(fd: RawFd) {
    let linger = libc::linger {
        l_onoff: 1,
        l_linger: 0,
    };
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_LINGER,
            (&linger as *const libc::linger).cast(),
            std::mem::size_of::<libc::linger>() as libc::socklen_t,
        );
        libc::close(fd);
    }
}

/// Parse valid upstream IPv4 DNS servers from `/etc/resolv.conf` contents, deduplicating
/// while preserving order and excluding host-loopback, unspecified, link-local, broadcast,
/// and multicast addresses.
pub fn parse_resolv_conf_dns(contents: &str) -> Vec<Ipv4Addr> {
    let mut servers = Vec::new();
    for line in contents.lines() {
        let trimmed = line.trim();
        if let Some(rest) = trimmed.strip_prefix("nameserver")
            && let Some(tok) = rest.split_whitespace().next()
            && let Ok(ip) = tok.parse::<Ipv4Addr>()
            && !is_blocked_egress_ip(ip)
            && !servers.contains(&ip)
        {
            servers.push(ip);
        }
    }
    servers
}

fn read_env_dns_override() -> Option<Vec<Ipv4Addr>> {
    let val = std::env::var("MICROPOD_VMM_DNS_IPV4").ok()?;
    let mut out = Vec::new();
    for part in val.split(',') {
        if let Ok(ip) = part.trim().parse::<Ipv4Addr>()
            && !ip.is_unspecified()
            && !out.contains(&ip)
        {
            out.push(ip);
        }
    }
    if out.is_empty() { None } else { Some(out) }
}

/// Discover usable host upstream IPv4 DNS servers (from `MICROPOD_VMM_DNS_IPV4` or `/etc/resolv.conf`).
pub fn discover_upstream_dns_list() -> Vec<Ipv4Addr> {
    if let Some(list) = read_env_dns_override() {
        return list;
    }
    if let Ok(contents) = std::fs::read_to_string("/etc/resolv.conf") {
        let mut servers = parse_resolv_conf_dns(&contents);
        if !servers.is_empty() {
            if servers.len() == 1 && servers[0] != Ipv4Addr::new(1, 1, 1, 1) {
                servers.push(Ipv4Addr::new(1, 1, 1, 1));
            }
            return servers;
        }
    }
    vec![Ipv4Addr::new(1, 1, 1, 1), Ipv4Addr::new(8, 8, 8, 8)]
}

/// Discover a usable host upstream IPv4 DNS server (from `MICROPOD_VMM_DNS_IPV4` or `/etc/resolv.conf`).
pub fn discover_upstream_dns() -> Ipv4Addr {
    discover_upstream_dns_list()[0]
}

struct DnsResolverState {
    servers: Vec<Ipv4Addr>,
    active_idx: usize,
    last_check: Instant,
    last_mtime: Option<SystemTime>,
    env_override: bool,
}

impl DnsResolverState {
    fn new() -> Self {
        let env_list = read_env_dns_override();
        let env_override = env_list.is_some();
        let last_mtime = if env_override {
            None
        } else {
            std::fs::metadata("/etc/resolv.conf")
                .ok()
                .and_then(|m| m.modified().ok())
        };
        let servers = env_list.unwrap_or_else(discover_upstream_dns_list);
        Self {
            servers,
            active_idx: 0,
            last_check: Instant::now(),
            last_mtime,
            env_override,
        }
    }

    fn current(&mut self) -> Ipv4Addr {
        if !self.env_override && self.last_check.elapsed() >= Duration::from_secs(2) {
            self.refresh_if_changed();
        }
        self.servers[self.active_idx % self.servers.len()]
    }

    fn refresh_if_changed(&mut self) {
        self.last_check = Instant::now();
        if self.env_override {
            return;
        }
        let mtime = std::fs::metadata("/etc/resolv.conf")
            .ok()
            .and_then(|m| m.modified().ok());
        if mtime.is_some() && mtime == self.last_mtime {
            return;
        }
        self.last_mtime = mtime;
        let fresh = discover_upstream_dns_list();
        if fresh != self.servers {
            self.servers = fresh;
            self.active_idx = 0;
        }
    }

    fn force_refresh(&mut self) {
        self.last_mtime = None;
        self.refresh_if_changed();
        self.active_idx = 0;
    }

    fn rotate_failover(&mut self) {
        if self.servers.len() > 1 {
            self.active_idx = (self.active_idx + 1) % self.servers.len();
        }
    }
}

#[inline]
fn internet_checksum(mut sum: u32, data: &[u8]) -> u16 {
    let mut i = 0;
    while i + 1 < data.len() {
        sum += u16::from_be_bytes([data[i], data[i + 1]]) as u32;
        i += 2;
    }
    if i < data.len() {
        sum += (data[i] as u32) << 8;
    }
    while (sum >> 16) != 0 {
        sum = (sum & 0xffff) + (sum >> 16);
    }
    !(sum as u16)
}

#[inline]
fn udp_checksum(src: Ipv4Addr, dst: Ipv4Addr, udp_hdr: &[u8; 8], payload: &[u8]) -> u16 {
    let s = src.octets();
    let d = dst.octets();
    let udp_len = (8 + payload.len()) as u32;
    let mut sum: u32 = 0;
    sum += u16::from_be_bytes([s[0], s[1]]) as u32;
    sum += u16::from_be_bytes([s[2], s[3]]) as u32;
    sum += u16::from_be_bytes([d[0], d[1]]) as u32;
    sum += u16::from_be_bytes([d[2], d[3]]) as u32;
    sum += 17u32; // IPPROTO_UDP
    sum += udp_len;
    for chunk in udp_hdr.as_chunks::<2>().0 {
        sum += u16::from_be_bytes([chunk[0], chunk[1]]) as u32;
    }
    let c = internet_checksum(sum, payload);
    if c == 0 { 0xffff } else { c }
}

#[inline]
#[allow(clippy::too_many_arguments)]
fn encode_egress_tcp_headers(
    cfg: &NetConfig,
    ip_id: u16,
    src_ip: Ipv4Addr,
    src_port: u16,
    dst_ip: Ipv4Addr,
    dst_port: u16,
    seq: u32,
    ack: u32,
    flags: u8,
    window: u16,
    payload_len: usize,
    syn_mss: Option<u16>,
    needs_pseudo_csum: bool,
    hdr_buf: &mut [u8; 64],
) -> usize {
    let tcp_len = if syn_mss.is_some() { 28 } else { 20 };
    let ip_tot_len = (20 + tcp_len + payload_len) as u16;

    hdr_buf[0..6].copy_from_slice(&cfg.guest_mac);
    hdr_buf[6..12].copy_from_slice(&cfg.host_mac);
    hdr_buf[12..14].copy_from_slice(&0x0800u16.to_be_bytes());

    hdr_buf[14] = 0x45;
    hdr_buf[15] = 0x00;
    hdr_buf[16..18].copy_from_slice(&ip_tot_len.to_be_bytes());
    hdr_buf[18..20].copy_from_slice(&ip_id.to_be_bytes());
    hdr_buf[20..22].copy_from_slice(&0x4000u16.to_be_bytes());
    hdr_buf[22] = 64;
    hdr_buf[23] = 6;
    hdr_buf[24..26].copy_from_slice(&0u16.to_be_bytes());
    hdr_buf[26..30].copy_from_slice(&src_ip.octets());
    hdr_buf[30..34].copy_from_slice(&dst_ip.octets());
    let csum = ipv4_checksum(&hdr_buf[14..34]);
    hdr_buf[24..26].copy_from_slice(&csum.to_be_bytes());

    hdr_buf[34..36].copy_from_slice(&src_port.to_be_bytes());
    hdr_buf[36..38].copy_from_slice(&dst_port.to_be_bytes());
    hdr_buf[38..42].copy_from_slice(&seq.to_be_bytes());
    hdr_buf[42..46].copy_from_slice(&ack.to_be_bytes());
    hdr_buf[46] = ((tcp_len / 4) as u8) << 4;
    hdr_buf[47] = flags;
    hdr_buf[48..50].copy_from_slice(&window.to_be_bytes());
    let tcp_csum = if needs_pseudo_csum {
        tcp_ipv4_pseudo_csum(src_ip, dst_ip, tcp_len + payload_len)
    } else {
        0 // VIRTIO_NET_HDR_F_DATA_VALID offload
    };
    hdr_buf[50..52].copy_from_slice(&tcp_csum.to_be_bytes());
    hdr_buf[52..54].copy_from_slice(&0u16.to_be_bytes());

    if let Some(mss) = syn_mss {
        hdr_buf[54] = 2;
        hdr_buf[55] = 4;
        hdr_buf[56..58].copy_from_slice(&mss.to_be_bytes());
        hdr_buf[58] = 1;
        hdr_buf[59] = 3;
        hdr_buf[60] = 3;
        hdr_buf[61] = HOST_WS_SHIFT;
    }

    14 + 20 + tcp_len
}

#[allow(clippy::too_many_arguments)]
fn encode_egress_udp_headers(
    cfg: &NetConfig,
    ip_id: u16,
    src_ip: Ipv4Addr,
    src_port: u16,
    dst_ip: Ipv4Addr,
    dst_port: u16,
    payload: &[u8],
    hdr_buf: &mut [u8; 42],
) -> usize {
    let udp_len = (8 + payload.len()) as u16;
    let ip_tot_len = 20 + udp_len;

    hdr_buf[0..6].copy_from_slice(&cfg.guest_mac);
    hdr_buf[6..12].copy_from_slice(&cfg.host_mac);
    hdr_buf[12..14].copy_from_slice(&0x0800u16.to_be_bytes());

    hdr_buf[14] = 0x45;
    hdr_buf[15] = 0x00;
    hdr_buf[16..18].copy_from_slice(&ip_tot_len.to_be_bytes());
    hdr_buf[18..20].copy_from_slice(&ip_id.to_be_bytes());
    hdr_buf[20..22].copy_from_slice(&0x4000u16.to_be_bytes());
    hdr_buf[22] = 64;
    hdr_buf[23] = 17;
    hdr_buf[24..26].copy_from_slice(&0u16.to_be_bytes());
    hdr_buf[26..30].copy_from_slice(&src_ip.octets());
    hdr_buf[30..34].copy_from_slice(&dst_ip.octets());
    let csum = ipv4_checksum(&hdr_buf[14..34]);
    hdr_buf[24..26].copy_from_slice(&csum.to_be_bytes());

    let mut uhdr = [0u8; 8];
    uhdr[0..2].copy_from_slice(&src_port.to_be_bytes());
    uhdr[2..4].copy_from_slice(&dst_port.to_be_bytes());
    uhdr[4..6].copy_from_slice(&udp_len.to_be_bytes());
    uhdr[6..8].copy_from_slice(&0u16.to_be_bytes());
    let ucsum = udp_checksum(src_ip, dst_ip, &uhdr, payload);
    uhdr[6..8].copy_from_slice(&ucsum.to_be_bytes());
    hdr_buf[34..42].copy_from_slice(&uhdr);
    42
}

fn encode_egress_icmp_frame(
    cfg: &NetConfig,
    ip_id: u16,
    src_ip: Ipv4Addr,
    dst_ip: Ipv4Addr,
    icmp_payload: &[u8],
) -> Vec<u8> {
    let ip_tot_len = (20 + icmp_payload.len()) as u16;
    let mut frame = Vec::with_capacity(14 + ip_tot_len as usize);
    frame.extend_from_slice(&cfg.guest_mac);
    frame.extend_from_slice(&cfg.host_mac);
    frame.extend_from_slice(&0x0800u16.to_be_bytes());

    let mut ip = [0u8; 20];
    ip[0] = 0x45;
    ip[2..4].copy_from_slice(&ip_tot_len.to_be_bytes());
    ip[4..6].copy_from_slice(&ip_id.to_be_bytes());
    ip[6..8].copy_from_slice(&0x4000u16.to_be_bytes());
    ip[8] = 64;
    ip[9] = 1; // ICMP
    ip[12..16].copy_from_slice(&src_ip.octets());
    ip[16..20].copy_from_slice(&dst_ip.octets());
    let csum = ipv4_checksum(&ip);
    ip[10..12].copy_from_slice(&csum.to_be_bytes());
    frame.extend_from_slice(&ip);
    frame.extend_from_slice(icmp_payload);
    frame
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
struct TcpFlowKey {
    guest_ip: Ipv4Addr,
    guest_port: u16,
    remote_ip: Ipv4Addr,
    remote_port: u16,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EgressTcpState {
    Connecting,
    SynRcvd,
    Established,
    FinWait,
}

/// Contiguous Host->Guest TCP send buffer that reads directly from the socket
/// via `libc::read` into `Vec` spare capacity (eliminating the intermediate
/// scratch copy) and yields a single contiguous slice for zero-copy VirtQueue RX.
struct EgressTxBuf {
    buf: Vec<u8>,
    head: usize,
}

impl EgressTxBuf {
    fn new() -> Self {
        Self {
            buf: Vec::new(),
            head: 0,
        }
    }

    #[inline]
    fn len(&self) -> usize {
        self.buf.len() - self.head
    }

    #[inline]
    fn is_empty(&self) -> bool {
        self.head == self.buf.len()
    }

    #[inline]
    fn slice_from(&self, off: usize) -> &[u8] {
        &self.buf[self.head + off..]
    }

    fn drain_front(&mut self, n: usize) {
        let take = n.min(self.len());
        self.head += take;
        if self.head == self.buf.len() {
            self.buf.clear();
            self.head = 0;
        }
    }

    fn shrink_idle(&mut self) {
        if self.head == self.buf.len() {
            self.buf.clear();
            self.head = 0;
            if self.buf.capacity() > EGRESS_SHRINK_THRESHOLD {
                self.buf.shrink_to(EGRESS_SHRINK_THRESHOLD);
            }
        }
    }

    fn maybe_compact(&mut self, min_tail: usize) {
        if self.head == 0 {
            return;
        }
        if self.head == self.buf.len() {
            self.buf.clear();
            self.head = 0;
            return;
        }
        let live = self.buf.len() - self.head;
        let max_buf = EGRESS_TX_INFLIGHT * 2;
        if self.head >= live || self.buf.len().saturating_add(min_tail) > max_buf {
            self.buf.copy_within(self.head.., 0);
            self.buf.truncate(live);
            self.head = 0;
        }
    }

    fn read_direct(&mut self, fd: RawFd, max_bytes: usize) -> isize {
        if max_bytes == 0 {
            return 0;
        }
        let want = max_bytes.min(256 * 1024);
        self.maybe_compact(want);
        if self.buf.capacity() - self.buf.len() < want {
            self.buf.reserve(want);
        }
        let old_len = self.buf.len();
        let spare = self.buf.spare_capacity_mut();
        let cap = want.min(spare.len());
        let rc = unsafe { libc::read(fd, spare.as_mut_ptr().cast(), cap) };
        if rc > 0 {
            unsafe {
                self.buf.set_len(old_len + rc as usize);
            }
        }
        rc
    }
}

struct EgressTcpFlow {
    id: usize,
    key: TcpFlowKey,
    fd: RawFd,
    state: EgressTcpState,
    snd_una: u32,
    snd_nxt: u32,
    snd_wnd: u32,
    peer_mss: usize,
    peer_ws: u8,
    host_ws: u8,
    rcv_nxt: u32,
    last_adv_wnd: usize,
    bytes_since_ack: usize,
    pending_to_host: VecDeque<u8>,
    tx_unacked: EgressTxBuf,
    tx_unsent_off: usize,
    host_readable: bool,
    host_writable: bool,
    write_ev_armed: bool,
    host_fin_queued: bool,
    host_fin_sent: bool,
    guest_fin: bool,
    created: Instant,
    last_activity: Instant,
    last_tx: Instant,
    fin_time: Option<Instant>,
}

impl EgressTcpFlow {
    fn rcv_wnd_bytes(&self) -> usize {
        EGRESS_RCV_WND.saturating_sub(self.pending_to_host.len())
    }

    fn encoded_rcv_wnd(&self) -> u16 {
        let scaled = self.rcv_wnd_bytes() >> self.host_ws;
        scaled.min(u16::MAX as usize) as u16
    }

    fn close_fd(&mut self) {
        if self.fd >= 0 {
            unsafe { libc::close(self.fd) };
            self.fd = -1;
        }
    }
}

impl Drop for EgressTcpFlow {
    fn drop(&mut self) {
        self.close_fd();
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
struct UdpFlowKey {
    guest_ip: Ipv4Addr,
    guest_port: u16,
    remote_ip: Ipv4Addr,
    remote_port: u16,
}

struct EgressUdpFlow {
    key: UdpFlowKey,
    target_ip: Ipv4Addr,
    fd: RawFd,
    got_reply: bool,
    failover_noted: bool,
    last_activity: Instant,
}

impl Drop for EgressUdpFlow {
    fn drop(&mut self) {
        if self.fd >= 0 {
            unsafe { libc::close(self.fd) };
            self.fd = -1;
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
struct IcmpFlowKey {
    guest_ip: Ipv4Addr,
    remote_ip: Ipv4Addr,
    icmp_id: u16,
}

struct EgressIcmpFlow {
    key: IcmpFlowKey,
    fd: RawFd,
    last_activity: Instant,
}

impl Drop for EgressIcmpFlow {
    fn drop(&mut self) {
        if self.fd >= 0 {
            unsafe { libc::close(self.fd) };
            self.fd = -1;
        }
    }
}

struct EgressTable {
    tcp_by_id: HashMap<usize, (TcpFlowKey, Arc<Mutex<EgressTcpFlow>>)>,
    tcp_by_key: HashMap<TcpFlowKey, usize>,
    udp_by_id: HashMap<usize, EgressUdpFlow>,
    udp_by_key: HashMap<UdpFlowKey, usize>,
    icmp_by_id: HashMap<usize, EgressIcmpFlow>,
    icmp_by_key: HashMap<IcmpFlowKey, usize>,
    next_id: usize,
}

impl EgressTable {
    fn new() -> Self {
        Self {
            tcp_by_id: HashMap::with_capacity(64),
            tcp_by_key: HashMap::with_capacity(64),
            udp_by_id: HashMap::with_capacity(32),
            udp_by_key: HashMap::with_capacity(32),
            icmp_by_id: HashMap::with_capacity(8),
            icmp_by_key: HashMap::with_capacity(8),
            next_id: 1,
        }
    }

    fn alloc_id(&mut self) -> usize {
        let id = self.next_id;
        self.next_id = self.next_id.wrapping_add(1).max(1);
        id
    }

    fn get_tcp(&self, id: usize) -> Option<Arc<Mutex<EgressTcpFlow>>> {
        self.tcp_by_id.get(&id).map(|(_, f)| f.clone())
    }

    fn get_tcp_by_key(&self, key: &TcpFlowKey) -> Option<(usize, Arc<Mutex<EgressTcpFlow>>)> {
        let &id = self.tcp_by_key.get(key)?;
        self.tcp_by_id.get(&id).map(|(_, f)| (id, f.clone()))
    }

    fn remove_tcp(&mut self, id: usize) {
        if let Some((key, _)) = self.tcp_by_id.remove(&id) {
            self.tcp_by_key.remove(&key);
        }
    }

    fn remove_udp(&mut self, id: usize) {
        if let Some(f) = self.udp_by_id.remove(&id) {
            self.udp_by_key.remove(&f.key);
        }
    }

    fn remove_icmp(&mut self, id: usize) {
        if let Some(f) = self.icmp_by_id.remove(&id) {
            self.icmp_by_key.remove(&f.key);
        }
    }
}

struct EgressTxState {
    queue: Option<VirtQueue>,
    mem: Option<Arc<GuestMemory>>,
    irq: Option<IrqLine>,
    kicked: bool,
    worker_parked: bool,
}

struct EgressShared {
    cfg: NetConfig,
    /// This Mac's own addresses, refused as destinations (`host_addrs.rs`).
    host: HostAddrs,
    dns: Mutex<DnsResolverState>,
    kq_fd: OwnedFd,
    rx: Mutex<RxRingState>,
    tx_state: (Mutex<EgressTxState>, Condvar),
    table: Mutex<EgressTable>,
    next_iss: AtomicU32,
    guest_tso4: AtomicBool,
    mrg_rxbuf: AtomicBool,
    rx_ready_init: AtomicBool,
    rx_backpressured: AtomicBool,
    rx_has_overflow: AtomicBool,
    pump_wake_pending: AtomicBool,
    pump_ready_pending: AtomicBool,
    pump_ready_flows: Mutex<Vec<usize>>,
    tx_worker_ready: AtomicBool,
    tx_worker_parked_fast: AtomicBool,
    tx_kicked_fast: AtomicBool,
    io_running: AtomicBool,
    fast_sweep_needed: AtomicBool,
    active_flows: AtomicUsize,
    metrics: Arc<NetMetrics>,
    paused: AtomicBool,
    shutdown: AtomicBool,
}

/// Fill a bounded range of the readable TX chain. Never splice bytes across
/// an unmapped descriptor or leave stale scratch bytes in a short packet.
#[inline]
fn copy_tx_bytes(
    bufs: &[DescBuf],
    mem: &GuestMemory,
    mut skip: usize,
    mut dst: &mut [u8],
) -> Option<()> {
    for b in bufs {
        if dst.is_empty() {
            break;
        }
        if b.is_write {
            continue;
        }
        let len = b.len as usize;
        if skip >= len {
            skip -= len;
            continue;
        }
        let src = &mem.read_slice(b.addr, len)?[skip..];
        skip = 0;
        let n = src.len().min(dst.len());
        dst[..n].copy_from_slice(&src[..n]);
        dst = &mut dst[n..];
    }
    dst.is_empty().then_some(())
}

/// UDP and ICMP share the header snapshot already taken for dispatch. Most
/// DNS requests fit entirely there. For larger datagrams copy only the
/// missing tail from guest RAM, keeping the original header intact.
fn tx_datagram<'a>(
    bufs: &[DescBuf],
    mem: &GuestMemory,
    eth: &'a [u8],
    offset: usize,
    len: usize,
    scratch: &'a mut [u8],
) -> Option<&'a [u8]> {
    let prefix = eth.get(offset..)?;
    if let Some(packet) = prefix.get(..len) {
        return Some(packet);
    }
    let packet = scratch.get_mut(..len)?;
    let (head, tail) = packet.split_at_mut(prefix.len());
    head.copy_from_slice(prefix);
    copy_tx_bytes(bufs, mem, VIRTIO_NET_HDR_LEN + eth.len(), tail)?;
    Some(packet)
}

impl EgressShared {
    #[inline]
    fn upstream_dns(&self) -> Ipv4Addr {
        self.dns.lock().unwrap().current()
    }

    /// Count and log a refusal of this Mac (its addresses or a gateway port
    /// it does not forward); other refusals are silent, as before.
    fn note_refusal(&self, why: EgressRefusal, proto: &str, ip: Ipv4Addr, port: u16) {
        if let EgressRefusal::Host(kind) = why {
            self.host.note_refused(kind, proto, ip, port, &self.metrics);
        }
    }

    /// The socket check behind the address snapshot: `fd` was just connected
    /// (or is connecting) to `target`. True when the source address the
    /// kernel chose says it goes to this Mac itself (an address the snapshot
    /// does not have yet, which is then read again) or out of an interface
    /// other than the LAN's; the refusal is counted.
    fn connected_to_host(&self, fd: RawFd, target: EgressTarget, proto: &str, port: u16) -> bool {
        let EgressTarget::Remote(ip) = target else {
            return false;
        };
        let Some(why) = self.host.socket_refusal(fd, ip) else {
            return false;
        };
        if why == HostRefusal::HostAddress {
            self.host.refresh();
        }
        self.host.note_refused(why, proto, ip, port, &self.metrics);
        true
    }

    /// The route check before a TCP connect: the kernel's route to `target`
    /// leaves to this Mac itself or out of an interface other than the LAN's.
    /// The refusal is counted, and nothing is sent to `target`.
    fn route_refused(&self, target: EgressTarget, port: u16) -> bool {
        let EgressTarget::Remote(ip) = target else {
            return false;
        };
        let Some(why) = self.host.route_refusal(ip, port) else {
            return false;
        };
        if why == HostRefusal::HostAddress {
            self.host.refresh();
        }
        self.host.note_refused(why, "tcp", ip, port, &self.metrics);
        true
    }
    #[allow(clippy::too_many_arguments)]
    fn send_tcp_slices(
        &self,
        key: TcpFlowKey,
        seq: u32,
        ack: u32,
        flags: u8,
        window: u16,
        payload_a: &[u8],
        payload_b: &[u8],
        syn_mss: Option<u16>,
        gso_mss: Option<u16>,
        priority: bool,
    ) -> bool {
        let payload_len = payload_a.len() + payload_b.len();
        let mut hdr = [0u8; 64];
        let is_gso = gso_mss.is_some() && payload_len > 0;
        let mut rx = self.rx.lock().unwrap();
        let ip_id = rx.next_ip_id();
        let hlen = encode_egress_tcp_headers(
            &self.cfg,
            ip_id,
            key.remote_ip,
            key.remote_port,
            key.guest_ip,
            key.guest_port,
            seq,
            ack,
            flags,
            window,
            payload_len,
            syn_mss,
            is_gso,
            &mut hdr,
        );
        let mut vhdr = [0u8; VIRTIO_NET_HDR_LEN];
        if let Some(mss) = gso_mss {
            vhdr[0] = VIRTIO_NET_HDR_F_NEEDS_CSUM;
            vhdr[1] = VIRTIO_NET_HDR_GSO_TCPV4;
            vhdr[2..4].copy_from_slice(&(hlen as u16).to_le_bytes());
            vhdr[4..6].copy_from_slice(&mss.to_le_bytes());
            vhdr[6..8].copy_from_slice(&34u16.to_le_bytes()); // Eth(14) + IPv4(20)
            vhdr[8..10].copy_from_slice(&16u16.to_le_bytes()); // TCP checksum offset
        } else {
            vhdr[0] = VIRTIO_NET_HDR_F_DATA_VALID;
        }
        let pushed = rx.send_parts_with_vhdr(
            vhdr,
            &hdr[..hlen],
            payload_a,
            payload_b,
            priority,
            &self.metrics,
        );
        if rx.has_overflow() {
            self.rx_has_overflow.store(true, Ordering::Release);
        }
        pushed
    }

    /// Enqueue a single flow for host-to-guest socket draining on `vmm-net-egress`
    /// without triggering an `O(N_flows)` full-table scan on every guest TCP ACK.
    fn enqueue_pump_flow(&self, id: usize) {
        if self.pump_wake_pending.load(Ordering::Acquire) {
            return;
        }
        let need_wake = {
            let mut ready = self.pump_ready_flows.lock().unwrap();
            if ready.len() >= 256 {
                ready.clear();
                self.pump_ready_pending.store(false, Ordering::Release);
                !self.pump_wake_pending.swap(true, Ordering::AcqRel)
            } else if ready.contains(&id) {
                false
            } else {
                ready.push(id);
                !self.pump_ready_pending.swap(true, Ordering::AcqRel)
            }
        };
        if need_wake {
            trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
        }
    }

    /// Direct RX ring injection for bulk TCP segments without allocating in
    /// `overflow_norm` when the guest RX ring is momentarily dry. Caller holds `rx`.
    #[allow(clippy::too_many_arguments)]
    fn try_send_tcp_no_overflow_locked(
        &self,
        rx: &mut RxRingState,
        key: TcpFlowKey,
        seq: u32,
        ack: u32,
        flags: u8,
        window: u16,
        payload: &[u8],
        gso_mss: Option<u16>,
    ) -> (bool, bool) {
        let mut hdr = [0u8; 64];
        let is_gso = gso_mss.is_some() && !payload.is_empty();
        let ip_id = rx.next_ip_id();
        let hlen = encode_egress_tcp_headers(
            &self.cfg,
            ip_id,
            key.remote_ip,
            key.remote_port,
            key.guest_ip,
            key.guest_port,
            seq,
            ack,
            flags,
            window,
            payload.len(),
            None,
            is_gso,
            &mut hdr,
        );
        let mut vhdr = [0u8; VIRTIO_NET_HDR_LEN];
        if let Some(mss) = gso_mss {
            vhdr[0] = VIRTIO_NET_HDR_F_NEEDS_CSUM;
            vhdr[1] = VIRTIO_NET_HDR_GSO_TCPV4;
            vhdr[2..4].copy_from_slice(&(hlen as u16).to_le_bytes());
            vhdr[4..6].copy_from_slice(&mss.to_le_bytes());
            vhdr[6..8].copy_from_slice(&34u16.to_le_bytes());
            vhdr[8..10].copy_from_slice(&16u16.to_le_bytes());
        } else {
            vhdr[0] = VIRTIO_NET_HDR_F_DATA_VALID;
        }
        rx.try_send_parts_no_overflow(vhdr, &hdr[..hlen], payload, &[], &self.metrics)
    }

    #[allow(clippy::too_many_arguments)]
    fn send_tcp(
        &self,
        key: TcpFlowKey,
        seq: u32,
        ack: u32,
        flags: u8,
        window: u16,
        payload: &[u8],
        syn_mss: Option<u16>,
        priority: bool,
    ) -> bool {
        self.send_tcp_slices(
            key,
            seq,
            ack,
            flags,
            window,
            payload,
            &[],
            syn_mss,
            None,
            priority,
        )
    }

    fn send_udp(&self, key: UdpFlowKey, payload: &[u8]) -> bool {
        let mut hdr = [0u8; 42];
        let mut rx = self.rx.lock().unwrap();
        let ip_id = rx.next_ip_id();
        let hlen = encode_egress_udp_headers(
            &self.cfg,
            ip_id,
            key.remote_ip,
            key.remote_port,
            key.guest_ip,
            key.guest_port,
            payload,
            &mut hdr,
        );
        rx.send_parts(&hdr[..hlen], payload, true, &self.metrics)
    }

    /// Transmit unsent bytes in `flow.tx_unacked` up to `snd_wnd` directly into guest RX
    /// descriptors (zero intermediate copy, zero overflow heap allocation), coalescing up to
    /// 60 KiB `GUEST_TSO4` super-frames when `VIRTIO_NET_F_GUEST_TSO4` + `VIRTIO_NET_F_MRG_RXBUF`
    /// are negotiated.
    fn flush_tcp_to_guest(&self, flow: &mut EgressTcpFlow) -> bool {
        let mut any = false;
        let wnd = flow.encoded_rcv_wnd();
        let use_gso =
            self.guest_tso4.load(Ordering::Relaxed) && self.mrg_rxbuf.load(Ordering::Relaxed);
        let max_seg = if use_gso {
            MAX_GUEST_TSO4_PAYLOAD
        } else {
            flow.peer_mss.min(9000)
        };
        let mut now_cached: Option<Instant> = None;

        // Hold `self.rx` once per bounded segment burst (up to 16 segments) instead of
        // locking/unlocking and publishing `rx_has_overflow` on every individual 60 KiB TSO frame.
        const MAX_RX_LOCK_BURST: usize = 16;
        let mut rx_full = false;
        while !rx_full && flow.tx_unsent_off < flow.tx_unacked.len() {
            let in_flight = flow.snd_nxt.wrapping_sub(flow.snd_una) as usize;
            if (flow.snd_wnd as usize).saturating_sub(in_flight) == 0 {
                break;
            }
            let mut rx = self.rx.lock().unwrap();
            let mut burst = 0usize;
            while burst < MAX_RX_LOCK_BURST && flow.tx_unsent_off < flow.tx_unacked.len() {
                let in_flight = flow.snd_nxt.wrapping_sub(flow.snd_una) as usize;
                let allowed = (flow.snd_wnd as usize).saturating_sub(in_flight);
                if allowed == 0 {
                    rx_full = true;
                    break;
                }
                let rem = flow.tx_unacked.len() - flow.tx_unsent_off;
                let seg_len = rem.min(allowed).min(max_seg);
                if seg_len == 0 {
                    rx_full = true;
                    break;
                }
                let payload = &flow.tx_unacked.slice_from(flow.tx_unsent_off)[..seg_len];
                let is_last = flow.tx_unsent_off + seg_len >= flow.tx_unacked.len();
                let flags = TCP_ACK | if is_last { TCP_PSH } else { 0 };
                let seq = flow.snd_nxt;
                let gso_mss = if use_gso && seg_len > flow.peer_mss {
                    Some(flow.peer_mss.min(u16::MAX as usize) as u16)
                } else {
                    None
                };

                let (mut sent_this, mut pushed_any) = self.try_send_tcp_no_overflow_locked(
                    &mut rx,
                    flow.key,
                    seq,
                    flow.rcv_nxt,
                    flags,
                    wnd,
                    payload,
                    gso_mss,
                );
                any |= pushed_any;
                if !sent_this {
                    // Publish backpressure with SeqCst and re-attempt once so a
                    // concurrent guest RX refill kick cannot miss the flag.
                    self.rx_backpressured.store(true, Ordering::SeqCst);
                    let (retry_sent, retry_pushed) = self.try_send_tcp_no_overflow_locked(
                        &mut rx,
                        flow.key,
                        seq,
                        flow.rcv_nxt,
                        flags,
                        wnd,
                        payload,
                        gso_mss,
                    );
                    sent_this = retry_sent;
                    pushed_any = retry_pushed;
                    any |= pushed_any;
                    if !sent_this {
                        rx_full = true;
                        break;
                    }
                }

                let now = *now_cached.get_or_insert_with(Instant::now);
                flow.snd_nxt = flow.snd_nxt.wrapping_add(seg_len as u32);
                flow.tx_unsent_off += seg_len;
                flow.last_tx = now;
                flow.last_activity = now;
                flow.bytes_since_ack = 0;
                flow.last_adv_wnd = flow.rcv_wnd_bytes();
                burst += 1;
            }
            self.rx_has_overflow
                .store(rx.has_overflow(), Ordering::Release);
        }

        if flow.host_fin_queued
            && !flow.host_fin_sent
            && flow.tx_unsent_off == flow.tx_unacked.len()
        {
            flow.host_fin_sent = true;
            flow.state = EgressTcpState::FinWait;
            let now = *now_cached.get_or_insert_with(Instant::now);
            flow.fin_time = Some(now);
            let seq = flow.snd_nxt;
            flow.snd_nxt = flow.snd_nxt.wrapping_add(1);
            flow.last_tx = now;
            any |= self.send_tcp(
                flow.key,
                seq,
                flow.rcv_nxt,
                TCP_FIN | TCP_ACK,
                wnd,
                &[],
                None,
                true,
            );
        }
        any
    }

    fn pump_tcp_from_host(&self, flow: &mut EgressTcpFlow, _scratch: &mut [u8]) -> (bool, bool) {
        if flow.state != EgressTcpState::Established {
            return (false, false);
        }
        let mut abort = false;
        let mut read_any = false;
        while flow.host_readable && !flow.host_fin_queued && flow.fd >= 0 {
            let avail = EGRESS_TX_INFLIGHT.saturating_sub(flow.tx_unacked.len());
            if avail == 0 {
                break;
            }
            let rc = flow.tx_unacked.read_direct(flow.fd, avail);
            if rc > 0 {
                read_any = true;
            } else if rc == 0 {
                flow.host_fin_queued = true;
                flow.host_readable = false;
                break;
            } else {
                let err = std::io::Error::last_os_error();
                if err.kind() == std::io::ErrorKind::WouldBlock {
                    flow.host_readable = false;
                    break;
                }
                if err.kind() == std::io::ErrorKind::Interrupted {
                    continue;
                }
                abort = true;
                break;
            }
        }
        if read_any {
            flow.last_activity = Instant::now();
            self.fast_sweep_needed.store(true, Ordering::Release);
        }
        let pushed = self.flush_tcp_to_guest(flow);
        (pushed, abort)
    }

    fn drain_pending_to_host(&self, flow: &mut EgressTcpFlow) -> (bool, bool) {
        if flow.fd < 0 {
            return (false, false);
        }
        let mut drained = 0usize;
        while !flow.pending_to_host.is_empty() && flow.host_writable {
            let (s1, s2) = flow.pending_to_host.as_slices();
            let mut iovs = [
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
            let rc = unsafe { libc::writev(flow.fd, iovs.as_mut_ptr(), niov) };
            if rc > 0 {
                let n = rc as usize;
                flow.pending_to_host.drain(..n);
                drained += n;
                flow.last_activity = Instant::now();
            } else if rc < 0 {
                let err = std::io::Error::last_os_error();
                if err.kind() == std::io::ErrorKind::WouldBlock {
                    flow.host_writable = false;
                    break;
                }
                if err.kind() == std::io::ErrorKind::Interrupted {
                    continue;
                }
                return (false, true);
            } else {
                break;
            }
        }

        if flow.pending_to_host.is_empty() {
            if flow.pending_to_host.capacity() > EGRESS_SHRINK_THRESHOLD {
                flow.pending_to_host.shrink_to(EGRESS_SHRINK_THRESHOLD);
            }
            flow.write_ev_armed = false;
        } else if !flow.write_ev_armed && flow.fd >= 0 {
            kq_ctl(
                self.kq_fd.as_raw_fd(),
                flow.fd,
                libc::EVFILT_WRITE,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                UDATA_TCP_TAG | flow.id,
            );
            flow.write_ev_armed = true;
        }
        if flow.guest_fin && flow.pending_to_host.is_empty() && flow.fd >= 0 {
            unsafe { libc::shutdown(flow.fd, libc::SHUT_WR) };
        }

        let mut pushed = false;
        if drained > 0 {
            let new_wnd = flow.rcv_wnd_bytes();
            if new_wnd >= flow.last_adv_wnd + EGRESS_ACK_COALESCE || flow.pending_to_host.is_empty()
            {
                flow.last_adv_wnd = new_wnd;
                flow.bytes_since_ack = 0;
                pushed = self.send_tcp(
                    flow.key,
                    flow.snd_nxt,
                    flow.rcv_nxt,
                    TCP_ACK,
                    flow.encoded_rcv_wnd(),
                    &[],
                    None,
                    true,
                );
            }
        }
        (pushed, false)
    }

    #[allow(clippy::too_many_arguments)]
    fn handle_tx_chain(
        &self,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        total_len: usize,
        scratch: &mut [u8],
        burst_now: Instant,
        pending_tx: &mut PendingTxBatch,
        pending_acks: &mut Vec<Arc<Mutex<EgressTcpFlow>>>,
    ) -> bool {
        if total_len <= VIRTIO_NET_HDR_LEN + 14 {
            return false;
        }
        let mut hdr = [0u8; 128];
        let hdr_copy_len = total_len.min(hdr.len());
        if copy_tx_bytes(bufs, mem, 0, &mut hdr[..hdr_copy_len]).is_none() {
            return false;
        }

        let eth = &hdr[VIRTIO_NET_HDR_LEN..hdr_copy_len];
        let ethertype = u16::from_be_bytes([eth[12], eth[13]]);

        // 1. ARP responder for 10.42.0.1
        if ethertype == 0x0806 {
            let flushed = pending_tx.flush(self, burst_now, pending_acks);
            if let Some(rep) = build_arp_reply_for_request(&self.cfg, eth) {
                let mut rx = self.rx.lock().unwrap();
                return flushed | rx.send_parts(&rep, &[], true, &self.metrics);
            }
            return flushed;
        }

        if ethertype != 0x0800 || eth.len() < 34 {
            return false;
        }
        let ihl = ((eth[14] & 0x0f) as usize) * 4;
        if ihl < 20 || eth.len() < 14 + ihl {
            return false;
        }
        let ip_tot_len = u16::from_be_bytes([eth[16], eth[17]]) as usize;
        let proto = eth[23];
        let src_ip = Ipv4Addr::new(eth[26], eth[27], eth[28], eth[29]);
        let dst_ip = Ipv4Addr::new(eth[30], eth[31], eth[32], eth[33]);
        let l4_off = 14 + ihl;

        match proto {
            6 => self.handle_tcp_tx(
                bufs,
                mem,
                total_len,
                &hdr,
                eth,
                l4_off,
                ihl,
                ip_tot_len,
                src_ip,
                dst_ip,
                scratch,
                burst_now,
                pending_tx,
                pending_acks,
            ),
            17 | 1 => {
                let flushed = pending_tx.flush(self, burst_now, pending_acks);
                if ip_tot_len < ihl + 8 || total_len < VIRTIO_NET_HDR_LEN + 14 + ip_tot_len {
                    return flushed;
                }
                let Some(packet) = tx_datagram(bufs, mem, eth, l4_off, ip_tot_len - ihl, scratch)
                else {
                    return flushed;
                };
                if proto == 17 {
                    flushed | self.handle_udp_tx(packet, src_ip, dst_ip)
                } else {
                    flushed | self.handle_icmp_tx(packet, src_ip, dst_ip)
                }
            }
            _ => false,
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn handle_tcp_tx(
        &self,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        total_len: usize,
        hdr: &[u8; 128],
        eth: &[u8],
        tcp_off: usize,
        ihl: usize,
        ip_tot_len: usize,
        src_ip: Ipv4Addr,
        dst_ip: Ipv4Addr,
        scratch: &mut [u8],
        burst_now: Instant,
        pending_tx: &mut PendingTxBatch,
        pending_acks: &mut Vec<Arc<Mutex<EgressTcpFlow>>>,
    ) -> bool {
        if eth.len() < tcp_off + 20 {
            return false;
        }
        let thl = (((eth[tcp_off + 12] >> 4) & 0x0f) as usize) * 4;
        if thl < 20 || eth.len() < tcp_off + thl {
            return false;
        }
        let guest_port = u16::from_be_bytes([eth[tcp_off], eth[tcp_off + 1]]);
        let remote_port = u16::from_be_bytes([eth[tcp_off + 2], eth[tcp_off + 3]]);
        let seg_seq = u32::from_be_bytes(eth[tcp_off + 4..tcp_off + 8].try_into().unwrap());
        let seg_ack = u32::from_be_bytes(eth[tcp_off + 8..tcp_off + 12].try_into().unwrap());
        let flags = eth[tcp_off + 13];
        let seg_wnd = u16::from_be_bytes([eth[tcp_off + 14], eth[tcp_off + 15]]);

        let hdr_total_in_chain = VIRTIO_NET_HDR_LEN + tcp_off + thl;
        let gso_type = hdr[1];
        let raw_payload = total_len.saturating_sub(hdr_total_in_chain);
        let payload_len = if gso_type == 0 && ip_tot_len >= ihl + thl {
            (ip_tot_len - ihl - thl).min(raw_payload)
        } else {
            raw_payload
        };

        let key = TcpFlowKey {
            guest_ip: src_ip,
            guest_port,
            remote_ip: dst_ip,
            remote_port,
        };

        // Fast-path cross-chain writev coalescing: consecutive in-order bulk
        // segments for the same TCP flow accumulate GuestMemory iovecs up to
        // 64 iovecs / 512 KiB before issuing a single libc::writev syscall.
        if (flags & (TCP_SYN | TCP_RST | TCP_FIN)) == 0
            && payload_len >= 8192
            && pending_tx.matches(&key, seg_seq, seg_ack)
            && pending_tx.try_append(bufs, mem, hdr_total_in_chain, payload_len)
        {
            return false;
        }
        let mut need_irq = pending_tx.flush(self, burst_now, pending_acks);

        // New outbound TCP connection (SYN without ACK)
        if (flags & (TCP_SYN | TCP_ACK)) == TCP_SYN {
            // Only gateway DNS uses the resolver. Ordinary connects need
            // neither its mutex nor the periodic resolv.conf metadata check.
            let upstream = if dst_ip == self.cfg.host_ip && remote_port == 53 {
                self.upstream_dns()
            } else {
                Ipv4Addr::UNSPECIFIED
            };
            let target = match resolve_egress_tcp_target(
                &self.cfg,
                dst_ip,
                remote_port,
                upstream,
                &self.host,
            ) {
                Ok(target) => target,
                Err(why) => {
                    self.note_refusal(why, "tcp", dst_ip, remote_port);
                    return need_irq
                        | self.send_tcp(
                            key,
                            0,
                            seg_seq.wrapping_add(1),
                            TCP_RST | TCP_ACK,
                            0,
                            &[],
                            None,
                            true,
                        );
                }
            };
            // The kernel's route, before any SYN leaves: a network only this
            // Mac reaches (a VM bridge, a VPN) or the Mac itself.
            if self.route_refused(target, remote_port) {
                return need_irq
                    | self.send_tcp(
                        key,
                        0,
                        seg_seq.wrapping_add(1),
                        TCP_RST | TCP_ACK,
                        0,
                        &[],
                        None,
                        true,
                    );
            }
            let connect_ip = target.ip();

            // Check existing flow or flow limit without holding table across syscalls.
            {
                let table = self.table.lock().unwrap();
                if let Some((_, existing)) = table.get_tcp_by_key(&key) {
                    drop(table);
                    let f = existing.lock().unwrap();
                    if f.state == EgressTcpState::SynRcvd {
                        let mss = self.cfg.mtu.saturating_sub(40).max(536);
                        let (sn, rn, wnd) = (f.snd_una, f.rcv_nxt, f.encoded_rcv_wnd());
                        drop(f);
                        return need_irq
                            | self.send_tcp(
                                key,
                                sn,
                                rn,
                                TCP_SYN | TCP_ACK,
                                wnd,
                                &[],
                                Some(mss),
                                true,
                            );
                    }
                    return need_irq;
                }
                if table.tcp_by_id.len() >= EGRESS_MAX_TCP_FLOWS {
                    drop(table);
                    return need_irq
                        | self.send_tcp(
                            key,
                            0,
                            seg_seq.wrapping_add(1),
                            TCP_RST | TCP_ACK,
                            0,
                            &[],
                            None,
                            true,
                        );
                }
            }

            let fd = unsafe { libc::socket(libc::AF_INET, libc::SOCK_STREAM, 0) };
            if fd < 0 {
                return need_irq
                    | self.send_tcp(
                        key,
                        0,
                        seg_seq.wrapping_add(1),
                        TCP_RST | TCP_ACK,
                        0,
                        &[],
                        None,
                        true,
                    );
            }
            unsafe {
                let fl = libc::fcntl(fd, libc::F_GETFL, 0);
                libc::fcntl(fd, libc::F_SETFL, fl | libc::O_NONBLOCK);
                let one: libc::c_int = 1;
                let buf_sz: libc::c_int = EGRESS_SOCK_BUF;
                libc::setsockopt(
                    fd,
                    libc::IPPROTO_TCP,
                    libc::TCP_NODELAY,
                    (&one as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
                libc::setsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_NOSIGPIPE,
                    (&one as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
                libc::setsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_SNDBUF,
                    (&buf_sz as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
                libc::setsockopt(
                    fd,
                    libc::SOL_SOCKET,
                    libc::SO_RCVBUF,
                    (&buf_sz as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            }

            let sin = libc::sockaddr_in {
                sin_len: std::mem::size_of::<libc::sockaddr_in>() as u8,
                sin_family: libc::AF_INET as libc::sa_family_t,
                sin_port: remote_port.to_be(),
                sin_addr: libc::in_addr {
                    s_addr: u32::from_ne_bytes(connect_ip.octets()),
                },
                sin_zero: [0; 8],
            };
            let rc = unsafe {
                libc::connect(
                    fd,
                    (&sin as *const libc::sockaddr_in).cast(),
                    std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t,
                )
            };
            let connected_now = if rc == 0 {
                true
            } else {
                let err = std::io::Error::last_os_error();
                if err.raw_os_error() == Some(libc::EINPROGRESS) {
                    false
                } else {
                    unsafe { libc::close(fd) };
                    return need_irq
                        | self.send_tcp(
                            key,
                            0,
                            seg_seq.wrapping_add(1),
                            TCP_RST | TCP_ACK,
                            0,
                            &[],
                            None,
                            true,
                        );
                }
            };
            // Behind the route check (a route that changed in between): an
            // address of this Mac the snapshot does not have yet (the kernel
            // chose it as the source), or another interface than the LAN's.
            // Abort (RST, not FIN) before the guest's handshake completes, so
            // no byte reaches the service.
            if self.connected_to_host(fd, target, "tcp", remote_port) {
                abort_close(fd);
                return need_irq
                    | self.send_tcp(
                        key,
                        0,
                        seg_seq.wrapping_add(1),
                        TCP_RST | TCP_ACK,
                        0,
                        &[],
                        None,
                        true,
                    );
            }

            let (mss, p_ws, has_ws) = parse_tcp_syn_options(&eth[tcp_off + 20..tcp_off + thl]);
            let iss = self.next_iss.fetch_add(65537, Ordering::Relaxed);
            let host_ws = if has_ws { HOST_WS_SHIFT } else { 0 };
            let peer_ws = if has_ws { p_ws } else { 0 };
            let state = if connected_now {
                EgressTcpState::SynRcvd
            } else {
                EgressTcpState::Connecting
            };
            let (id, wnd) = {
                let mut table = self.table.lock().unwrap();
                if table.tcp_by_key.contains_key(&key)
                    || table.tcp_by_id.len() >= EGRESS_MAX_TCP_FLOWS
                {
                    unsafe { libc::close(fd) };
                    return need_irq;
                }
                let id = table.alloc_id();
                let flow = EgressTcpFlow {
                    id,
                    key,
                    fd,
                    state,
                    snd_una: iss,
                    snd_nxt: iss.wrapping_add(1),
                    snd_wnd: seg_wnd as u32,
                    peer_mss: mss.min((self.cfg.mtu as usize).saturating_sub(40)).max(536),
                    peer_ws,
                    host_ws,
                    rcv_nxt: seg_seq.wrapping_add(1),
                    last_adv_wnd: EGRESS_RCV_WND,
                    bytes_since_ack: 0,
                    pending_to_host: VecDeque::new(),
                    tx_unacked: EgressTxBuf::new(),
                    tx_unsent_off: 0,
                    host_readable: false,
                    host_writable: connected_now,
                    write_ev_armed: !connected_now,
                    host_fin_queued: false,
                    host_fin_sent: false,
                    guest_fin: false,
                    created: burst_now,
                    last_activity: burst_now,
                    last_tx: burst_now,
                    fin_time: None,
                };
                let wnd = flow.encoded_rcv_wnd();
                table.tcp_by_key.insert(key, id);
                table
                    .tcp_by_id
                    .insert(id, (key, Arc::new(Mutex::new(flow))));
                (id, wnd)
            };
            if connected_now {
                kq_ctl(
                    self.kq_fd.as_raw_fd(),
                    fd,
                    libc::EVFILT_READ,
                    libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                    UDATA_TCP_TAG | id,
                );
                self.fast_sweep_needed.store(true, Ordering::Release);
                self.active_flows.fetch_add(1, Ordering::Relaxed);
                trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
                let adv_mss = self.cfg.mtu.saturating_sub(40).max(536);
                return need_irq
                    | self.send_tcp(
                        key,
                        iss,
                        seg_seq.wrapping_add(1),
                        TCP_SYN | TCP_ACK,
                        wnd,
                        &[],
                        Some(adv_mss),
                        true,
                    );
            } else {
                kq_ctl(
                    self.kq_fd.as_raw_fd(),
                    fd,
                    libc::EVFILT_WRITE,
                    libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                    UDATA_TCP_TAG | id,
                );
                self.fast_sweep_needed.store(true, Ordering::Release);
                self.active_flows.fetch_add(1, Ordering::Relaxed);
                trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
                return need_irq;
            }
        }

        let found = {
            let table = self.table.lock().unwrap();
            table.get_tcp_by_key(&key)
        };
        let Some((id, flow_arc)) = found else {
            if (flags & TCP_RST) == 0 && (flags & TCP_ACK) != 0 {
                return need_irq | self.send_tcp(key, seg_ack, 0, TCP_RST, 0, &[], None, true);
            }
            return need_irq;
        };

        if (flags & TCP_RST) != 0 {
            flow_arc.lock().unwrap().close_fd();
            self.table.lock().unwrap().remove_tcp(id);
            return need_irq;
        }

        let mut flow = flow_arc.lock().unwrap();
        if flow.fd < 0 {
            return need_irq;
        }
        flow.last_activity = burst_now;

        if flow.state == EgressTcpState::SynRcvd
            && (flags & TCP_ACK) != 0
            && seg_ack == flow.snd_nxt
        {
            flow.snd_una = seg_ack;
            flow.snd_wnd = (seg_wnd as u32) << flow.peer_ws;
            flow.state = EgressTcpState::Established;
            flow.host_readable = true;
            let (p, abort) = self.pump_tcp_from_host(&mut flow, scratch);
            need_irq |= p;
            if abort {
                let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
                flow.close_fd();
                drop(flow);
                self.table.lock().unwrap().remove_tcp(id);
                return need_irq | self.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
            }
        } else if (flags & TCP_ACK) != 0 && flow.state != EgressTcpState::Connecting {
            let old_wnd = flow.snd_wnd;
            flow.snd_wnd = (seg_wnd as u32) << flow.peer_ws;
            let acked = seg_ack.wrapping_sub(flow.snd_una) as i32;
            let wnd_opened = flow.snd_wnd > old_wnd;
            if acked > 0 {
                let data_acked = (acked as usize).min(flow.tx_unacked.len());
                if data_acked > 0 {
                    flow.tx_unacked.drain_front(data_acked);
                    flow.tx_unsent_off = flow.tx_unsent_off.saturating_sub(data_acked);
                }
                flow.snd_una = seg_ack;
            }
            if (acked > 0 || wnd_opened)
                && (flow.tx_unsent_off < flow.tx_unacked.len() || flow.host_readable)
            {
                if self.io_running.load(Ordering::Relaxed) {
                    // Hand Host->Guest socket reads to `vmm-net-egress` IO thread so
                    // `vmm-net-egress-tx` never blocks Guest->Host `writev` or fights
                    // over `flow.lock()` during `libc::read()`.
                    if flow.tx_unsent_off < flow.tx_unacked.len() {
                        need_irq |= self.flush_tcp_to_guest(&mut flow);
                    }
                    if flow.host_readable && flow.tx_unacked.len() < EGRESS_TX_INFLIGHT {
                        self.enqueue_pump_flow(id);
                    }
                } else {
                    let (p, abort) = self.pump_tcp_from_host(&mut flow, scratch);
                    need_irq |= p;
                    if abort {
                        let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
                        flow.close_fd();
                        drop(flow);
                        self.table.lock().unwrap().remove_tcp(id);
                        return need_irq
                            | self.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
                    }
                }
            }
        }

        // Start a coalesced TX writev batch for large in-order bulk segments so
        // adjacent 64 KiB TSO segments merge into a single libc::writev syscall.
        if (flags & (TCP_SYN | TCP_RST | TCP_FIN)) == 0
            && payload_len >= 8192
            && flow.state == EgressTcpState::Established
            && flow.pending_to_host.is_empty()
            && flow.fd >= 0
            && seg_seq == flow.rcv_nxt
            && pending_tx.start(
                id,
                key,
                flow_arc.clone(),
                seg_seq,
                seg_ack,
                bufs,
                mem,
                hdr_total_in_chain,
                payload_len,
            )
        {
            return need_irq;
        }

        let mut send_ack = false;
        let mut arm_write = false;
        let mut abort = false;

        if payload_len > 0 && flow.state == EgressTcpState::Established {
            let seq_diff = seg_seq.wrapping_sub(flow.rcv_nxt) as i32;
            if seq_diff > 0 {
                send_ack = true;
            } else {
                let overlap = (-seq_diff) as usize;
                if overlap >= payload_len {
                    send_ack = true;
                } else {
                    let new_bytes = payload_len - overlap;
                    let skip_total = hdr_total_in_chain + overlap;
                    if flow.pending_to_host.is_empty() && flow.fd >= 0 {
                        let mut iovs = [libc::iovec {
                            iov_base: std::ptr::null_mut(),
                            iov_len: 0,
                        }; EGRESS_MAX_COALESCE_IOVS];
                        let mut niov = 0usize;
                        let mut to_skip = skip_total;
                        let mut collected = 0usize;
                        for b in bufs {
                            if b.is_write {
                                continue;
                            }
                            let blen = b.len as usize;
                            if to_skip >= blen {
                                to_skip -= blen;
                                continue;
                            }
                            let Some(s) = mem.read_slice(b.addr, blen) else {
                                break;
                            };
                            let slice = &s[to_skip..];
                            to_skip = 0;
                            let take = slice.len().min(new_bytes - collected);
                            if take > 0 && niov < iovs.len() {
                                iovs[niov] = libc::iovec {
                                    iov_base: slice.as_ptr() as *mut libc::c_void,
                                    iov_len: take,
                                };
                                niov += 1;
                                collected += take;
                                if collected >= new_bytes {
                                    break;
                                }
                            }
                        }
                        let mut written = 0usize;
                        if niov > 0 {
                            loop {
                                let rc = unsafe {
                                    libc::writev(flow.fd, iovs.as_ptr(), niov as libc::c_int)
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
                                    flow.host_writable = false;
                                    arm_write = true;
                                    break;
                                }
                                abort = true;
                                break;
                            }
                        }
                        if !abort && written < new_bytes {
                            copy_chain_slice_into(
                                bufs,
                                mem,
                                skip_total + written,
                                new_bytes - written,
                                &mut flow.pending_to_host,
                            );
                            flow.host_writable = false;
                            arm_write = true;
                        }
                    } else if !abort {
                        copy_chain_slice_into(
                            bufs,
                            mem,
                            skip_total,
                            new_bytes,
                            &mut flow.pending_to_host,
                        );
                        arm_write = true;
                    }
                    if !abort {
                        flow.rcv_nxt = flow.rcv_nxt.wrapping_add(new_bytes as u32);
                        flow.bytes_since_ack += new_bytes;
                        // Linux sets TCP_PSH on every 64 KiB TSO segment; gate
                        // immediate PSH ACK to small (<8 KiB) interactive/tail
                        // writes and flush any remaining pending ACKs when the
                        // TX ring drains dry.
                        if flow.bytes_since_ack >= EGRESS_ACK_COALESCE
                            || flow.rcv_wnd_bytes() == 0
                            || ((flags & TCP_PSH) != 0 && payload_len < 8192)
                        {
                            send_ack = true;
                        } else if !pending_acks.iter().any(|p| Arc::ptr_eq(p, &flow_arc)) {
                            pending_acks.push(flow_arc.clone());
                        }
                    }
                }
            }
        }

        if abort {
            let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
            flow.close_fd();
            drop(flow);
            self.table.lock().unwrap().remove_tcp(id);
            return need_irq | self.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
        }

        if arm_write && !flow.write_ev_armed && flow.fd >= 0 {
            kq_ctl(
                self.kq_fd.as_raw_fd(),
                flow.fd,
                libc::EVFILT_WRITE,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                UDATA_TCP_TAG | id,
            );
            flow.write_ev_armed = true;
        }

        if (flags & TCP_FIN) != 0
            && !flow.guest_fin
            && seg_seq.wrapping_add(payload_len as u32) == flow.rcv_nxt
        {
            flow.rcv_nxt = flow.rcv_nxt.wrapping_add(1);
            flow.guest_fin = true;
            send_ack = true;
            if flow.pending_to_host.is_empty() && flow.fd >= 0 {
                unsafe { libc::shutdown(flow.fd, libc::SHUT_WR) };
            }
        }

        if send_ack {
            flow.bytes_since_ack = 0;
            flow.last_adv_wnd = flow.rcv_wnd_bytes();
            need_irq |= self.send_tcp(
                flow.key,
                flow.snd_nxt,
                flow.rcv_nxt,
                TCP_ACK,
                flow.encoded_rcv_wnd(),
                &[],
                None,
                true,
            );
        }

        let remove_done = flow.guest_fin
            && flow.host_fin_sent
            && flow.pending_to_host.is_empty()
            && flow.tx_unacked.is_empty()
            && flow.snd_una == flow.snd_nxt;
        if remove_done {
            flow.close_fd();
            drop(flow);
            self.table.lock().unwrap().remove_tcp(id);
        }

        need_irq
    }

    fn handle_udp_tx(&self, udp: &[u8], src_ip: Ipv4Addr, dst_ip: Ipv4Addr) -> bool {
        // Dispatch checked the minimum transport header and IPv4 length.
        let guest_port = u16::from_be_bytes([udp[0], udp[1]]);
        let remote_port = u16::from_be_bytes([udp[2], udp[3]]);
        let udp_len = u16::from_be_bytes([udp[4], udp[5]]) as usize;
        let Some(payload) = udp.get(8..udp_len) else {
            return false;
        };

        // Only the gateway's DNS port asks for the resolver (and its lock).
        let upstream = if dst_ip == self.cfg.host_ip && remote_port == 53 {
            let mut answer = [0u8; HOST_DNS_REPLY_LEN];
            if let Some(reply) = try_local_host_dns_reply(payload, self.cfg.host_ip, &mut answer) {
                let key = UdpFlowKey {
                    guest_ip: src_ip,
                    guest_port,
                    remote_ip: dst_ip,
                    remote_port,
                };
                return self.send_udp(key, reply);
            }
            self.upstream_dns()
        } else {
            Ipv4Addr::UNSPECIFIED
        };
        let target =
            match resolve_egress_udp_target(&self.cfg, dst_ip, remote_port, upstream, &self.host) {
                Ok(target) => target,
                Err(why) => {
                    self.note_refusal(why, "udp", dst_ip, remote_port);
                    return false;
                }
            };
        let target_ip = target.ip();

        let key = UdpFlowKey {
            guest_ip: src_ip,
            guest_port,
            remote_ip: dst_ip,
            remote_port,
        };

        let mut table = self.table.lock().unwrap();
        let existing_fd = if let Some(&id) = table.udp_by_key.get(&key) {
            let stale_target = table
                .udp_by_id
                .get(&id)
                .is_some_and(|f| f.target_ip != target_ip);
            if stale_target {
                table.remove_udp(id);
                None
            } else if let Some(f) = table.udp_by_id.get_mut(&id) {
                f.last_activity = Instant::now();
                Some(f.fd)
            } else {
                None
            }
        } else {
            None
        };
        let fd = if let Some(fd) = existing_fd {
            fd
        } else {
            if table.udp_by_id.len() >= EGRESS_MAX_UDP_FLOWS {
                // Evict oldest UDP NAT entry
                if let Some((&oldest_id, _)) =
                    table.udp_by_id.iter().min_by_key(|(_, f)| f.last_activity)
                {
                    table.remove_udp(oldest_id);
                }
            }
            let fd = unsafe { libc::socket(libc::AF_INET, libc::SOCK_DGRAM, 0) };
            if fd < 0 {
                return false;
            }
            unsafe {
                let fl = libc::fcntl(fd, libc::F_GETFL, 0);
                libc::fcntl(fd, libc::F_SETFL, fl | libc::O_NONBLOCK);
            }
            let sin = libc::sockaddr_in {
                sin_len: std::mem::size_of::<libc::sockaddr_in>() as u8,
                sin_family: libc::AF_INET as libc::sa_family_t,
                sin_port: remote_port.to_be(),
                sin_addr: libc::in_addr {
                    s_addr: u32::from_ne_bytes(target_ip.octets()),
                },
                sin_zero: [0; 8],
            };
            if unsafe {
                libc::connect(
                    fd,
                    (&sin as *const libc::sockaddr_in).cast(),
                    std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t,
                )
            } < 0
            {
                unsafe { libc::close(fd) };
                return false;
            }
            // A UDP connect sends nothing: refused before the first datagram
            // (the Mac itself, or a route out of another interface than the
            // LAN's).
            if self.connected_to_host(fd, target, "udp", remote_port) {
                unsafe { libc::close(fd) };
                return false;
            }
            let id = table.alloc_id();
            kq_ctl(
                self.kq_fd.as_raw_fd(),
                fd,
                libc::EVFILT_READ,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                UDATA_UDP_TAG | id,
            );
            table.udp_by_key.insert(key, id);
            table.udp_by_id.insert(
                id,
                EgressUdpFlow {
                    key,
                    target_ip,
                    fd,
                    got_reply: false,
                    failover_noted: false,
                    last_activity: Instant::now(),
                },
            );
            trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
            fd
        };

        let _ = unsafe { libc::send(fd, payload.as_ptr().cast(), payload.len(), 0) };
        false
    }

    fn handle_icmp_tx(&self, icmp: &[u8], src_ip: Ipv4Addr, dst_ip: Ipv4Addr) -> bool {
        if icmp[0] != 8 {
            return false; // Only handle ICMP Echo Request
        }

        // Gateway self-ping: instant local echo reply
        if dst_ip == self.cfg.host_ip {
            let mut reply = icmp.to_vec();
            reply[0] = 0; // Echo Reply
            reply[2] = 0;
            reply[3] = 0;
            let csum = internet_checksum(0, &reply);
            reply[2..4].copy_from_slice(&csum.to_be_bytes());
            let mut rx = self.rx.lock().unwrap();
            let ip_id = rx.next_ip_id();
            let frame = encode_egress_icmp_frame(&self.cfg, ip_id, dst_ip, src_ip, &reply);
            return rx.send_parts(&frame, &[], true, &self.metrics);
        }

        if is_blocked_egress_ip(dst_ip) {
            return false;
        }
        if self.host.is_host(dst_ip) {
            self.host
                .note_refused(HostRefusal::HostAddress, "icmp", dst_ip, 0, &self.metrics);
            return false;
        }

        let icmp_id = u16::from_be_bytes([icmp[4], icmp[5]]);
        let key = IcmpFlowKey {
            guest_ip: src_ip,
            remote_ip: dst_ip,
            icmp_id,
        };
        let mut table = self.table.lock().unwrap();
        let fd = if let Some(&id) = table.icmp_by_key.get(&key) {
            if let Some(f) = table.icmp_by_id.get_mut(&id) {
                f.last_activity = Instant::now();
                f.fd
            } else {
                return false;
            }
        } else {
            if table.icmp_by_id.len() >= EGRESS_MAX_ICMP_FLOWS
                && let Some((&oldest_id, _)) =
                    table.icmp_by_id.iter().min_by_key(|(_, f)| f.last_activity)
            {
                table.remove_icmp(oldest_id);
            }
            // macOS supports unprivileged SOCK_DGRAM / IPPROTO_ICMP echo sockets!
            let fd = unsafe { libc::socket(libc::AF_INET, libc::SOCK_DGRAM, libc::IPPROTO_ICMP) };
            if fd < 0 {
                return false;
            }
            unsafe {
                let fl = libc::fcntl(fd, libc::F_GETFL, 0);
                libc::fcntl(fd, libc::F_SETFL, fl | libc::O_NONBLOCK);
            }
            let sin = libc::sockaddr_in {
                sin_len: std::mem::size_of::<libc::sockaddr_in>() as u8,
                sin_family: libc::AF_INET as libc::sa_family_t,
                sin_port: 0,
                sin_addr: libc::in_addr {
                    s_addr: u32::from_ne_bytes(dst_ip.octets()),
                },
                sin_zero: [0; 8],
            };
            if unsafe {
                libc::connect(
                    fd,
                    (&sin as *const libc::sockaddr_in).cast(),
                    std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t,
                )
            } < 0
            {
                unsafe { libc::close(fd) };
                return false;
            }
            if self.connected_to_host(fd, EgressTarget::Remote(dst_ip), "icmp", 0) {
                unsafe { libc::close(fd) };
                return false;
            }
            let id = table.alloc_id();
            kq_ctl(
                self.kq_fd.as_raw_fd(),
                fd,
                libc::EVFILT_READ,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                UDATA_ICMP_TAG | id,
            );
            table.icmp_by_key.insert(key, id);
            table.icmp_by_id.insert(
                id,
                EgressIcmpFlow {
                    key,
                    fd,
                    last_activity: Instant::now(),
                },
            );
            trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
            fd
        };
        let _ = unsafe { libc::send(fd, icmp.as_ptr().cast(), icmp.len(), 0) };
        false
    }
}

fn run_egress_io_loop(shared: Arc<EgressShared>) {
    unsafe {
        libc::pthread_set_qos_class_self_np(libc::qos_class_t::QOS_CLASS_USER_INTERACTIVE, 0);
    }
    shared.io_running.store(true, Ordering::Release);
    let kq = shared.kq_fd.as_raw_fd();
    let mut scratch = vec![0u8; 128 * 1024];
    let mut events = [libc::kevent {
        ident: 0,
        filter: 0,
        flags: 0,
        fflags: 0,
        data: 0,
        udata: std::ptr::null_mut(),
    }; 128];
    let mut last_sweep = Instant::now();
    let mut tcp_snapshot: Vec<(usize, Arc<Mutex<EgressTcpFlow>>)> = Vec::with_capacity(64);
    let mut ready_ids: Vec<usize> = Vec::with_capacity(64);

    loop {
        if shared.shutdown.load(Ordering::Relaxed) {
            break;
        }
        if shared.rx_has_overflow.load(Ordering::Acquire) {
            let mut rx = shared.rx.lock().unwrap();
            let pushed = rx.drain_overflow(&shared.metrics);
            shared
                .rx_has_overflow
                .store(rx.has_overflow(), Ordering::Release);
            if pushed {
                rx.raise_irq();
            }
        }

        // Lock-free kevent timeout selection (eliminates per-kevent all-flow mutex walk).
        let wait_timeout: Option<Duration> = if shared.fast_sweep_needed.load(Ordering::Acquire) {
            Some(Duration::from_millis(50))
        } else if shared.active_flows.load(Ordering::Acquire) > 0 {
            Some(Duration::from_secs(1))
        } else if shared.host.refuses() {
            // Idle with host-addr refusal: route socket wakes immediately on
            // network changes; periodic fallback refresh only every 5 s (0.2/s).
            Some(crate::host_addrs::PERIODIC_REFRESH)
        } else {
            None
        };
        let ts = wait_timeout.map(|d| libc::timespec {
            tv_sec: d.as_secs() as libc::time_t,
            tv_nsec: d.subsec_nanos() as libc::c_long,
        });
        let ts_ptr = ts
            .as_ref()
            .map_or(std::ptr::null(), |t| t as *const libc::timespec);
        let n = unsafe {
            libc::kevent(
                kq,
                std::ptr::null(),
                0,
                events.as_mut_ptr(),
                events.len() as libc::c_int,
                ts_ptr,
            )
        };

        let mut need_irq = false;
        if n > 0 {
            for ev in &events[..n as usize] {
                let udata = ev.udata as usize;
                let tag = udata & 0xf000_0000;
                let id = udata & 0x0fff_ffff;
                if tag == UDATA_ROUTE_TAG {
                    // An address or interface of this Mac changed.
                    shared.host.on_route_readable();
                    continue;
                }
                if tag == UDATA_TCP_TAG {
                    let flow_arc = { shared.table.lock().unwrap().get_tcp(id) };
                    let Some(flow_arc) = flow_arc else {
                        continue;
                    };
                    let mut flow = flow_arc.lock().unwrap();
                    if flow.fd < 0 {
                        continue;
                    }
                    if flow.state == EgressTcpState::Connecting && ev.filter == libc::EVFILT_WRITE {
                        flow.write_ev_armed = false;
                        let mut so_err: libc::c_int = 0;
                        let mut len = std::mem::size_of::<libc::c_int>() as libc::socklen_t;
                        let grc = unsafe {
                            libc::getsockopt(
                                flow.fd,
                                libc::SOL_SOCKET,
                                libc::SO_ERROR,
                                (&mut so_err as *mut libc::c_int).cast(),
                                &mut len,
                            )
                        };
                        if grc == 0 && so_err == 0 {
                            flow.state = EgressTcpState::SynRcvd;
                            flow.host_writable = true;
                            flow.last_tx = Instant::now();
                            flow.last_activity = flow.last_tx;
                            kq_ctl(
                                kq,
                                flow.fd,
                                libc::EVFILT_READ,
                                libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                                udata,
                            );
                            let adv_mss = shared.cfg.mtu.saturating_sub(40).max(536);
                            need_irq |= shared.send_tcp(
                                flow.key,
                                flow.snd_una,
                                flow.rcv_nxt,
                                TCP_SYN | TCP_ACK,
                                flow.encoded_rcv_wnd(),
                                &[],
                                Some(adv_mss),
                                true,
                            );
                        } else {
                            let (k, rn) = (flow.key, flow.rcv_nxt);
                            flow.close_fd();
                            drop(flow);
                            shared.table.lock().unwrap().remove_tcp(id);
                            need_irq |=
                                shared.send_tcp(k, 0, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
                        }
                        continue;
                    }

                    let mut abort = false;
                    if ev.filter == libc::EVFILT_READ {
                        flow.host_readable = true;
                        let (p, a) = shared.pump_tcp_from_host(&mut flow, &mut scratch);
                        need_irq |= p;
                        abort |= a;
                    } else if ev.filter == libc::EVFILT_WRITE {
                        // EV_ONESHOT automatically disarmed the filter in kqueue.
                        flow.write_ev_armed = false;
                        flow.host_writable = true;
                        let (p, a) = shared.drain_pending_to_host(&mut flow);
                        need_irq |= p;
                        abort |= a;
                    }
                    if abort {
                        let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
                        flow.close_fd();
                        drop(flow);
                        shared.table.lock().unwrap().remove_tcp(id);
                        need_irq |=
                            shared.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
                    } else if flow.guest_fin
                        && flow.host_fin_sent
                        && flow.pending_to_host.is_empty()
                        && flow.tx_unacked.is_empty()
                        && flow.snd_una == flow.snd_nxt
                    {
                        flow.close_fd();
                        drop(flow);
                        shared.table.lock().unwrap().remove_tcp(id);
                    }
                } else if tag == UDATA_UDP_TAG {
                    let mut table = shared.table.lock().unwrap();
                    let Some(flow) = table.udp_by_id.get_mut(&id) else {
                        continue;
                    };
                    loop {
                        let udp_cap = scratch.len().min(65507);
                        let rc =
                            unsafe { libc::recv(flow.fd, scratch.as_mut_ptr().cast(), udp_cap, 0) };
                        if rc > 0 {
                            flow.got_reply = true;
                            flow.last_activity = Instant::now();
                            need_irq |= shared.send_udp(flow.key, &scratch[..rc as usize]);
                        } else {
                            break;
                        }
                    }
                } else if tag == UDATA_ICMP_TAG {
                    let mut table = shared.table.lock().unwrap();
                    let Some(flow) = table.icmp_by_id.get_mut(&id) else {
                        continue;
                    };
                    loop {
                        let rc =
                            unsafe { libc::recv(flow.fd, scratch.as_mut_ptr().cast(), 1480, 0) };
                        if rc >= 8 {
                            flow.last_activity = Instant::now();
                            // Darwin SOCK_DGRAM/IPPROTO_ICMP returns the IPv4 header + ICMP payload
                            let pkt = &scratch[..rc as usize];
                            let icmp_slice = if (pkt[0] >> 4) == 4 {
                                let ihl = ((pkt[0] & 0x0f) as usize) * 4;
                                if pkt.len() > ihl + 8 {
                                    &pkt[ihl..]
                                } else {
                                    pkt
                                }
                            } else {
                                pkt
                            };
                            let mut reply = icmp_slice.to_vec();
                            // Restore guest's original ICMP echo ID & recompute checksum
                            reply[4..6].copy_from_slice(&flow.key.icmp_id.to_be_bytes());
                            reply[2] = 0;
                            reply[3] = 0;
                            let csum = internet_checksum(0, &reply);
                            reply[2..4].copy_from_slice(&csum.to_be_bytes());
                            let mut rx = shared.rx.lock().unwrap();
                            let ip_id = rx.next_ip_id();
                            let frame = encode_egress_icmp_frame(
                                &shared.cfg,
                                ip_id,
                                flow.key.remote_ip,
                                flow.key.guest_ip,
                                &reply,
                            );
                            need_irq |= rx.send_parts(&frame, &[], true, &shared.metrics);
                        } else {
                            break;
                        }
                    }
                }
            }
        }

        // Wake from guest RX refill (global backpressure) or targeted per-flow TX ACK
        // pump hint: drain flows directly from `EgressTcpFlow::tx_unacked` while
        // reusing `tcp_snapshot`/`ready_ids` (0 allocs, O(ready) on ACK wakes).
        let pump_all = shared.pump_wake_pending.swap(false, Ordering::AcqRel);
        let pump_ready = if pump_all {
            shared.pump_ready_pending.store(false, Ordering::Release);
            shared.pump_ready_flows.lock().unwrap().clear();
            false
        } else {
            shared.pump_ready_pending.swap(false, Ordering::AcqRel)
        };
        if pump_all || pump_ready {
            tcp_snapshot.clear();
            if pump_all {
                let table = shared.table.lock().unwrap();
                tcp_snapshot.extend(table.tcp_by_id.iter().map(|(&id, (_, f))| (id, f.clone())));
            } else {
                ready_ids.clear();
                {
                    let mut q = shared.pump_ready_flows.lock().unwrap();
                    std::mem::swap(&mut ready_ids, &mut *q);
                }
                if !ready_ids.is_empty() {
                    let table = shared.table.lock().unwrap();
                    for &id in &ready_ids {
                        if let Some((_, f)) = table.tcp_by_id.get(&id) {
                            tcp_snapshot.push((id, f.clone()));
                        }
                    }
                }
            }
            for (id, flow_arc) in tcp_snapshot.drain(..) {
                let mut flow = flow_arc.lock().unwrap();
                if flow.fd < 0 || flow.state != EgressTcpState::Established {
                    continue;
                }
                if flow.tx_unsent_off < flow.tx_unacked.len()
                    || (flow.host_readable && flow.tx_unacked.len() < EGRESS_TX_INFLIGHT)
                {
                    let (p, abort) = shared.pump_tcp_from_host(&mut flow, &mut scratch);
                    need_irq |= p;
                    if abort {
                        let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
                        flow.close_fd();
                        drop(flow);
                        shared.table.lock().unwrap().remove_tcp(id);
                        need_irq |=
                            shared.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
                    }
                }
            }
        }

        // Periodic timer sweep: TCP retransmits, connect timeouts, UDP/ICMP NAT GC
        if last_sweep.elapsed() >= Duration::from_millis(50) {
            last_sweep = Instant::now();
            // A routing notification may be lost; the snapshot is read again
            // every host_addrs::PERIODIC_REFRESH regardless.
            shared.host.refresh_if_due();
            tcp_snapshot.clear();
            let total_flows = {
                let table = shared.table.lock().unwrap();
                tcp_snapshot.extend(table.tcp_by_id.iter().map(|(&id, (_, f))| (id, f.clone())));
                tcp_snapshot.len() + table.udp_by_id.len() + table.icmp_by_id.len()
            };
            shared.active_flows.store(total_flows, Ordering::Release);
            let mut any_fast_sweep = false;
            let mut dead_tcp = Vec::new();
            for (id, flow_arc) in tcp_snapshot.drain(..) {
                let mut flow = flow_arc.lock().unwrap();
                if flow.fd < 0 {
                    dead_tcp.push((id, None));
                    continue;
                }
                if flow.state == EgressTcpState::Connecting
                    || flow.state == EgressTcpState::SynRcvd
                    || !flow.tx_unacked.is_empty()
                    || flow.fin_time.is_some()
                {
                    any_fast_sweep = true;
                }
                if flow.state == EgressTcpState::Connecting
                    && flow.created.elapsed() >= Duration::from_secs(15)
                {
                    let rst = (flow.key, 0, flow.rcv_nxt);
                    flow.close_fd();
                    dead_tcp.push((id, Some(rst)));
                } else if flow.state == EgressTcpState::SynRcvd
                    && flow.last_tx.elapsed() >= Duration::from_millis(500)
                {
                    if flow.created.elapsed() >= Duration::from_secs(10) {
                        flow.close_fd();
                        dead_tcp.push((id, None));
                    } else {
                        flow.last_tx = Instant::now();
                        let mss = shared.cfg.mtu.saturating_sub(40).max(536);
                        need_irq |= shared.send_tcp(
                            flow.key,
                            flow.snd_una,
                            flow.rcv_nxt,
                            TCP_SYN | TCP_ACK,
                            flow.encoded_rcv_wnd(),
                            &[],
                            Some(mss),
                            true,
                        );
                    }
                } else if !flow.tx_unacked.is_empty()
                    && flow.last_tx.elapsed() >= Duration::from_millis(250)
                {
                    flow.tx_unsent_off = 0;
                    flow.snd_nxt = flow.snd_una;
                    need_irq |= shared.flush_tcp_to_guest(&mut flow);
                } else if let Some(ft) = flow.fin_time {
                    if ft.elapsed() >= Duration::from_secs(2) {
                        flow.close_fd();
                        dead_tcp.push((id, None));
                    }
                } else if flow.last_activity.elapsed() >= Duration::from_secs(300) {
                    flow.close_fd();
                    dead_tcp.push((id, None));
                } else if flow.tx_unacked.is_empty()
                    && flow.last_activity.elapsed() >= Duration::from_secs(1)
                {
                    flow.tx_unacked.shrink_idle();
                }
            }
            if !dead_tcp.is_empty() {
                let mut table = shared.table.lock().unwrap();
                for (id, _) in &dead_tcp {
                    table.remove_tcp(*id);
                }
                shared.active_flows.store(
                    table.tcp_by_id.len() + table.udp_by_id.len() + table.icmp_by_id.len(),
                    Ordering::Release,
                );
                drop(table);
                for (_, rst) in dead_tcp {
                    if let Some((k, sn, rn)) = rst {
                        need_irq |=
                            shared.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
                    }
                }
            }
            shared
                .fast_sweep_needed
                .store(any_fast_sweep, Ordering::Release);
            let mut table = shared.table.lock().unwrap();

            let mut dns_timed_out = false;
            let mut dead_udp = Vec::new();
            for (&id, f) in table.udp_by_id.iter_mut() {
                let elapsed = f.last_activity.elapsed();
                if f.key.remote_ip == shared.cfg.host_ip && f.key.remote_port == 53 {
                    if f.got_reply && elapsed >= Duration::from_secs(5) {
                        dead_udp.push(id);
                    } else if !f.got_reply && elapsed >= Duration::from_secs(3) {
                        if !f.failover_noted {
                            f.failover_noted = true;
                            dns_timed_out = true;
                        }
                        if elapsed >= Duration::from_secs(10) {
                            dead_udp.push(id);
                        }
                    }
                } else if elapsed >= Duration::from_secs(45) {
                    dead_udp.push(id);
                }
            }
            if dns_timed_out {
                shared.dns.lock().unwrap().rotate_failover();
            }
            for id in dead_udp {
                table.remove_udp(id);
            }
            let dead_icmp: Vec<usize> = table
                .icmp_by_id
                .iter()
                .filter(|(_, f)| f.last_activity.elapsed() >= Duration::from_secs(15))
                .map(|(&id, _)| id)
                .collect();
            for id in dead_icmp {
                table.remove_icmp(id);
            }
        }

        if need_irq {
            shared.rx.lock().unwrap().raise_irq();
        }
    }
}

/// Accumulates contiguous in-order guest TX payload slices for a single TCP
/// flow across consecutive virtqueue descriptor chains so up to 64 iovecs /
/// 512 KiB are flushed to the Darwin socket in a single `libc::writev` syscall.
/// Always flushed BEFORE `push_used_batch` returns descriptors to the guest.
struct PendingTxBatch {
    flow_id: usize,
    key: TcpFlowKey,
    flow: Option<Arc<Mutex<EgressTcpFlow>>>,
    next_seq: u32,
    last_ack: u32,
    iovs: [libc::iovec; EGRESS_MAX_COALESCE_IOVS],
    niov: usize,
    total_bytes: usize,
}

impl PendingTxBatch {
    fn new() -> Self {
        Self {
            flow_id: 0,
            key: TcpFlowKey {
                guest_ip: Ipv4Addr::UNSPECIFIED,
                guest_port: 0,
                remote_ip: Ipv4Addr::UNSPECIFIED,
                remote_port: 0,
            },
            flow: None,
            next_seq: 0,
            last_ack: 0,
            iovs: [libc::iovec {
                iov_base: std::ptr::null_mut(),
                iov_len: 0,
            }; EGRESS_MAX_COALESCE_IOVS],
            niov: 0,
            total_bytes: 0,
        }
    }

    #[inline]
    fn matches(&self, key: &TcpFlowKey, seg_seq: u32, seg_ack: u32) -> bool {
        self.flow.is_some()
            && self.key == *key
            && seg_seq == self.next_seq
            && seg_ack == self.last_ack
    }

    fn collect_iovs(
        &mut self,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        skip_total: usize,
        payload_len: usize,
    ) -> bool {
        if self.total_bytes + payload_len > EGRESS_MAX_COALESCE_BYTES {
            return false;
        }
        let start_niov = self.niov;
        let mut to_skip = skip_total;
        let mut collected = 0usize;
        for b in bufs {
            if b.is_write {
                continue;
            }
            let blen = b.len as usize;
            if to_skip >= blen {
                to_skip -= blen;
                continue;
            }
            let Some(s) = mem.read_slice(b.addr, blen) else {
                self.niov = start_niov;
                return false;
            };
            let slice = &s[to_skip..];
            to_skip = 0;
            let take = slice.len().min(payload_len - collected);
            if take > 0 {
                if self.niov >= EGRESS_MAX_COALESCE_IOVS {
                    self.niov = start_niov;
                    return false;
                }
                self.iovs[self.niov] = libc::iovec {
                    iov_base: slice.as_ptr() as *mut libc::c_void,
                    iov_len: take,
                };
                self.niov += 1;
                collected += take;
                if collected >= payload_len {
                    break;
                }
            }
        }
        if collected != payload_len {
            self.niov = start_niov;
            return false;
        }
        self.total_bytes += payload_len;
        self.next_seq = self.next_seq.wrapping_add(payload_len as u32);
        true
    }

    #[allow(clippy::too_many_arguments)]
    fn start(
        &mut self,
        flow_id: usize,
        key: TcpFlowKey,
        flow: Arc<Mutex<EgressTcpFlow>>,
        seg_seq: u32,
        seg_ack: u32,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        skip_total: usize,
        payload_len: usize,
    ) -> bool {
        self.niov = 0;
        self.total_bytes = 0;
        self.next_seq = seg_seq;
        if !self.collect_iovs(bufs, mem, skip_total, payload_len) {
            return false;
        }
        self.flow_id = flow_id;
        self.key = key;
        self.flow = Some(flow);
        self.last_ack = seg_ack;
        true
    }

    fn try_append(
        &mut self,
        bufs: &[DescBuf],
        mem: &GuestMemory,
        skip_total: usize,
        payload_len: usize,
    ) -> bool {
        self.collect_iovs(bufs, mem, skip_total, payload_len)
    }

    fn flush(
        &mut self,
        shared: &EgressShared,
        burst_now: Instant,
        pending_acks: &mut Vec<Arc<Mutex<EgressTcpFlow>>>,
    ) -> bool {
        let Some(flow_arc) = self.flow.take() else {
            return false;
        };
        let total = self.total_bytes;
        let niov = self.niov;
        let flow_id = self.flow_id;
        self.niov = 0;
        self.total_bytes = 0;
        if total == 0 || niov == 0 {
            return false;
        }

        let mut flow = flow_arc.lock().unwrap();
        if flow.fd < 0 || flow.state != EgressTcpState::Established {
            return false;
        }
        flow.last_activity = burst_now;

        let mut written = 0usize;
        let mut arm_write = false;
        let mut abort = false;

        if flow.pending_to_host.is_empty() {
            loop {
                let rc = unsafe { libc::writev(flow.fd, self.iovs.as_ptr(), niov as libc::c_int) };
                if rc >= 0 {
                    written = rc as usize;
                    break;
                }
                let err = std::io::Error::last_os_error();
                if err.kind() == std::io::ErrorKind::Interrupted {
                    continue;
                }
                if err.kind() == std::io::ErrorKind::WouldBlock {
                    flow.host_writable = false;
                    arm_write = true;
                    break;
                }
                abort = true;
                break;
            }
        } else {
            arm_write = true;
        }

        if abort {
            let (k, sn, rn) = (flow.key, flow.snd_nxt, flow.rcv_nxt);
            flow.close_fd();
            drop(flow);
            shared.table.lock().unwrap().remove_tcp(flow_id);
            return shared.send_tcp(k, sn, rn, TCP_RST | TCP_ACK, 0, &[], None, true);
        }

        if written < total {
            let mut skip = written;
            flow.pending_to_host.reserve(total - written);
            for iov in &self.iovs[..niov] {
                if skip >= iov.iov_len {
                    skip -= iov.iov_len;
                    continue;
                }
                let ptr = unsafe { (iov.iov_base as *const u8).add(skip) };
                let len = iov.iov_len - skip;
                skip = 0;
                let slice = unsafe { std::slice::from_raw_parts(ptr, len) };
                flow.pending_to_host.extend(slice);
            }
            flow.host_writable = false;
            arm_write = true;
        }

        flow.rcv_nxt = flow.rcv_nxt.wrapping_add(total as u32);
        flow.bytes_since_ack += total;

        if arm_write && !flow.write_ev_armed && flow.fd >= 0 {
            kq_ctl(
                shared.kq_fd.as_raw_fd(),
                flow.fd,
                libc::EVFILT_WRITE,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_ONESHOT,
                UDATA_TCP_TAG | flow_id,
            );
            flow.write_ev_armed = true;
        }

        if flow.bytes_since_ack >= EGRESS_ACK_COALESCE || flow.rcv_wnd_bytes() == 0 {
            flow.bytes_since_ack = 0;
            flow.last_adv_wnd = flow.rcv_wnd_bytes();
            return shared.send_tcp(
                flow.key,
                flow.snd_nxt,
                flow.rcv_nxt,
                TCP_ACK,
                flow.encoded_rcv_wnd(),
                &[],
                None,
                true,
            );
        }
        if !pending_acks.iter().any(|p| Arc::ptr_eq(p, &flow_arc)) {
            pending_acks.push(flow_arc.clone());
        }
        false
    }
}

/// Dedicated async TX drainer for `eth0` (`vmm-net-egress-tx`):
/// offloads socket setup, coalesced `writev`, and TCP ACK/data pumping off the
/// vCPU thread, using `VRING_USED_F_NO_NOTIFY` / `EVENT_IDX` with 0 idle wakeups/s.
fn run_egress_tx_loop(shared: Arc<EgressShared>) {
    unsafe {
        libc::pthread_set_qos_class_self_np(libc::qos_class_t::QOS_CLASS_USER_INTERACTIVE, 0);
    }
    let mut q_local: Option<VirtQueue> = None;
    let mut desc_buf: Vec<DescBuf> = Vec::with_capacity(64);
    let mut scratch = vec![0u8; 128 * 1024];
    let mut pending_tx = PendingTxBatch::new();
    let mut pending_acks: Vec<Arc<Mutex<EgressTcpFlow>>> = Vec::with_capacity(8);
    let mut used_batch = [(0u16, 0u32); 64];

    loop {
        if shared.shutdown.load(Ordering::Relaxed) {
            return;
        }
        let (mem, irq) = {
            let mut st = shared.tx_state.0.lock().unwrap();
            if let (Some(lq), Some(sq)) = (q_local.as_ref(), st.queue.as_mut()) {
                sq.next_avail = lq.next_avail;
                sq.next_used = lq.next_used;
            }
            st.worker_parked = true;
            shared.tx_worker_parked_fast.store(true, Ordering::SeqCst);
            shared.tx_state.1.notify_all();
            while (shared.paused.load(Ordering::Acquire)
                || (!st.kicked && !shared.tx_kicked_fast.swap(false, Ordering::SeqCst)))
                && !shared.shutdown.load(Ordering::Relaxed)
            {
                if !shared.paused.load(Ordering::Relaxed)
                    && let (Some(mem), Some(q)) = (st.mem.as_ref(), q_local.as_ref())
                    && q.ready
                    && q.has_avail(mem)
                {
                    break;
                }
                st = shared.tx_state.1.wait(st).unwrap();
            }
            if shared.shutdown.load(Ordering::Relaxed) {
                return;
            }
            st.kicked = false;
            shared.tx_kicked_fast.store(false, Ordering::Relaxed);
            st.worker_parked = false;
            shared.tx_worker_parked_fast.store(false, Ordering::Release);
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
        let adaptive_spin = Duration::from_micros(40);

        loop {
            let old_used = q.next_used;
            let mut used_count = 0usize;
            let mut batch_pkts = 0u64;
            let mut batch_bytes = 0u64;
            let mut need_rx_irq = false;
            let mut burst_now: Option<Instant> = None;
            for _ in 0..64 {
                let Some(head) = q.pop_into(&mem, &mut desc_buf) else {
                    break;
                };
                let now = *burst_now.get_or_insert_with(Instant::now);
                let total: usize = desc_buf
                    .iter()
                    .filter(|b| !b.is_write)
                    .map(|b| b.len as usize)
                    .sum();
                if total > VIRTIO_NET_HDR_LEN {
                    batch_pkts += 1;
                    batch_bytes += (total - VIRTIO_NET_HDR_LEN) as u64;
                    need_rx_irq |= shared.handle_tx_chain(
                        &desc_buf,
                        &mem,
                        total,
                        &mut scratch,
                        now,
                        &mut pending_tx,
                        &mut pending_acks,
                    );
                }
                used_batch[used_count] = (head, 0);
                used_count += 1;
            }
            // Flush any coalesced writev BEFORE returning descriptors to the guest
            // so guest buffers stay immutable until writev completes.
            if let Some(now) = burst_now {
                need_rx_irq |= pending_tx.flush(&shared, now, &mut pending_acks);
            }
            if batch_pkts > 0 {
                shared
                    .metrics
                    .tx_packets
                    .fetch_add(batch_pkts, Ordering::Relaxed);
                shared
                    .metrics
                    .tx_bytes
                    .fetch_add(batch_bytes, Ordering::Relaxed);
            }
            // When the TX ring drained dry (< 64 frames), flush any pending
            // coalesced ACKs immediately so short/tail transfers never hit delayed-ACK.
            if used_count < 64 && !pending_acks.is_empty() {
                for flow_arc in pending_acks.drain(..) {
                    let mut flow = flow_arc.lock().unwrap();
                    if flow.fd >= 0 && flow.bytes_since_ack > 0 {
                        flow.bytes_since_ack = 0;
                        flow.last_adv_wnd = flow.rcv_wnd_bytes();
                        need_rx_irq |= shared.send_tcp(
                            flow.key,
                            flow.snd_nxt,
                            flow.rcv_nxt,
                            TCP_ACK,
                            flow.encoded_rcv_wnd(),
                            &[],
                            None,
                            true,
                        );
                    }
                }
            }
            if need_rx_irq {
                shared.rx.lock().unwrap().raise_irq();
            }
            if used_count > 0 {
                q.push_used_batch(&mem, &used_batch[..used_count]);
                if q.guest_wants_irq_since(&mem, old_used) {
                    irq.raise_used_buffer();
                }
                continue;
            }

            // Tight bounded spin checking avail ring directly and amortizing
            // Instant::now() to once every 32 polls (avoiding 2x Instant::now()
            // per spin iteration).
            let spin_start = Instant::now();
            let mut got_work = false;
            let mut spin_i = 0u32;
            loop {
                if q.has_avail(&mem) {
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
                if (spin_i & 31) == 0 && spin_start.elapsed() >= adaptive_spin {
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
            if q.has_avail(&mem) {
                q.set_no_notify(&mem, true);
                continue;
            }
            break;
        }
    }
}

/// Virtio-Net (Device ID 1) outbound egress gateway (`eth0`, zero `vmnet`, zero TCC).
pub struct VirtioNetEgress {
    shared: Arc<EgressShared>,
    io_handle: Option<thread::JoinHandle<()>>,
    tx_handle: Option<thread::JoinHandle<()>>,
}

impl VirtioNetEgress {
    pub fn new(cfg: NetConfig, metrics: Arc<NetMetrics>) -> std::io::Result<Self> {
        let kq_fd = create_wake_queue(EGRESS_WAKE_IDENT)?;
        let host = HostAddrs::new(cfg.refuse_host_addrs);
        if let Some(route) = host.route_fd() {
            kq_ctl(
                kq_fd.as_raw_fd(),
                route,
                libc::EVFILT_READ,
                libc::EV_ADD | libc::EV_ENABLE | libc::EV_CLEAR,
                UDATA_ROUTE_TAG,
            );
        }
        if !host.refuses() {
            eprintln!(
                "[micropod-vmm] egress: --host-reach allow: containers reach every service this Mac serves on its own addresses, \
                 and every network only it reaches (VM bridges, VPNs)"
            );
        }

        let shared = Arc::new(EgressShared {
            cfg,
            host,
            dns: Mutex::new(DnsResolverState::new()),
            kq_fd,
            rx: Mutex::new(RxRingState::new()),
            tx_state: (
                Mutex::new(EgressTxState {
                    queue: None,
                    mem: None,
                    irq: None,
                    kicked: false,
                    worker_parked: true,
                }),
                Condvar::new(),
            ),
            table: Mutex::new(EgressTable::new()),
            next_iss: AtomicU32::new(0x4200_1000),
            guest_tso4: AtomicBool::new(false),
            mrg_rxbuf: AtomicBool::new(false),
            rx_ready_init: AtomicBool::new(false),
            rx_backpressured: AtomicBool::new(false),
            rx_has_overflow: AtomicBool::new(false),
            pump_wake_pending: AtomicBool::new(false),
            pump_ready_pending: AtomicBool::new(false),
            pump_ready_flows: Mutex::new(Vec::with_capacity(64)),
            tx_worker_ready: AtomicBool::new(false),
            tx_worker_parked_fast: AtomicBool::new(true),
            tx_kicked_fast: AtomicBool::new(false),
            io_running: AtomicBool::new(false),
            fast_sweep_needed: AtomicBool::new(false),
            active_flows: AtomicUsize::new(0),
            metrics,
            paused: AtomicBool::new(false),
            shutdown: AtomicBool::new(false),
        });
        Ok(Self {
            shared,
            io_handle: None,
            tx_handle: None,
        })
    }

    fn ensure_io_started(&mut self) {
        if self.io_handle.is_some() {
            return;
        }
        let shared = self.shared.clone();
        let handle = thread::Builder::new()
            .name("vmm-net-egress".into())
            .spawn(move || run_egress_io_loop(shared))
            .expect("spawn vmm-net-egress thread");
        self.io_handle = Some(handle);
    }

    fn ensure_tx_started(&mut self) {
        if self.tx_handle.is_some() {
            return;
        }
        let shared = self.shared.clone();
        let handle = thread::Builder::new()
            .name("vmm-net-egress-tx".into())
            .spawn(move || run_egress_tx_loop(shared))
            .expect("spawn vmm-net-egress-tx thread");
        self.tx_handle = Some(handle);
    }
}

impl FastQueueKick for EgressShared {
    fn try_kick(&self, q_idx: usize) -> bool {
        if q_idx == 0 {
            if !self.rx_ready_init.load(Ordering::Acquire) {
                return false;
            }
            if (self.rx_backpressured.swap(false, Ordering::SeqCst)
                || self.rx_has_overflow.load(Ordering::Acquire))
                && !self.pump_wake_pending.swap(true, Ordering::AcqRel)
            {
                trigger_kq_event(self.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
            }
            return true;
        }
        if q_idx == 1 {
            if !self.tx_worker_ready.load(Ordering::Acquire) {
                return false;
            }
            self.tx_kicked_fast.store(true, Ordering::SeqCst);
            if !self.tx_worker_parked_fast.load(Ordering::SeqCst) {
                return true;
            }
            {
                let mut tx = self.tx_state.0.lock().unwrap();
                tx.kicked = true;
            }
            self.tx_state.1.notify_one();
            return true;
        }
        false
    }
}

impl VirtioBackend for VirtioNetEgress {
    fn device_id(&self) -> u32 {
        1
    }
    fn features(&self) -> u64 {
        VIRTIO_NET_F_CSUM
            | VIRTIO_NET_F_GUEST_CSUM
            | VIRTIO_NET_F_GUEST_TSO4
            | VIRTIO_NET_F_HOST_TSO4
            | VIRTIO_NET_F_MRG_RXBUF
            | VIRTIO_NET_F_MAC
            | VIRTIO_NET_F_STATUS
            | VIRTIO_NET_F_MTU
            | VIRTIO_F_EVENT_IDX
            | VIRTIO_RING_F_INDIRECT_DESC
    }
    fn set_features(&mut self, features: u64) {
        let mrg = (features & VIRTIO_NET_F_MRG_RXBUF) != 0;
        let tso4 = mrg && (features & VIRTIO_NET_F_GUEST_TSO4) != 0;
        self.shared.mrg_rxbuf.store(mrg, Ordering::Relaxed);
        self.shared.guest_tso4.store(tso4, Ordering::Relaxed);
        self.shared.rx.lock().unwrap().mrg_rxbuf = mrg;
    }
    fn num_queues(&self) -> usize {
        2
    }
    fn queue_max_size(&self, q: usize) -> u16 {
        if q == 0 {
            // Double RX ring capacity (matching eth1's 1024) so 60 KiB GUEST_TSO4 +
            // MRG_RXBUF bulk pulls stay out of RX-ring backpressure and MMIO kicks.
            1024
        } else {
            512
        }
    }
    fn read_config(&self, offset: u64, data: &mut [u8]) {
        let mut cfg = [0u8; 12];
        cfg[0..6].copy_from_slice(&self.shared.cfg.guest_mac);
        cfg[6..8].copy_from_slice(&1u16.to_le_bytes());
        cfg[8..10].copy_from_slice(&1u16.to_le_bytes());
        cfg[10..12].copy_from_slice(&self.shared.cfg.mtu.to_le_bytes());
        let start = offset as usize;
        for (i, b) in data.iter_mut().enumerate() {
            *b = cfg.get(start + i).copied().unwrap_or(0);
        }
    }
    fn attach(&mut self, mem: Arc<GuestMemory>, irq: IrqLine) {
        {
            let mut rx = self.shared.rx.lock().unwrap();
            rx.mem = Some(mem.clone());
            rx.irq = Some(irq.clone());
        }
        let mut tx = self.shared.tx_state.0.lock().unwrap();
        tx.mem = Some(mem);
        tx.irq = Some(irq);
    }
    fn queue_ready(&mut self, q_idx: usize, q: &VirtQueue) {
        if q_idx == 0 {
            self.shared.rx.lock().unwrap().rx_queue = Some(q.clone());
            self.shared.rx_ready_init.store(true, Ordering::Release);
            self.ensure_io_started();
            trigger_kq_event(self.shared.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
        } else if q_idx == 1 {
            {
                let mut tx = self.shared.tx_state.0.lock().unwrap();
                tx.queue = Some(q.clone());
                tx.kicked = true;
            }
            self.shared.tx_state.1.notify_one();
            self.ensure_io_started();
            self.ensure_tx_started();
            self.shared.tx_worker_ready.store(true, Ordering::Release);
        }
    }
    fn reset(&mut self) {
        self.shared.tx_worker_ready.store(false, Ordering::Release);
        self.shared.tx_kicked_fast.store(false, Ordering::Release);
        self.shared.paused.store(true, Ordering::Release);
        self.shared.tx_state.1.notify_all();
        {
            let mut tx = self.shared.tx_state.0.lock().unwrap();
            if self.tx_handle.is_some() {
                while !tx.worker_parked {
                    tx = self.shared.tx_state.1.wait(tx).unwrap();
                }
            }
            tx.queue = None;
            tx.kicked = false;
        }
        self.shared.guest_tso4.store(false, Ordering::Relaxed);
        self.shared.mrg_rxbuf.store(false, Ordering::Relaxed);
        let mut rx = self.shared.rx.lock().unwrap();
        rx.rx_queue = None;
        rx.mrg_rxbuf = false;
        rx.overflow_prio.clear();
        rx.overflow_norm.clear();
        drop(rx);
        self.shared.rx_ready_init.store(false, Ordering::Release);
        self.shared.rx_backpressured.store(false, Ordering::Release);
        self.shared.rx_has_overflow.store(false, Ordering::Release);
        self.shared
            .pump_wake_pending
            .store(false, Ordering::Release);
        self.shared
            .pump_ready_pending
            .store(false, Ordering::Release);
        self.shared.pump_ready_flows.lock().unwrap().clear();
        self.shared.paused.store(false, Ordering::Release);
    }
    fn snapshot_pause(&mut self, queues: &mut [VirtQueue], mem: &GuestMemory) -> Vec<u8> {
        self.shared.paused.store(true, Ordering::Release);
        self.shared.tx_state.1.notify_all();
        {
            let mut tx = self.shared.tx_state.0.lock().unwrap();
            if self.tx_handle.is_some() {
                while !tx.worker_parked {
                    tx = self.shared.tx_state.1.wait(tx).unwrap();
                }
            }
            if let Some(ref txq) = tx.queue {
                queues[1].next_avail = txq.next_avail;
                queues[1].next_used = txq.next_used;
                if queues[1].ready {
                    queues[1].set_no_notify(mem, false);
                }
            }
        }
        let rx = self.shared.rx.lock().unwrap();
        if let Some(ref rxq) = rx.rx_queue {
            queues[0].next_avail = rxq.next_avail;
            queues[0].next_used = rxq.next_used;
        }
        Vec::new()
    }
    fn snapshot_resume(&mut self) {
        self.shared.paused.store(false, Ordering::Release);
        {
            let mut tx = self.shared.tx_state.0.lock().unwrap();
            tx.kicked = true;
            self.shared.tx_state.1.notify_all();
        }
        trigger_kq_event(self.shared.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
    }
    fn snapshot_restore(&mut self, _blob: &[u8], queues: &[VirtQueue]) {
        // Re-read host /etc/resolv.conf immediately so forks restored on a new Wi-Fi/VPN work.
        self.shared.dns.lock().unwrap().force_refresh();
        // And this Mac's addresses, which a restore on another network changes.
        self.shared.host.refresh();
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
    fn fast_kick(&self) -> Option<Arc<dyn FastQueueKick>> {
        Some(self.shared.clone())
    }
    fn handle_queue(&mut self, q_idx: usize, queues: &mut [VirtQueue], _mem: &GuestMemory) -> bool {
        if q_idx == 0 {
            if !self.shared.rx_ready_init.load(Ordering::Acquire) {
                let mut rx = self.shared.rx.lock().unwrap();
                rx.rx_queue = Some(queues[0].clone());
                self.shared.rx_ready_init.store(true, Ordering::Release);
            }
            // Offload RX refill pumping & overflow draining to `vmm-net-egress`
            // so the guest vCPU MMIO exit never locks `rx` or runs `memmove` inline.
            if (self.shared.rx_backpressured.swap(false, Ordering::SeqCst)
                || self.shared.rx_has_overflow.load(Ordering::Acquire))
                && !self.shared.pump_wake_pending.swap(true, Ordering::AcqRel)
            {
                trigger_kq_event(self.shared.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
            }
            return false;
        }
        if q_idx == 1 {
            let should_notify = {
                let mut tx = self.shared.tx_state.0.lock().unwrap();
                if tx.queue.is_none() {
                    tx.queue = Some(queues[1].clone());
                }
                tx.kicked = true;
                tx.worker_parked
            };
            if should_notify {
                self.shared.tx_state.1.notify_one();
            }
            self.ensure_io_started();
            self.ensure_tx_started();
            self.shared.tx_worker_ready.store(true, Ordering::Release);
            return false;
        }
        false
    }
}

impl Drop for VirtioNetEgress {
    fn drop(&mut self) {
        self.shared.shutdown.store(true, Ordering::SeqCst);
        trigger_kq_event(self.shared.kq_fd.as_raw_fd(), EGRESS_WAKE_IDENT);
        {
            let _tx = self
                .shared
                .tx_state
                .0
                .lock()
                .unwrap_or_else(|poison| poison.into_inner());
            self.shared.tx_state.1.notify_all();
        }
        if let Some(h) = self.tx_handle.take() {
            let _ = h.join();
        }
        if let Some(h) = self.io_handle.take() {
            let _ = h.join();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn egress_retirement_wake_notifies_its_kqueue() {
        let kq = create_wake_queue(EGRESS_WAKE_IDENT).unwrap();
        trigger_kq_event(kq.as_raw_fd(), EGRESS_WAKE_IDENT);
        let mut event: libc::kevent = unsafe { std::mem::zeroed() };
        let timeout = libc::timespec {
            tv_sec: 0,
            tv_nsec: 0,
        };
        let ready =
            unsafe { libc::kevent(kq.as_raw_fd(), std::ptr::null(), 0, &mut event, 1, &timeout) };
        assert_eq!(ready, 1);
        let identifier = event.ident;
        assert_eq!(identifier, EGRESS_WAKE_IDENT);
        assert_eq!(event.filter, libc::EVFILT_USER);
    }

    #[test]
    fn egress_blocks_loopback_and_link_local() {
        assert!(is_blocked_egress_ip(Ipv4Addr::new(127, 0, 0, 1)));
        assert!(is_blocked_egress_ip(Ipv4Addr::new(127, 1, 2, 3)));
        assert!(is_blocked_egress_ip(Ipv4Addr::new(0, 0, 0, 0)));
        assert!(is_blocked_egress_ip(Ipv4Addr::new(169, 254, 169, 254)));
        assert!(is_blocked_egress_ip(Ipv4Addr::new(224, 0, 0, 1)));
        assert!(is_blocked_egress_ip(Ipv4Addr::new(255, 255, 255, 255)));
        assert!(!is_blocked_egress_ip(Ipv4Addr::new(1, 1, 1, 1)));
        assert!(!is_blocked_egress_ip(Ipv4Addr::new(8, 8, 8, 8)));
        assert!(!is_blocked_egress_ip(Ipv4Addr::new(192, 168, 1, 1)));
    }

    #[test]
    fn egress_allowlists_explicit_host_loopback_ports_only() {
        let dns = Ipv4Addr::new(1, 1, 1, 1);
        let host = HostAddrs::with_addrs(true, vec![Ipv4Addr::LOCALHOST], None);
        let default_cfg = NetConfig::primary_egress();
        assert_eq!(
            resolve_egress_tcp_target(&default_cfg, default_cfg.host_ip, 53, dns, &host),
            Ok(EgressTarget::Dns(dns))
        );
        assert_eq!(
            resolve_egress_tcp_target(&default_cfg, default_cfg.host_ip, 7677, dns, &host),
            Err(EgressRefusal::Host(HostRefusal::GatewayPort))
        );

        let allowed = default_cfg.with_host_loopback_ports(vec![7677]);
        assert_eq!(
            resolve_egress_tcp_target(&allowed, allowed.host_ip, 7677, dns, &host),
            Ok(EgressTarget::HostPort)
        );
        assert_eq!(EgressTarget::HostPort.ip(), Ipv4Addr::LOCALHOST);
        assert_eq!(
            resolve_egress_tcp_target(&allowed, allowed.host_ip, 22, dns, &host),
            Err(EgressRefusal::Host(HostRefusal::GatewayPort))
        );
        assert_eq!(
            resolve_egress_tcp_target(&allowed, Ipv4Addr::LOCALHOST, 7677, dns, &host),
            Err(EgressRefusal::Blocked)
        );
        // Host ports are TCP: a datagram to one is refused like any gateway port.
        assert_eq!(
            resolve_egress_udp_target(&allowed, allowed.host_ip, 7677, dns, &host),
            Err(EgressRefusal::Host(HostRefusal::GatewayPort))
        );
        assert_eq!(
            resolve_egress_udp_target(&allowed, allowed.host_ip, 53, dns, &host),
            Ok(EgressTarget::Dns(dns))
        );
    }

    /// Every address of this Mac is refused for TCP and UDP; the rest of the
    /// LAN and the internet are not; `--host-reach allow` refuses none.
    #[test]
    fn egress_refuses_this_macs_own_addresses_only() {
        let dns = Ipv4Addr::new(1, 1, 1, 1);
        let en0 = Ipv4Addr::new(192, 168, 0, 66);
        let bridge = Ipv4Addr::new(192, 168, 139, 3);
        let cfg = NetConfig::primary_egress();
        let host = HostAddrs::with_addrs(
            true,
            vec![en0, bridge, Ipv4Addr::new(192, 168, 0, 255)],
            None,
        );
        for ip in [en0, bridge, Ipv4Addr::new(192, 168, 0, 255)] {
            for port in [5560, 22, 80, 7677] {
                assert_eq!(
                    resolve_egress_tcp_target(&cfg, ip, port, dns, &host),
                    Err(EgressRefusal::Host(HostRefusal::HostAddress)),
                    "tcp {ip}:{port}"
                );
                assert_eq!(
                    resolve_egress_udp_target(&cfg, ip, port, dns, &host),
                    Err(EgressRefusal::Host(HostRefusal::HostAddress)),
                    "udp {ip}:{port}"
                );
            }
        }
        for ip in [
            Ipv4Addr::new(192, 168, 0, 1),
            Ipv4Addr::new(10, 0, 0, 5),
            Ipv4Addr::new(1, 1, 1, 1),
        ] {
            assert_eq!(
                resolve_egress_tcp_target(&cfg, ip, 443, dns, &host),
                Ok(EgressTarget::Remote(ip))
            );
        }
        let open = HostAddrs::with_addrs(false, vec![en0], None);
        let old = cfg.clone().with_host_reach_allowed(true);
        assert!(!old.refuse_host_addrs && cfg.refuse_host_addrs);
        assert_eq!(
            resolve_egress_tcp_target(&old, en0, 5560, dns, &open),
            Ok(EgressTarget::Remote(en0))
        );
    }

    #[test]
    fn local_dns_resolves_host_micropod_internal_only() {
        fn make_query(labels: &[&[u8]], qtype: u16) -> Vec<u8> {
            let mut q = vec![
                0x12, 0x34, // ID
                0x01, 0x00, // RD=1 standard query
                0x00, 0x01, // QDCOUNT=1
                0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
            ];
            for lbl in labels {
                q.push(lbl.len() as u8);
                q.extend_from_slice(lbl);
            }
            q.push(0);
            q.extend_from_slice(&qtype.to_be_bytes());
            q.extend_from_slice(&1u16.to_be_bytes()); // IN
            q
        }

        let host_ip = Ipv4Addr::new(10, 42, 0, 1);

        let mut answer = [0xff; HOST_DNS_REPLY_LEN];
        // Case-insensitive A lookup returns authoritative 10.42.0.1.
        let q_a = make_query(&[b"Host", b"Micropod", b"INTERNAL"], 1);
        let r_a = try_local_host_dns_reply(&q_a, host_ip, &mut answer).expect("A answer");
        assert_eq!(&r_a[0..2], &[0x12, 0x34]);
        assert_eq!(&r_a[12..q_a.len()], &q_a[12..]);
        assert_eq!(u16::from_be_bytes([r_a[6], r_a[7]]), 1); // ANCOUNT=1
        assert_eq!(&r_a[r_a.len() - 4..], &[10, 42, 0, 1]);

        // AAAA lookup returns authoritative NOERROR NODATA (ANCOUNT=0).
        let q_aaaa = make_query(&[b"host", b"micropod", b"internal"], 28);
        let r_aaaa =
            try_local_host_dns_reply(&q_aaaa, host_ip, &mut answer).expect("AAAA NODATA");
        assert_eq!(u16::from_be_bytes([r_aaaa[2], r_aaaa[3]]) & 0x000F, 0); // NOERROR
        assert_eq!(u16::from_be_bytes([r_aaaa[6], r_aaaa[7]]), 0); // ANCOUNT=0

        assert_eq!(r_aaaa.len(), q_aaaa.len());
        assert_eq!(&r_aaaa[6..12], &[0; 6]);

        // Additional records do not change the question or leak into the reply.
        let mut edns = q_a.clone();
        edns[11] = 1;
        edns.extend_from_slice(&[0, 0, 41, 4, 208, 0, 0, 0, 0, 0, 0]);
        let reply = try_local_host_dns_reply(&edns, host_ip, &mut answer).unwrap();
        assert_eq!(reply.len(), q_a.len() + 16);
        assert_eq!(&reply[6..12], &[0, 1, 0, 0, 0, 0]);

        // Unrelated domain forwards upstream (None).
        let q_other = make_query(&[b"example", b"com"], 1);
        assert!(try_local_host_dns_reply(&q_other, host_ip, &mut answer).is_none());
        let dotted = make_query(&[b"host.micropod", b"internal"], 1);
        assert!(try_local_host_dns_reply(&dotted, host_ip, &mut answer).is_none());
        let suffix = make_query(&[b"host", b"micropod", b"internal", b"org"], 1);
        assert!(try_local_host_dns_reply(&suffix, host_ip, &mut answer).is_none());

        // Truncated or malformed packets never panic and return None.
        assert!(try_local_host_dns_reply(&[0u8; 4], host_ip, &mut answer).is_none());
        for end in 0..q_a.len() {
            assert!(try_local_host_dns_reply(&q_a[..end], host_ip, &mut answer).is_none());
        }
    }

    // ---- through the TX path, with real host sockets ----

    const GUEST: Ipv4Addr = Ipv4Addr::new(10, 42, 0, 2);

    /// One guest IPv4 frame (virtio-net header, Ethernet, IPv4, `l4`).
    fn guest_frame(ethertype: u16, proto: u8, dst: Ipv4Addr, l4: &[u8]) -> Vec<u8> {
        let cfg = NetConfig::primary_egress();
        let mut f = vec![0u8; VIRTIO_NET_HDR_LEN];
        f.extend_from_slice(&cfg.host_mac);
        f.extend_from_slice(&cfg.guest_mac);
        f.extend_from_slice(&ethertype.to_be_bytes());
        let mut ip = [0u8; 20];
        ip[0] = 0x45;
        ip[2..4].copy_from_slice(&((20 + l4.len()) as u16).to_be_bytes());
        ip[8] = 64;
        ip[9] = proto;
        ip[12..16].copy_from_slice(&GUEST.octets());
        ip[16..20].copy_from_slice(&dst.octets());
        f.extend_from_slice(&ip);
        f.extend_from_slice(l4);
        f
    }

    fn syn(dst: Ipv4Addr, sport: u16, dport: u16) -> Vec<u8> {
        let mut tcp = [0u8; 20];
        tcp[0..2].copy_from_slice(&sport.to_be_bytes());
        tcp[2..4].copy_from_slice(&dport.to_be_bytes());
        tcp[4..8].copy_from_slice(&1000u32.to_be_bytes());
        tcp[12] = 5 << 4;
        tcp[13] = TCP_SYN;
        tcp[14..16].copy_from_slice(&65535u16.to_be_bytes());
        guest_frame(0x0800, 6, dst, &tcp)
    }

    fn datagram(dst: Ipv4Addr, sport: u16, dport: u16, payload: &[u8]) -> Vec<u8> {
        let mut udp = vec![0u8; 8];
        udp[0..2].copy_from_slice(&sport.to_be_bytes());
        udp[2..4].copy_from_slice(&dport.to_be_bytes());
        udp[4..6].copy_from_slice(&((8 + payload.len()) as u16).to_be_bytes());
        udp.extend_from_slice(payload);
        guest_frame(0x0800, 17, dst, &udp)
    }

    #[test]
    fn tx_datagrams_reuse_the_header_or_scratch_across_descriptor_splits() {
        let base = 0x4000_0000u64;
        let mut backing = vec![0u8; 4096];
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), base, backing.len()) };
        let desc = |start: usize, end: usize| DescBuf {
            addr: base + start as u64,
            len: (end - start) as u32,
            is_write: false,
        };
        let start = VIRTIO_NET_HDR_LEN + 34;
        for size in [0, 32, 128 - start - 8, 129 - start - 8, 1472] {
            let data: Vec<u8> = (0..size).map(|i| i as u8).collect();
            let mut frame = datagram(GUEST, 41000, 53, &data);
            let end = frame.len();
            frame.extend_from_slice(&[0xab; 12]); // Ethernet padding
            mem.write_slice(base, frame.len())
                .unwrap()
                .copy_from_slice(&frame);
            let split = 131.min(end);
            let bufs = [
                desc(0, start + 3),
                DescBuf {
                    is_write: true,
                    ..desc(0, 12)
                },
                desc(start + 3, split),
                desc(split, frame.len()),
            ];
            let mut hdr = [0u8; 128];
            let n = hdr.len().min(frame.len());
            copy_tx_bytes(&bufs, &mem, 0, &mut hdr[..n]).unwrap();
            let eth = &hdr[VIRTIO_NET_HDR_LEN..n];
            let mut scratch = [0xcd; 2048];
            let packet = tx_datagram(&bufs, &mem, eth, 34, end - start, &mut scratch).unwrap();
            assert_eq!(packet, &frame[start..end]);
            if end <= n {
                assert_eq!(packet.as_ptr(), eth[34..].as_ptr());
                assert_eq!(scratch, [0xcd; 2048]);
            } else {
                assert!(tx_datagram(&bufs, &mem, eth, 34, end - start, &mut []).is_none());
                let short = [desc(0, end - 1)];
                assert!(tx_datagram(&short, &mem, eth, 34, end - start, &mut scratch).is_none());
                let hole = [desc(0, n), desc(4096, 4097), desc(n, end)];
                assert!(tx_datagram(&hole, &mem, eth, 34, end - start, &mut scratch).is_none());
            }
        }
    }

    #[test]
    fn non_dns_syn_skips_resolver_refresh_and_udp_respects_ip_length() {
        let cfg = NetConfig::primary_egress();
        let gateway = cfg.host_ip;
        let mut tx = Tx::new(cfg);
        let expired = Instant::now() - Duration::from_secs(3);
        {
            let mut dns = tx.egress.shared.dns.lock().unwrap();
            dns.env_override = false;
            dns.last_check = expired;
        }
        tx.send(&syn(gateway, 40001, 47123));
        assert_eq!(tx.egress.shared.dns.lock().unwrap().last_check, expired);
        assert_eq!(tx.refused(), (0, 1, 0));

        // Only the well-formed UDP packet should reach the gateway policy.
        let mut frame = datagram(gateway, 40002, 47123, b"one");
        tx.send(&frame[..frame.len() - 1]);
        let len = VIRTIO_NET_HDR_LEN + 34 + 4;
        for invalid in [0u16, 7, 12] {
            frame[len..len + 2].copy_from_slice(&invalid.to_be_bytes());
            frame.push(0);
            tx.send(&frame);
        }
        assert_eq!(tx.refused(), (0, 1, 0));
        frame[len..len + 2].copy_from_slice(&11u16.to_be_bytes());
        tx.send(&frame);
        assert_eq!(tx.refused(), (0, 2, 0));
        assert!(tx.no_flows());
    }

    struct Tx {
        egress: VirtioNetEgress,
        backing: Vec<u8>,
        scratch: Vec<u8>,
    }

    impl Tx {
        fn new(cfg: NetConfig) -> Self {
            Self {
                egress: VirtioNetEgress::new(cfg, Arc::new(NetMetrics::default())).unwrap(),
                backing: vec![0u8; 4096],
                scratch: vec![0u8; 4096],
            }
        }

        /// Hand `frame` to the TX path as the guest driver would.
        fn send(&mut self, frame: &[u8]) -> bool {
            let ram_base = 0x4000_0000u64;
            let mem = unsafe {
                GuestMemory::new(self.backing.as_mut_ptr(), ram_base, self.backing.len())
            };
            mem.write_slice(ram_base, frame.len())
                .unwrap()
                .copy_from_slice(frame);
            let bufs = [DescBuf {
                addr: ram_base,
                len: frame.len() as u32,
                is_write: false,
            }];
            let now = Instant::now();
            let mut pending_tx = PendingTxBatch::new();
            let mut pending_acks = Vec::new();
            let mut need_irq = self.egress.shared.handle_tx_chain(
                &bufs,
                &mem,
                frame.len(),
                &mut self.scratch,
                now,
                &mut pending_tx,
                &mut pending_acks,
            );
            need_irq |= pending_tx.flush(&self.egress.shared, now, &mut pending_acks);
            for flow_arc in pending_acks.drain(..) {
                let mut flow = flow_arc.lock().unwrap();
                if flow.fd >= 0 && flow.bytes_since_ack > 0 {
                    flow.bytes_since_ack = 0;
                    flow.last_adv_wnd = flow.rcv_wnd_bytes();
                    need_irq |= self.egress.shared.send_tcp(
                        flow.key,
                        flow.snd_nxt,
                        flow.rcv_nxt,
                        TCP_ACK,
                        flow.encoded_rcv_wnd(),
                        &[],
                        None,
                        true,
                    );
                }
            }
            need_irq
        }

        /// (source IP, TCP flags) of every frame queued for the guest.
        fn to_guest(&self) -> Vec<(Ipv4Addr, u8)> {
            let mut rx = self.egress.shared.rx.lock().unwrap();
            let rx = &mut *rx;
            rx.overflow_prio
                .drain(..)
                .chain(rx.overflow_norm.drain(..))
                .map(|f| {
                    let d = &f.data;
                    (Ipv4Addr::new(d[26], d[27], d[28], d[29]), d[47])
                })
                .collect()
        }

        /// (the Mac's addresses, gateway ports, networks only it reaches).
        fn refused(&self) -> (u64, u64, u64) {
            let m = &self.egress.shared.metrics;
            (
                m.egress_host_refused.load(Ordering::Relaxed),
                m.egress_gateway_refused.load(Ordering::Relaxed),
                m.egress_host_network_refused.load(Ordering::Relaxed),
            )
        }

        /// Whether egress holds no TCP, UDP or ICMP flow (no socket made).
        fn no_flows(&self) -> bool {
            let t = self.egress.shared.table.lock().unwrap();
            t.tcp_by_id.is_empty() && t.udp_by_id.is_empty() && t.icmp_by_id.is_empty()
        }
    }

    fn listener() -> (std::net::TcpListener, u16) {
        let ln = std::net::TcpListener::bind("0.0.0.0:0").unwrap();
        ln.set_nonblocking(true).unwrap();
        let port = ln.local_addr().unwrap().port();
        (ln, port)
    }

    /// A connection `ln` accepted within `wait`, and what it read.
    /// How long a check that a connection DOES arrive waits: a failure
    /// bound, ended by the accept. Checks that none arrives pass their own
    /// short wait.
    const ARRIVES_WITHIN: Duration = Duration::from_secs(30);

    fn accepted(ln: &std::net::TcpListener, wait: Duration) -> Option<Vec<u8>> {
        let deadline = Instant::now() + wait;
        loop {
            match ln.accept() {
                Ok((mut s, _)) => {
                    use std::io::Read;
                    s.set_nonblocking(false).unwrap();
                    s.set_read_timeout(Some(Duration::from_millis(300)))
                        .unwrap();
                    let mut buf = Vec::new();
                    let _ = s.read_to_end(&mut buf);
                    return Some(buf);
                }
                Err(_) if Instant::now() < deadline => thread::sleep(Duration::from_millis(10)),
                Err(_) => return None,
            }
        }
    }

    /// A guest SYN to one of this Mac's own addresses is answered with a
    /// reset and never connected; the gateway still forwards its allowlisted
    /// port to host loopback and refuses the others.
    #[test]
    fn egress_resets_a_syn_to_this_mac_and_forwards_only_the_gateways_host_ports() {
        let Some(local) = crate::host_addrs::tests::a_local_address() else {
            eprintln!("no non-loopback IPv4 address on this host: skipped");
            return;
        };
        let (svc, svc_port) = listener();
        let allowed = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        allowed.set_nonblocking(true).unwrap();
        let allowed_port = allowed.local_addr().unwrap().port();
        let cfg = NetConfig::primary_egress().with_host_loopback_ports(vec![allowed_port]);
        let gateway = cfg.host_ip;
        let mut tx = Tx::new(cfg);
        assert!(
            tx.egress.shared.host.is_host(local),
            "{local} in the start snapshot"
        );

        tx.send(&syn(local, 40001, svc_port));
        assert_eq!(tx.to_guest(), vec![(local, TCP_RST | TCP_ACK)]);
        assert!(
            accepted(&svc, Duration::from_millis(200)).is_none(),
            "the Mac's service saw a connection"
        );
        assert_eq!(tx.refused(), (1, 0, 0));

        tx.send(&syn(gateway, 40002, svc_port));
        assert_eq!(tx.to_guest(), vec![(gateway, TCP_RST | TCP_ACK)]);
        assert!(accepted(&svc, Duration::from_millis(200)).is_none());
        assert_eq!(tx.refused(), (1, 1, 0));

        tx.send(&syn(gateway, 40003, allowed_port));
        assert!(
            accepted(&allowed, ARRIVES_WITHIN).is_some(),
            "the allowlisted host port"
        );
        assert_eq!(tx.refused(), (1, 1, 0));
    }

    /// An address the snapshot does not have yet (one added to an interface
    /// after the last refresh) is caught by the socket check: the guest gets a
    /// reset, no byte reaches the service, and the snapshot learns it.
    #[test]
    fn egress_refuses_an_address_added_after_the_snapshot() {
        let Some(local) = crate::host_addrs::tests::a_local_address() else {
            eprintln!("no non-loopback IPv4 address on this host: skipped");
            return;
        };
        let (svc, svc_port) = listener();
        let udp = std::net::UdpSocket::bind("0.0.0.0:0").unwrap();
        udp.set_read_timeout(Some(Duration::from_millis(200)))
            .unwrap();
        let udp_port = udp.local_addr().unwrap().port();
        let mut tx = Tx::new(NetConfig::primary_egress());
        tx.egress.shared.host.replace(vec![]);
        assert!(!tx.egress.shared.host.is_host(local));

        tx.send(&syn(local, 40011, svc_port));
        assert_eq!(tx.to_guest(), vec![(local, TCP_RST | TCP_ACK)]);
        if let Some(read) = accepted(&svc, Duration::from_millis(300)) {
            assert!(read.is_empty(), "the service read {read:?}");
        }
        assert_eq!(tx.refused(), (1, 0, 0));
        assert!(
            tx.egress.shared.host.is_host(local),
            "the check refreshed the snapshot"
        );

        tx.egress.shared.host.replace(vec![]);
        tx.send(&datagram(local, 40012, udp_port, b"nonce"));
        let mut buf = [0u8; 64];
        assert!(
            udp.recv(&mut buf).is_err(),
            "a datagram reached the Mac's UDP service"
        );
        assert_eq!(tx.refused(), (2, 0, 0));
        // And with the snapshot current, refused before any socket is made.
        tx.send(&datagram(local, 40013, udp_port, b"nonce"));
        assert!(udp.recv(&mut buf).is_err());
        assert_eq!(tx.refused(), (3, 0, 0));
    }

    fn echo(dst: Ipv4Addr, id: u16) -> Vec<u8> {
        let mut icmp = vec![8u8, 0, 0, 0, (id >> 8) as u8, id as u8, 0, 1];
        icmp.extend_from_slice(b"nonce");
        let csum = internet_checksum(0, &icmp);
        icmp[2..4].copy_from_slice(&csum.to_be_bytes());
        guest_frame(0x0800, 1, dst, &icmp)
    }

    /// A network only this Mac reaches (a vmnet bridge with other VMs on
    /// it): a SYN to an address there that is not the Mac's own is answered
    /// with a reset before any socket is connected, and a datagram or a ping
    /// is not sent.
    #[test]
    fn egress_resets_a_syn_to_a_network_only_this_mac_reaches() {
        let Some((ifname, dst)) = crate::host_addrs::tests::an_address_on_a_host_only_network()
        else {
            eprintln!("no interface other than the default route's with a subnet: skipped");
            return;
        };
        let mut tx = Tx::new(NetConfig::primary_egress());
        tx.send(&syn(dst, 40041, 47123));
        assert_eq!(
            tx.to_guest(),
            vec![(dst, TCP_RST | TCP_ACK)],
            "a SYN to {dst} on {ifname}"
        );
        assert!(
            tx.egress.shared.table.lock().unwrap().tcp_by_id.is_empty(),
            "a socket was connected to {dst} on {ifname}"
        );
        assert_eq!(
            tx.egress.shared.host.kept_route_verdict(dst),
            Some(Some(HostRefusal::HostNetwork)),
            "the route probe refused it before a SYN was sent"
        );
        tx.send(&datagram(dst, 40042, 47123, b"nonce"));
        assert!(
            tx.egress.shared.table.lock().unwrap().udp_by_id.is_empty(),
            "a datagram was sent to {dst} on {ifname}"
        );
        tx.send(&echo(dst, 7));
        assert!(tx.no_flows(), "a ping was sent to {dst} on {ifname}");
        assert_eq!(tx.refused(), (0, 0, 3));
    }

    /// The same through the TX path on any Mac with a default route: with
    /// the snapshot's LAN named as another interface, TEST-NET-1 (whose
    /// route is the default route's) is a network only this Mac reaches. TCP
    /// is refused by the route probe before its SYN, UDP and ICMP on their
    /// own socket's source before their first datagram. With the LAN right
    /// again, the same SYN is connected.
    #[test]
    fn egress_refuses_every_protocol_whose_route_leaves_by_another_interface() {
        let mut tx = Tx::new(NetConfig::primary_egress());
        let host = &tx.egress.shared.host;
        let Some(lan) = host.lan() else {
            eprintln!("no IPv4 default route: skipped");
            return;
        };
        let mut snap = crate::host_addrs::tests::snapshot_of(host);
        snap.lan = Some("none0".into());
        host.replace_snapshot(snap.clone());
        let dst = Ipv4Addr::new(192, 0, 2, 1);
        tx.send(&syn(dst, 40051, 9));
        assert_eq!(tx.to_guest(), vec![(dst, TCP_RST | TCP_ACK)]);
        assert_eq!(
            tx.egress.shared.host.kept_route_verdict(dst),
            Some(Some(HostRefusal::HostNetwork)),
            "the route probe refused it before a SYN was sent"
        );
        tx.send(&datagram(dst, 40052, 9, b"nonce"));
        tx.send(&echo(dst, 8));
        assert!(tx.no_flows(), "a socket to {dst} carries traffic");
        assert_eq!(tx.refused(), (0, 0, 3));

        snap.lan = Some(lan);
        tx.egress.shared.host.replace_snapshot(snap);
        tx.send(&syn(dst, 40053, 9));
        assert!(
            !tx.egress.shared.table.lock().unwrap().tcp_by_id.is_empty(),
            "the LAN's route is connected"
        );
        assert_eq!(tx.egress.shared.host.kept_route_verdict(dst), Some(None));
        assert_eq!(tx.refused(), (0, 0, 3));
    }

    /// `--host-reach allow` is the old behaviour: the guest connects to the
    /// Mac's own address.
    #[test]
    fn egress_with_host_reach_allowed_connects_to_this_mac() {
        let Some(local) = crate::host_addrs::tests::a_local_address() else {
            eprintln!("no non-loopback IPv4 address on this host: skipped");
            return;
        };
        let (svc, svc_port) = listener();
        let mut tx = Tx::new(NetConfig::primary_egress().with_host_reach_allowed(true));
        tx.send(&syn(local, 40021, svc_port));
        assert!(accepted(&svc, ARRIVES_WITHIN).is_some());
        assert_eq!(tx.refused(), (0, 0, 0));
    }

    /// Egress forwards IPv4 only: an IPv6 frame (to any of the Mac's IPv6
    /// addresses, or anywhere) is dropped without a reply or a socket.
    #[test]
    fn egress_forwards_no_ipv6() {
        let ln = std::net::TcpListener::bind("[::]:0");
        let Ok(ln) = ln else {
            return;
        };
        ln.set_nonblocking(true).unwrap();
        let port = ln.local_addr().unwrap().port();
        let mut tx = Tx::new(NetConfig::primary_egress());
        // An Ethernet frame of type IPv6; the payload is irrelevant.
        let mut frame = syn(Ipv4Addr::LOCALHOST, 40031, port);
        let eth_type = VIRTIO_NET_HDR_LEN + 12;
        frame[eth_type..eth_type + 2].copy_from_slice(&0x86ddu16.to_be_bytes());
        assert!(!tx.send(&frame));
        assert!(tx.to_guest().is_empty());
        assert!(accepted(&ln, Duration::from_millis(200)).is_none());
    }

    /// The host check's lookups cost a small fraction of a route probe
    /// measured beside them in the same process: the snapshot lookup every
    /// connection pays and a kept route verdict are memory reads, while a
    /// probe is a new socket's connect(2) and getsockname(2). A load that
    /// slows one slows the other, so the ratio holds where an absolute
    /// budget did not (a probe took 202 µs against 200 µs on a loaded CI
    /// Mac); each cost is the cheapest of five interleaved rounds, and the
    /// ratios seen are over 100. The absolute costs are
    /// `egress_host_check_costs_well_under_a_microsecond_per_lookup`, run
    /// on request.
    #[test]
    fn egress_host_check_lookups_cost_a_fraction_of_a_route_probe() {
        let host = HostAddrs::new(true);
        let cfg = NetConfig::primary_egress();
        let dns = Ipv4Addr::new(1, 1, 1, 1);
        let (n, probes) = (20_000u32, 500u32);
        let (mut lookup, mut probe, mut kept) = (Duration::MAX, Duration::MAX, Duration::MAX);
        for _ in 0..5 {
            let t = Instant::now();
            let mut remote = 0u32;
            for i in 0..n {
                let ip = Ipv4Addr::from(0x0808_0000u32 | (i & 0xffff));
                if let Ok(EgressTarget::Remote(_)) =
                    resolve_egress_tcp_target(&cfg, ip, 443, dns, &host)
                {
                    remote += 1;
                }
            }
            lookup = lookup.min(t.elapsed() / n);
            assert_eq!(remote, n);
            let t = Instant::now();
            for i in 0..probes {
                host.forget_routes();
                let ip = Ipv4Addr::from(0xc000_0200u32 | (i & 0xff));
                std::hint::black_box(host.route_refusal(ip, 443));
            }
            probe = probe.min(t.elapsed() / probes);
            // Every destination's verdict kept before the kept round.
            for i in 0..=0xffu32 {
                host.route_refusal(Ipv4Addr::from(0xc000_0200u32 | i), 443);
            }
            let t = Instant::now();
            for i in 0..n {
                let ip = Ipv4Addr::from(0xc000_0200u32 | (i & 0xff));
                std::hint::black_box(host.route_refusal(ip, 443));
            }
            kept = kept.min(t.elapsed() / n);
        }
        eprintln!(
            "host check, cheapest of five rounds: {lookup:?} per snapshot lookup, {kept:?} per kept route \
             verdict, {probe:?} per route probe"
        );
        assert!(lookup * 10 < probe, "lookup {lookup:?}, probe {probe:?}");
        assert!(kept * 10 < probe, "kept verdict {kept:?}, probe {probe:?}");
    }

    /// What the check costs a new connection: the snapshot lookup, the
    /// socket check's one getsockname(2), and a TCP connection's route probe
    /// (a connect(2) and a getsockname(2) on the probe socket). Printed and
    /// held to loose absolute budgets, which only a quiet Mac can be held
    /// to, so it is not run by default:
    /// `cargo test -p vmm-net --release egress_host_check_costs -- --ignored --nocapture`.
    #[test]
    #[ignore]
    fn egress_host_check_costs_well_under_a_microsecond_per_lookup() {
        let host = HostAddrs::new(true);
        let cfg = NetConfig::primary_egress();
        let dns = Ipv4Addr::new(1, 1, 1, 1);
        let n = 200_000u32;
        let t0 = Instant::now();
        let mut remote = 0u32;
        for i in 0..n {
            let ip = Ipv4Addr::from(0x0808_0000u32 | (i & 0xffff));
            if let Ok(EgressTarget::Remote(_)) =
                resolve_egress_tcp_target(&cfg, ip, 443, dns, &host)
            {
                remote += 1;
            }
        }
        let per_lookup = t0.elapsed() / n;
        assert_eq!(remote, n);
        let u = std::net::UdpSocket::bind("0.0.0.0:0").unwrap();
        let _ = u.connect("192.0.2.1:9");
        let m = 50_000u32;
        let t1 = Instant::now();
        for _ in 0..m {
            std::hint::black_box(host.socket_refusal(u.as_raw_fd(), Ipv4Addr::new(192, 0, 2, 1)));
        }
        let per_getsockname = t1.elapsed() / m;
        let probes = 5_000u32;
        let t3 = Instant::now();
        for i in 0..probes {
            host.forget_routes();
            let ip = Ipv4Addr::from(0xc000_0200u32 | (i & 0xff));
            std::hint::black_box(host.route_refusal(ip, 443));
        }
        let per_probe = t3.elapsed() / probes;
        let t4 = Instant::now();
        for i in 0..m {
            let ip = Ipv4Addr::from(0xc000_0200u32 | (i & 0xff));
            std::hint::black_box(host.route_refusal(ip, 443));
        }
        let per_kept = t4.elapsed() / m;
        let t2 = Instant::now();
        for _ in 0..100 {
            host.refresh();
        }
        let per_refresh = t2.elapsed() / 100;
        eprintln!(
            "host check: {per_lookup:?} per snapshot lookup ({} addresses), {per_getsockname:?} per socket check, \
             {per_probe:?} per route probe, {per_kept:?} per kept route verdict, {per_refresh:?} per refresh",
            host.snapshot().len()
        );
        assert!(per_lookup < Duration::from_micros(5), "{per_lookup:?}");
        assert!(
            per_getsockname < Duration::from_micros(50),
            "{per_getsockname:?}"
        );
        assert!(per_probe < Duration::from_micros(200), "{per_probe:?}");
        assert!(per_kept < Duration::from_micros(5), "{per_kept:?}");
    }

    /// The whole TX path of a guest SYN to a remote address (socket, options,
    /// non-blocking connect, flow entry, kqueue registration), in alternating
    /// batches: refusing this Mac's addresses and networks with every
    /// destination new (each SYN pays the route probe), refusing with the
    /// destinations' verdicts kept (a job reconnecting to its registry), and
    /// allowing. Sends real SYNs to TEST-NET-1, so it is not run by default:
    /// `cargo test -p vmm-net --release egress_syn_path_cost -- --ignored --nocapture`.
    #[test]
    #[ignore]
    fn egress_syn_path_cost() {
        let batch = 400u16;
        let mut per = [Vec::new(), Vec::new(), Vec::new()];
        for round in 0..10 {
            for (i, (allow, new_each)) in [(false, true), (false, false), (true, false)]
                .into_iter()
                .enumerate()
            {
                let mut tx = Tx::new(NetConfig::primary_egress().with_host_reach_allowed(allow));
                let frames: Vec<Vec<u8>> = (0..batch)
                    .map(|p| syn(Ipv4Addr::new(192, 0, 2, 1 + (p % 200) as u8), 20000 + p, 9))
                    .collect();
                if !allow && !new_each {
                    for d in 1..=200u8 {
                        tx.egress
                            .shared
                            .host
                            .route_refusal(Ipv4Addr::new(192, 0, 2, d), 9);
                    }
                }
                let t = Instant::now();
                for f in &frames {
                    if new_each {
                        tx.egress.shared.host.forget_routes();
                    }
                    tx.send(f);
                }
                per[i].push(t.elapsed() / u32::from(batch));
                assert_eq!(tx.refused(), (0, 0, 0), "round {round}");
            }
        }
        for v in &mut per {
            v.sort();
        }
        eprintln!(
            "guest SYN to a remote address, median of 10 batches of {batch}: refuse, new destination {:?}; \
             refuse, verdict kept {:?}; allow {:?} (new: {:?}, kept: {:?}, allow: {:?})",
            per[0][5], per[1][5], per[2][5], per[0], per[1], per[2]
        );
    }

    // One-run comparison of the two reassembly paths after TX header capture.
    // No guest sockets or external traffic. Remove after collecting the data.
    #[test]
    fn compare_tx_reassembly() {
        use std::hint::black_box;
        use std::io::Write;

        const ITERS: u32 = 100_000;
        let mut backing = vec![0u8; 4096];
        let base = 0x4000_0000u64;
        let mem = unsafe { GuestMemory::new(backing.as_mut_ptr(), base, backing.len()) };
        let mut scratch = [0u8; 2048];
        for size in [32usize, 512, 1472] {
            let frame = datagram(GUEST, 41000, 53, &vec![0xab; size]);
            mem.write_slice(base, frame.len()).unwrap().copy_from_slice(&frame);
            let bufs = [DescBuf { addr: base, len: frame.len() as u32, is_write: false }];
            let mut hdr = [0u8; 128];
            let n = frame.len().min(hdr.len());
            copy_tx_bytes(&bufs, &mem, 0, &mut hdr[..n]).unwrap();
            let eth = &hdr[VIRTIO_NET_HDR_LEN..n];
            let expected = &frame[VIRTIO_NET_HDR_LEN + 34..];
            let old = |bufs: &[DescBuf]| {
                let mut raw = Vec::with_capacity(frame.len().saturating_sub(VIRTIO_NET_HDR_LEN));
                let mut skip = VIRTIO_NET_HDR_LEN;
                for b in bufs {
                    if b.is_write {
                        continue;
                    }
                    let blen = b.len as usize;
                    if skip >= blen {
                        skip -= blen;
                        continue;
                    }
                    if let Some(s) = mem.read_slice(b.addr, blen) {
                        raw.extend_from_slice(&s[skip..]);
                        skip = 0;
                    }
                }
                raw
            };
            assert_eq!(&old(&bufs)[34..], expected);
            assert_eq!(tx_datagram(&bufs, &mem, eth, 34, size + 8, &mut scratch).unwrap(), expected);
            let mut samples = [Vec::new(), Vec::new()];
            for round in 0..16 {
                for side in [round % 2, 1 - round % 2] {
                    let start = Instant::now();
                    if side == 0 {
                        for _ in 0..ITERS {
                            let raw = old(black_box(&bufs));
                            black_box(&raw[34..]);
                        }
                    } else {
                        for _ in 0..ITERS {
                            black_box(tx_datagram(black_box(&bufs), &mem, black_box(eth), 34, black_box(size + 8), &mut scratch).unwrap());
                        }
                    }
                    let ns = start.elapsed().as_nanos() as f64 / f64::from(ITERS);
                    if round >= 2 {
                        samples[side].push(ns);
                    }
                }
            }
            for v in &mut samples {
                v.sort_by(f64::total_cmp);
            }
            let median = |v: &[f64]| (v[6] + v[7]) * 0.5;
            writeln!(std::io::stdout().lock(), "Micropod UDP assembly payload={size} baseline_ns={:.2} candidate_ns={:.2} samples={samples:?}", median(&samples[0]), median(&samples[1])).unwrap();
        }
    }

    /// Compare TX decoding in release builds without sending any traffic.
    /// Loopback is refused after parsing, before socket setup. Includes the
    /// fixture's copy into guest RAM, so this measures work per submitted frame.
    #[test]
    #[ignore]
    fn egress_udp_tx_cost() {
        use std::hint::black_box;

        const BATCH: u32 = 100_000;
        let mut tx = Tx::new(NetConfig::primary_egress());
        for size in [32, 512, 1472] {
            let frame = datagram(Ipv4Addr::LOCALHOST, 41000, 12345, &vec![0xab; size]);
            let mut samples = Vec::new();
            for round in 0..10 {
                let start = Instant::now();
                for _ in 0..BATCH {
                    black_box(tx.send(black_box(&frame)));
                }
                let elapsed = start.elapsed();
                if round != 0 {
                    samples.push(elapsed.as_nanos() as f64 / f64::from(BATCH));
                }
            }
            assert!(tx.no_flows());
            samples.sort_by(f64::total_cmp);
            eprintln!("UDP {size} B payload, median {:.2} ns/frame: {samples:?}", samples[4]);
        }
    }

    #[test]
    fn egress_udp_checksum_validates() {
        let cfg = NetConfig::primary_egress();
        let payload = b"\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00";
        let mut hdr = [0u8; 42];
        let hlen = encode_egress_udp_headers(
            &cfg,
            42,
            Ipv4Addr::new(10, 42, 0, 1),
            53,
            Ipv4Addr::new(10, 42, 0, 2),
            54321,
            payload,
            &mut hdr,
        );
        assert_eq!(hlen, 42);
        assert_eq!(ipv4_checksum(&hdr[14..34]), 0);
        // Verify UDP checksum over pseudo-header + header + payload == 0 (or 0xffff complement)
        let mut check_sum: u32 = 0;
        let s = Ipv4Addr::new(10, 42, 0, 1).octets();
        let d = Ipv4Addr::new(10, 42, 0, 2).octets();
        check_sum += u16::from_be_bytes([s[0], s[1]]) as u32;
        check_sum += u16::from_be_bytes([s[2], s[3]]) as u32;
        check_sum += u16::from_be_bytes([d[0], d[1]]) as u32;
        check_sum += u16::from_be_bytes([d[2], d[3]]) as u32;
        check_sum += 17 + (8 + payload.len()) as u32;
        for c in hdr[34..42].as_chunks::<2>().0 {
            check_sum += u16::from_be_bytes([c[0], c[1]]) as u32;
        }
        assert_eq!(internet_checksum(check_sum, payload), 0);
    }

    #[test]
    fn egress_dns_discovery_returns_valid_ipv4() {
        let dns = discover_upstream_dns();
        assert!(!dns.is_unspecified());
    }

    #[test]
    fn egress_parse_resolv_conf_filters_and_deduplicates() {
        let sample = "\
# Generated by macOS configd
search corp.local
nameserver 127.0.0.1
nameserver ::1
nameserver 169.254.169.254
nameserver 10.0.0.53
nameserver 1.1.1.1
nameserver 10.0.0.53
nameserver 224.0.0.251
";
        let list = parse_resolv_conf_dns(sample);
        assert_eq!(
            list,
            vec![Ipv4Addr::new(10, 0, 0, 53), Ipv4Addr::new(1, 1, 1, 1)]
        );
    }

    #[test]
    fn egress_dns_failover_rotates_cleanly() {
        let mut st = DnsResolverState {
            servers: vec![Ipv4Addr::new(10, 0, 0, 53), Ipv4Addr::new(1, 1, 1, 1)],
            active_idx: 0,
            last_check: Instant::now(),
            last_mtime: None,
            env_override: true,
        };
        assert_eq!(st.current(), Ipv4Addr::new(10, 0, 0, 53));
        st.rotate_failover();
        assert_eq!(st.current(), Ipv4Addr::new(1, 1, 1, 1));
        st.rotate_failover();
        assert_eq!(st.current(), Ipv4Addr::new(10, 0, 0, 53));
    }

    #[test]
    fn egress_enqueue_pump_flow_dedups_and_caps_to_full_sweep() {
        let egress = VirtioNetEgress::new(NetConfig::primary_egress(), Arc::default()).unwrap();
        // Verify upgraded RX ring size (1024) and bounded TX ring size (512).
        assert_eq!(egress.queue_max_size(0), 1024);
        assert_eq!(egress.queue_max_size(1), 512);
        // FastQueueKick gates on queue readiness.
        let fk = egress
            .fast_kick()
            .expect("VirtioNetEgress provides FastQueueKick");
        assert!(!fk.try_kick(0));
        assert!(!fk.try_kick(1));

        // Targeted ACK pump enqueues and deduplicates without triggering a full sweep.
        egress.shared.enqueue_pump_flow(7);
        egress.shared.enqueue_pump_flow(7);
        egress.shared.enqueue_pump_flow(11);
        assert!(egress.shared.pump_ready_pending.load(Ordering::Acquire));
        assert!(!egress.shared.pump_wake_pending.load(Ordering::Acquire));
        assert_eq!(*egress.shared.pump_ready_flows.lock().unwrap(), vec![7, 11]);

        // Exceeding the 256-entry cap falls back cleanly to a full sweep.
        for id in 100..400 {
            egress.shared.enqueue_pump_flow(id);
        }
        assert!(egress.shared.pump_wake_pending.load(Ordering::Acquire));
        assert!(egress.shared.pump_ready_flows.lock().unwrap().is_empty());
    }
}
