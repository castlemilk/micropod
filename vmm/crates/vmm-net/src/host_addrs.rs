//! The Mac's own addresses, which guest egress refuses (`--host-reach refuse`,
//! the default).
//!
//! Egress forwards a guest connection through an ordinary socket of this
//! process. A destination that is one of the Mac's own addresses (en0, a
//! bridge such as bridge100, a VPN's utun, an alias on lo0, or a subnet's
//! broadcast address) is delivered to this Mac, so without this check every
//! container in the machine reached every service the Mac serves on that
//! interface or on all of them, as a local client.
//!
//! The same holds for every network only the Mac reaches: a destination on a
//! vmnet bridge (other VMs: a Micropod VZ sandbox running another job,
//! OrbStack or Docker Desktop guests), behind a VPN's utun (a tailnet, a
//! corporate range) or on a second network interface is connected from the
//! Mac's address on that interface. The vmnet guard does not see it (its pf
//! rules filter traffic coming in from VMs; this is the Mac's own outbound),
//! and no firewall on the LAN can sit on a bridge or a tunnel. So egress
//! reaches the LAN of the interface the IPv4 default route leaves by, and
//! through it the internet, and nothing else.
//!
//! The layers:
//! - A snapshot of every IPv4 address of every interface (`getifaddrs`), the
//!   interface of each, and which interface the default route leaves by
//!   (`lan`). It is read at start, again whenever the kernel's routing socket
//!   reports an address, interface or (non-host) route change (a laptop
//!   changing networks, a VPN coming up), and every `PERIODIC_REFRESH` in
//!   case a notification was lost. A destination that is one of the Mac's
//!   addresses is refused before any socket is made.
//! - The route: the kernel's own route lookup names the interface a
//!   connection leaves by, through the source address it picks. For TCP a
//!   UDP socket is connected to the destination first (`route_refusal`;
//!   connecting a datagram socket sends nothing), so a SYN to another
//!   network is answered with a reset and never sent; that verdict is kept
//!   per destination until the next refresh or routing message. UDP sockets
//!   are connected before their first datagram anyway and are judged on
//!   their own source address (`socket_refusal`); an ICMP socket, which has
//!   none, on the probe's. A source on an interface
//!   other than the LAN's is refused. Through a point-to-point LAN interface
//!   (a full-tunnel VPN or an exit node carries the default route), private
//!   and shared (CGNAT) destinations are refused too: those are the tunnel's
//!   peers, not the internet.
//! - The source address also names the Mac itself: the kernel picks a source
//!   equal to the destination for every local address (and a loopback one for
//!   `0.0.0.0`), which catches an address added after the last snapshot,
//!   before the guest's handshake completes or a datagram is sent.
//!
//! Not covered, because nothing here can tell them apart from another host:
//! the Mac's own public address reached back through the LAN router (NAT
//! hairpin), and other machines on the LAN (kept reachable on purpose: jobs
//! use LAN registries and caches). A route through an interface that has no
//! IPv4 address of its own is judged by the source the kernel borrows from
//! another interface. IPv6 is not forwarded by egress at all.

use std::net::Ipv4Addr;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Mutex, RwLock};
use std::time::{Duration, Instant};

/// Routing socket message types that mean the Mac's addresses may have
/// changed (`<net/route.h>`): RTM_NEWADDR, RTM_DELADDR, RTM_IFINFO,
/// RTM_IFINFO2.
const RTM_NEWADDR: u8 = 0xc;
const RTM_DELADDR: u8 = 0xd;
const RTM_IFINFO: u8 = 0xe;
const RTM_IFINFO2: u8 = 0x12;
/// Route messages: one of them may move the default route (a VPN coming up,
/// a cable plugged in), which decides the LAN interface.
const RTM_ADD: u8 = libc::RTM_ADD as u8;
const RTM_DELETE: u8 = libc::RTM_DELETE as u8;
const RTM_CHANGE: u8 = libc::RTM_CHANGE as u8;
/// A route message with one of these flags is a host route, an ARP entry or
/// a clone (every new LAN neighbour), never the default route.
const RTF_NOT_DEFAULT: i32 = libc::RTF_HOST | libc::RTF_LLINFO | libc::RTF_WASCLONED;

/// The destination whose route is the default route's: TEST-NET-1 has no
/// route of its own anywhere (a UDP connect to it sends nothing).
const DEFAULT_ROUTE_PROBE: Ipv4Addr = Ipv4Addr::new(192, 0, 2, 1);

/// The snapshot is read again this often even without a notification.
pub const PERIODIC_REFRESH: Duration = Duration::from_secs(5);
/// At most one refusal line per this long (the counter counts every one).
const LOG_EVERY: Duration = Duration::from_secs(10);

/// What a refused destination was, for the counter and the log line.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HostRefusal {
    /// One of this Mac's own addresses.
    HostAddress,
    /// The host gateway (`10.42.0.1`) on a port it does not forward
    /// (not 53, not in `--allow-host-port`).
    GatewayPort,
    /// A network only this Mac reaches: the route leaves by an interface
    /// other than the default route's (a vmnet bridge, a VPN tunnel, a
    /// second interface), or is a private peer of a tunnel that carries the
    /// default route.
    HostNetwork,
}

#[derive(Default)]
struct RefusalLog {
    last: Option<Instant>,
    suppressed: u64,
}

/// One IPv4 address of one interface (not loopback).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IfAddr {
    pub name: String,
    pub addr: Ipv4Addr,
    /// `IFF_POINTOPOINT`: a tunnel (utun, ipsec, ppp).
    pub point_to_point: bool,
}

/// What egress knows of the Mac's interfaces.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Snapshot {
    /// The Mac itself: every IPv4 address of every interface and each
    /// broadcast address, sorted.
    pub own: Vec<Ipv4Addr>,
    /// Each interface address (loopback aside) with its interface.
    pub ifaces: Vec<IfAddr>,
    /// The interface the IPv4 default route leaves by, when known (the last
    /// one known while there is none): its LAN and, through it, the internet
    /// are what a guest reaches.
    pub lan: Option<String>,
}

/// What a connection's source address says about its route
/// (`Snapshot::judge`).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Judgement {
    /// It leaves by the LAN interface to a destination allowed there.
    Allowed,
    /// Refused: the Mac itself, or a network only the Mac reaches.
    Refused(HostRefusal),
    /// The source is no address the snapshot knows (one added since).
    UnknownSource,
}

impl Snapshot {
    /// What a connection to `dst` whose kernel-chosen source is `src` does.
    pub fn judge(&self, src: Ipv4Addr, dst: Ipv4Addr) -> Judgement {
        if src == dst || src.is_loopback() {
            return Judgement::Refused(HostRefusal::HostAddress);
        }
        let Some(ifa) = self.ifaces.iter().find(|i| i.addr == src) else {
            return Judgement::UnknownSource;
        };
        if self.lan.as_deref() != Some(ifa.name.as_str())
            || ifa.point_to_point && is_private_or_shared(dst)
        {
            return Judgement::Refused(HostRefusal::HostNetwork);
        }
        Judgement::Allowed
    }
}

/// RFC 1918 private and RFC 6598 shared (CGNAT, a tailnet's 100.64.0.0/10)
/// addresses: through a tunnel, the tunnel's peers.
fn is_private_or_shared(ip: Ipv4Addr) -> bool {
    let o = ip.octets();
    ip.is_private() || o[0] == 100 && o[1] & 0xc0 == 64
}

/// The route probe: a UDP socket connected to each TCP destination before
/// its SYN, for the kernel's route (`route_refusal`), made on first use; and
/// its verdicts by destination. A connect(2) costs about 12 µs on Darwin
/// whatever the destination, so a destination is probed once until the next
/// refresh or routing message, which clear the verdicts and move `epoch` (a
/// verdict reached across one is not kept).
#[derive(Default)]
struct RouteProbe {
    fd: Option<OwnedFd>,
    verdicts: std::collections::HashMap<Ipv4Addr, Option<HostRefusal>>,
    epoch: u64,
}

/// At most this many destinations' verdicts are kept (then all are dropped).
const ROUTE_VERDICTS_MAX: usize = 4096;

/// The Mac's own IPv4 addresses and interfaces, kept current, and the policy
/// that refuses guest connections to the Mac and to networks only it
/// reaches.
pub struct HostAddrs {
    refuse: bool,
    snap: RwLock<Snapshot>,
    last_refresh: Mutex<Instant>,
    route: Option<OwnedFd>,
    probe: Mutex<RouteProbe>,
    refreshes: AtomicU64,
    log: Mutex<RefusalLog>,
}

impl HostAddrs {
    /// `refuse` false (`--host-reach allow`) refuses nothing and reads no
    /// address. Otherwise the snapshot is taken now and a routing socket is
    /// opened for change notifications (`route_fd`).
    pub fn new(refuse: bool) -> Self {
        let route = if refuse { open_route_socket() } else { None };
        let this = Self::with_addrs(refuse, Vec::new(), route);
        if refuse {
            this.refresh();
        }
        this
    }

    /// A fixed list of the Mac's addresses, no interface, and no routing
    /// socket (tests).
    pub fn with_addrs(refuse: bool, addrs: Vec<Ipv4Addr>, route: Option<OwnedFd>) -> Self {
        Self::with_snapshot(
            refuse,
            Snapshot {
                own: addrs,
                ..Snapshot::default()
            },
            route,
        )
    }

    /// A fixed snapshot (tests).
    pub fn with_snapshot(refuse: bool, snap: Snapshot, route: Option<OwnedFd>) -> Self {
        Self {
            refuse,
            snap: RwLock::new(snap),
            last_refresh: Mutex::new(Instant::now()),
            route,
            probe: Mutex::new(RouteProbe::default()),
            refreshes: AtomicU64::new(0),
            log: Mutex::new(RefusalLog::default()),
        }
    }

    pub fn refuses(&self) -> bool {
        self.refuse
    }

    /// Whether `ip` is one of this Mac's addresses in the current snapshot
    /// (always false when host reach is allowed).
    #[inline]
    pub fn is_host(&self, ip: Ipv4Addr) -> bool {
        self.refuse && self.snap.read().unwrap().own.contains(&ip)
    }

    /// The current list of the Mac's addresses (sorted).
    pub fn snapshot(&self) -> Vec<Ipv4Addr> {
        self.snap.read().unwrap().own.clone()
    }

    /// The interface the default route leaves by, as last read.
    pub fn lan(&self) -> Option<String> {
        self.snap.read().unwrap().lan.clone()
    }

    /// Snapshots taken since start.
    pub fn refreshes(&self) -> u64 {
        self.refreshes.load(Ordering::Relaxed)
    }

    /// Read the Mac's addresses, interfaces and default route again. A failed
    /// `getifaddrs` keeps the last snapshot (the socket check still applies);
    /// no default route keeps the last LAN interface.
    pub fn refresh(&self) {
        if !self.refuse {
            return;
        }
        *self.last_refresh.lock().unwrap() = Instant::now();
        let Some((own, ifaces)) = enumerate_interfaces() else {
            return;
        };
        let lan_source = self.probe_source(DEFAULT_ROUTE_PROBE, 9);
        let mut snap = self.snap.write().unwrap();
        let lan = lan_source
            .and_then(|s| ifaces.iter().find(|i| i.addr == s))
            .map(|i| i.name.clone())
            .or_else(|| snap.lan.take());
        *snap = Snapshot { own, ifaces, lan };
        drop(snap);
        self.forget_routes();
        self.refreshes.fetch_add(1, Ordering::Relaxed);
    }

    /// Install `addrs` as the list of the Mac's addresses (the interfaces
    /// and the LAN stay).
    pub fn replace(&self, mut addrs: Vec<Ipv4Addr>) {
        addrs.sort_unstable();
        addrs.dedup();
        self.snap.write().unwrap().own = addrs;
        self.forget_routes();
        self.refreshes.fetch_add(1, Ordering::Relaxed);
    }

    /// Install `snap` whole (tests).
    pub fn replace_snapshot(&self, snap: Snapshot) {
        *self.snap.write().unwrap() = snap;
        self.forget_routes();
    }

    /// Drop every route verdict: a route or the snapshot changed.
    pub fn forget_routes(&self) {
        let mut probe = self.probe.lock().unwrap();
        probe.verdicts.clear();
        probe.epoch += 1;
    }

    /// Destinations whose route verdict is kept.
    pub fn routes_known(&self) -> usize {
        self.probe.lock().unwrap().verdicts.len()
    }

    /// The kept route verdict for `dst`, when the route probe judged it
    /// (Some(None): allowed).
    pub fn kept_route_verdict(&self, dst: Ipv4Addr) -> Option<Option<HostRefusal>> {
        self.probe.lock().unwrap().verdicts.get(&dst).copied()
    }

    /// Why a TCP connection to `dst` must not be made, judged on the route
    /// the kernel would take before any SYN is sent: a UDP socket connected
    /// to `dst` (which sends nothing) has the source address the SYN would
    /// have. None when allowed, when host reach is allowed, or when there is
    /// no route (the real connect then fails on its own). The verdict is
    /// kept for `dst` until the next refresh or routing message.
    pub fn route_refusal(&self, dst: Ipv4Addr, port: u16) -> Option<HostRefusal> {
        if !self.refuse {
            return None;
        }
        let epoch = {
            let probe = self.probe.lock().unwrap();
            if let Some(&verdict) = probe.verdicts.get(&dst) {
                return verdict;
            }
            probe.epoch
        };
        let src = self.probe_source(dst, if port == 0 { 9 } else { port })?;
        let verdict = self.judge_source(src, dst);
        let mut probe = self.probe.lock().unwrap();
        if probe.epoch == epoch {
            if probe.verdicts.len() >= ROUTE_VERDICTS_MAX {
                probe.verdicts.clear();
            }
            probe.verdicts.insert(dst, verdict);
        }
        verdict
    }

    /// Why the connected (or connecting) socket `fd` to `dst` must be closed
    /// before it carries anything, judged on the source address the kernel
    /// chose for it. A socket that has none (an ICMP datagram socket keeps
    /// `0.0.0.0` after connect) is judged on the route probe instead. None
    /// when allowed, or when its source cannot be read.
    pub fn socket_refusal(&self, fd: RawFd, dst: Ipv4Addr) -> Option<HostRefusal> {
        if !self.refuse {
            return None;
        }
        match local_ipv4(fd)? {
            src if src.is_unspecified() => self.route_refusal(dst, 9),
            src => self.judge_source(src, dst),
        }
    }

    /// `Snapshot::judge`, reading the interfaces again once when `src` is
    /// unknown; still unknown then, the connection is refused.
    fn judge_source(&self, src: Ipv4Addr, dst: Ipv4Addr) -> Option<HostRefusal> {
        let verdict = self.snap.read().unwrap().judge(src, dst);
        let verdict = match verdict {
            Judgement::UnknownSource => {
                self.refresh();
                self.snap.read().unwrap().judge(src, dst)
            }
            v => v,
        };
        match verdict {
            Judgement::Allowed => None,
            Judgement::Refused(why) => Some(why),
            Judgement::UnknownSource => Some(HostRefusal::HostNetwork),
        }
    }

    /// The source address the kernel picks for `dst:port`, through the probe
    /// socket. None when there is no route (or no socket).
    fn probe_source(&self, dst: Ipv4Addr, port: u16) -> Option<Ipv4Addr> {
        let mut probe = self.probe.lock().unwrap();
        if probe.fd.is_none() {
            let fd = unsafe { libc::socket(libc::AF_INET, libc::SOCK_DGRAM, 0) };
            if fd < 0 {
                return None;
            }
            unsafe { libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC) };
            probe.fd = Some(unsafe { OwnedFd::from_raw_fd(fd) });
        }
        let fd = probe.fd.as_ref()?.as_raw_fd();
        let sin = sockaddr_in(dst, port);
        let rc = unsafe {
            libc::connect(
                fd,
                (&sin as *const libc::sockaddr_in).cast(),
                std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t,
            )
        };
        if rc != 0 {
            return None;
        }
        local_ipv4(fd)
    }

    /// Refresh when the last snapshot is older than `PERIODIC_REFRESH`.
    pub fn refresh_if_due(&self) {
        if self.refuse && self.last_refresh.lock().unwrap().elapsed() >= PERIODIC_REFRESH {
            self.refresh();
        }
    }

    /// The routing socket to watch for readability, when there is one.
    pub fn route_fd(&self) -> Option<RawFd> {
        self.route.as_ref().map(AsRawFd::as_raw_fd)
    }

    /// Drain the routing socket; refresh when any message says an address,
    /// an interface or a (non-host) route changed, or messages were lost.
    /// Returns whether it refreshed.
    pub fn on_route_readable(&self) -> bool {
        let Some(fd) = self.route_fd() else {
            return false;
        };
        let mut changed = false;
        let mut routes = false;
        let mut buf = [0u8; 2048];
        loop {
            let rc = unsafe { libc::recv(fd, buf.as_mut_ptr().cast(), buf.len(), 0) };
            if rc > 0 {
                let msg = &buf[..rc as usize];
                changed |= route_message_changes_addresses(msg);
                routes |= msg.len() >= 4 && matches!(msg[3], RTM_ADD | RTM_DELETE | RTM_CHANGE);
                continue;
            }
            if rc < 0 {
                let err = std::io::Error::last_os_error();
                match err.raw_os_error() {
                    Some(libc::EINTR) => continue,
                    // The socket's buffer overflowed: a change may be among
                    // the messages dropped.
                    Some(libc::ENOBUFS) => {
                        changed = true;
                        continue;
                    }
                    _ => {}
                }
            }
            break;
        }
        if changed {
            self.refresh();
        } else if routes {
            // A host route (a VPN's route to one peer, say) still moves a
            // destination: its verdict is probed again.
            self.forget_routes();
        }
        changed
    }

    /// Count a refused guest connection and log it, at most one line per
    /// `LOG_EVERY` (the line says how many it stands for).
    pub fn note_refused(
        &self,
        kind: HostRefusal,
        proto: &str,
        ip: Ipv4Addr,
        port: u16,
        metrics: &crate::NetMetrics,
    ) {
        let counter = match kind {
            HostRefusal::HostAddress => &metrics.egress_host_refused,
            HostRefusal::GatewayPort => &metrics.egress_gateway_refused,
            HostRefusal::HostNetwork => &metrics.egress_host_network_refused,
        };
        counter.fetch_add(1, Ordering::Relaxed);
        let more = {
            let mut log = self.log.lock().unwrap();
            let now = Instant::now();
            if log.last.is_some_and(|t| now.duration_since(t) < LOG_EVERY) {
                log.suppressed += 1;
                return;
            }
            log.last = Some(now);
            std::mem::take(&mut log.suppressed)
        };
        let lan = self.lan();
        eprintln!(
            "{}",
            refusal_line(kind, proto, ip, port, lan.as_deref(), more)
        );
    }
}

/// The console line for one refusal; `lan` is the default route's interface;
/// `more` refusals were not logged since the previous line.
pub fn refusal_line(
    kind: HostRefusal,
    proto: &str,
    ip: Ipv4Addr,
    port: u16,
    lan: Option<&str>,
    more: u64,
) -> String {
    let what = match kind {
        HostRefusal::HostAddress => format!(
            "refused a guest {proto} connection to {ip}:{port}, an address of this Mac: \
             containers do not reach the Mac's own services (machine.json hostReach)"
        ),
        HostRefusal::GatewayPort => format!(
            "refused a guest {proto} connection to the host gateway {ip}:{port}: \
             the gateway forwards only DNS and machine.json allowHostPorts"
        ),
        HostRefusal::HostNetwork => format!(
            "refused a guest {proto} connection to {ip}:{port}, on a network only this Mac reaches \
             (a VM bridge, a VPN tunnel or another interface than {}): containers reach the default \
             route's LAN and the internet only (machine.json hostReach)",
            lan.unwrap_or("the default route's, which is unknown")
        ),
    };
    if more > 0 {
        format!("[micropod-vmm] egress: {what}; {more} more refused since the last line")
    } else {
        format!("[micropod-vmm] egress: {what}")
    }
}

/// Whether one routing socket message reports an address or interface
/// change, or a route change that is not a host route, an ARP entry or a
/// clone. Every message starts with `rtm_msglen` (u16), `rtm_version`,
/// `rtm_type`; a route message has `rtm_flags` at its `rt_msghdr` offset.
pub fn route_message_changes_addresses(msg: &[u8]) -> bool {
    if msg.len() < 4 {
        return false;
    }
    match msg[3] {
        RTM_NEWADDR | RTM_DELADDR | RTM_IFINFO | RTM_IFINFO2 => true,
        RTM_ADD | RTM_DELETE | RTM_CHANGE => {
            let at = std::mem::offset_of!(libc::rt_msghdr, rtm_flags);
            // A message too short to say is taken as a change.
            msg.get(at..at + 4)
                .is_none_or(|f| i32::from_ne_bytes([f[0], f[1], f[2], f[3]]) & RTF_NOT_DEFAULT == 0)
        }
        _ => false,
    }
}

/// Every IPv4 address of every interface, and the broadcast address of each
/// broadcast-capable one (a datagram to it is delivered to this Mac too).
/// None when `getifaddrs` fails.
pub fn enumerate_host_ipv4() -> Option<Vec<Ipv4Addr>> {
    enumerate_interfaces().map(|(own, _)| own)
}

/// `enumerate_host_ipv4`, and each interface address (loopback aside) with
/// its interface.
pub fn enumerate_interfaces() -> Option<(Vec<Ipv4Addr>, Vec<IfAddr>)> {
    let mut ifap: *mut libc::ifaddrs = std::ptr::null_mut();
    if unsafe { libc::getifaddrs(&mut ifap) } != 0 {
        return None;
    }
    let mut own = Vec::with_capacity(16);
    let mut ifaces = Vec::with_capacity(8);
    let mut p = ifap;
    while !p.is_null() {
        let ifa = unsafe { &*p };
        if let Some(ip) = sockaddr_ipv4(ifa.ifa_addr) {
            own.push(ip);
            let flags = ifa.ifa_flags as libc::c_int;
            if flags & libc::IFF_BROADCAST != 0
                && let Some(bcast) = sockaddr_ipv4(ifa.ifa_dstaddr)
            {
                own.push(bcast);
            }
            if flags & libc::IFF_LOOPBACK == 0 && !ifa.ifa_name.is_null() {
                ifaces.push(IfAddr {
                    name: unsafe { std::ffi::CStr::from_ptr(ifa.ifa_name) }
                        .to_string_lossy()
                        .into_owned(),
                    addr: ip,
                    point_to_point: flags & libc::IFF_POINTOPOINT != 0,
                });
            }
        }
        p = ifa.ifa_next;
    }
    unsafe { libc::freeifaddrs(ifap) };
    own.sort_unstable();
    own.dedup();
    Some((own, ifaces))
}

fn sockaddr_ipv4(sa: *const libc::sockaddr) -> Option<Ipv4Addr> {
    if sa.is_null() || unsafe { (*sa).sa_family } as i32 != libc::AF_INET {
        return None;
    }
    let sin = unsafe { &*(sa as *const libc::sockaddr_in) };
    Some(Ipv4Addr::from(u32::from_be(sin.sin_addr.s_addr)))
}

fn sockaddr_in(ip: Ipv4Addr, port: u16) -> libc::sockaddr_in {
    libc::sockaddr_in {
        sin_len: std::mem::size_of::<libc::sockaddr_in>() as u8,
        sin_family: libc::AF_INET as libc::sa_family_t,
        sin_port: port.to_be(),
        sin_addr: libc::in_addr {
            s_addr: u32::from_ne_bytes(ip.octets()),
        },
        sin_zero: [0; 8],
    }
}

/// The local IPv4 address of socket `fd` (for a connected or connecting
/// socket, the source the kernel chose), when it has one.
pub fn local_ipv4(fd: RawFd) -> Option<Ipv4Addr> {
    let mut sin: libc::sockaddr_in = unsafe { std::mem::zeroed() };
    let mut len = std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t;
    let rc =
        unsafe { libc::getsockname(fd, (&mut sin as *mut libc::sockaddr_in).cast(), &mut len) };
    if rc != 0 || sin.sin_family as i32 != libc::AF_INET {
        return None;
    }
    Some(Ipv4Addr::from(u32::from_be(sin.sin_addr.s_addr)))
}

/// Whether the connected (or connecting) socket `fd` goes to this Mac
/// itself: for every local destination the kernel chooses a source address
/// equal to it, and a loopback one for an unspecified destination. A socket
/// whose source cannot be read is not judged here (the snapshot check
/// already ran).
pub fn reaches_self(fd: RawFd, dst: Ipv4Addr) -> bool {
    local_ipv4(fd).is_some_and(|local| local == dst || local.is_loopback())
}

/// A non-blocking `PF_ROUTE` socket for address change notifications.
fn open_route_socket() -> Option<OwnedFd> {
    let fd = unsafe { libc::socket(libc::PF_ROUTE, libc::SOCK_RAW, libc::AF_UNSPEC) };
    if fd < 0 {
        eprintln!(
            "[micropod-vmm] egress: no routing socket ({}); this Mac's addresses are re-read every {}s",
            std::io::Error::last_os_error(),
            PERIODIC_REFRESH.as_secs()
        );
        return None;
    }
    unsafe {
        let fl = libc::fcntl(fd, libc::F_GETFL, 0);
        libc::fcntl(fd, libc::F_SETFL, fl | libc::O_NONBLOCK);
        libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC);
    }
    Some(unsafe { OwnedFd::from_raw_fd(fd) })
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use std::net::{SocketAddrV4, TcpListener, UdpSocket};

    /// A non-loopback IPv4 address of this Mac, when it has one.
    pub(crate) fn a_local_address() -> Option<Ipv4Addr> {
        enumerate_host_ipv4()?.into_iter().find(|ip| {
            !ip.is_loopback() && !ip.is_link_local() && !ip.is_broadcast() && {
                // Skip broadcast addresses: only a bindable address is a host.
                std::net::UdpSocket::bind(SocketAddrV4::new(*ip, 0)).is_ok()
            }
        })
    }

    /// The source address the kernel picks for `dst` (a UDP connect sends
    /// nothing).
    fn source_for(dst: Ipv4Addr) -> Option<Ipv4Addr> {
        let u = UdpSocket::bind("0.0.0.0:0").ok()?;
        u.connect(SocketAddrV4::new(dst, 9)).ok()?;
        match u.local_addr().ok()? {
            std::net::SocketAddr::V4(a) => Some(*a.ip()),
            std::net::SocketAddr::V6(_) => None,
        }
    }

    /// An address on a network only this Mac reaches: in the subnet of a
    /// broadcast interface other than the IPv4 default route's (a vmnet
    /// bridge such as bridge100 with VMs on it), not one of the Mac's own,
    /// whose route leaves by that interface. With its interface's name.
    pub(crate) fn an_address_on_a_host_only_network() -> Option<(String, Ipv4Addr)> {
        let lan_source = source_for(Ipv4Addr::new(192, 0, 2, 1))?;
        let mut ifap: *mut libc::ifaddrs = std::ptr::null_mut();
        if unsafe { libc::getifaddrs(&mut ifap) } != 0 {
            return None;
        }
        let mut found = Vec::new();
        let mut lan = None;
        let mut p = ifap;
        while !p.is_null() {
            let ifa = unsafe { &*p };
            let name = unsafe { std::ffi::CStr::from_ptr(ifa.ifa_name) }
                .to_string_lossy()
                .into_owned();
            if let (Some(addr), Some(mask)) =
                (sockaddr_ipv4(ifa.ifa_addr), sockaddr_ipv4(ifa.ifa_netmask))
            {
                if addr == lan_source {
                    lan = Some(name.clone());
                }
                let flags = ifa.ifa_flags as libc::c_int;
                if flags & libc::IFF_BROADCAST != 0
                    && flags & libc::IFF_LOOPBACK == 0
                    && u32::from(mask).leading_ones() <= 30
                {
                    found.push((name, addr, mask));
                }
            }
            p = ifa.ifa_next;
        }
        unsafe { libc::freeifaddrs(ifap) };
        let lan = lan?;
        found.into_iter().find_map(|(name, addr, mask)| {
            let last = Ipv4Addr::from((u32::from(addr) | !u32::from(mask)) - 1);
            (name != lan && last != addr && source_for(last) == Some(addr)).then_some((name, last))
        })
    }

    /// `host`'s whole snapshot.
    pub(crate) fn snapshot_of(host: &HostAddrs) -> Snapshot {
        host.snap.read().unwrap().clone()
    }

    fn ifa(name: &str, addr: [u8; 4], point_to_point: bool) -> IfAddr {
        IfAddr {
            name: name.into(),
            addr: Ipv4Addr::from(addr),
            point_to_point,
        }
    }

    /// Gamma's interfaces (en0 the LAN, bridge100 a vmnet bridge) and a
    /// tailnet's utun: the LAN and the internet are allowed through en0;
    /// anything whose source is the bridge's or the tunnel's address is a
    /// network only this Mac reaches. With the default route through the
    /// tunnel (an exit node), the internet is allowed through it and its
    /// private peers are not, and en0's LAN is then another interface.
    #[test]
    fn a_route_out_of_another_interface_than_the_lans_is_refused() {
        use HostRefusal::*;
        use Judgement::*;
        let en0 = Ipv4Addr::new(192, 168, 0, 66);
        let bridge = Ipv4Addr::new(192, 168, 139, 3);
        let utun = Ipv4Addr::new(100, 101, 102, 103);
        let mut snap = Snapshot {
            own: vec![en0, bridge, utun],
            ifaces: vec![
                ifa("en0", en0.octets(), false),
                ifa("bridge100", bridge.octets(), false),
                ifa("utun4", utun.octets(), true),
            ],
            lan: Some("en0".into()),
        };
        let cases = [
            (en0, [1, 1, 1, 1], Allowed),
            (en0, [192, 168, 0, 1], Allowed),
            (en0, [10, 1, 2, 3], Allowed),
            (bridge, [192, 168, 139, 77], Refused(HostNetwork)),
            (bridge, [192, 168, 138, 10], Refused(HostNetwork)),
            (utun, [100, 100, 1, 2], Refused(HostNetwork)),
            (utun, [203, 0, 113, 9], Refused(HostNetwork)),
            (en0, [192, 168, 0, 66], Refused(HostAddress)),
            (Ipv4Addr::LOCALHOST, [0, 0, 0, 0], Refused(HostAddress)),
            (Ipv4Addr::new(10, 9, 9, 9), [10, 9, 9, 1], UnknownSource),
        ];
        for (src, dst, want) in cases {
            assert_eq!(
                snap.judge(src, Ipv4Addr::from(dst)),
                want,
                "{src} -> {dst:?}"
            );
        }
        snap.lan = Some("utun4".into());
        let full_tunnel = [
            (utun, [1, 1, 1, 1], Allowed),
            (utun, [203, 0, 113, 9], Allowed),
            (utun, [100, 100, 1, 2], Refused(HostNetwork)),
            (utun, [100, 127, 255, 1], Refused(HostNetwork)),
            (utun, [10, 1, 2, 3], Refused(HostNetwork)),
            (utun, [172, 20, 0, 1], Refused(HostNetwork)),
            (utun, [192, 168, 7, 1], Refused(HostNetwork)),
            (utun, [100, 128, 0, 1], Allowed),
            (en0, [192, 168, 0, 1], Refused(HostNetwork)),
        ];
        for (src, dst, want) in full_tunnel {
            assert_eq!(
                snap.judge(src, Ipv4Addr::from(dst)),
                want,
                "exit node: {src} -> {dst:?}"
            );
        }
        snap.lan = None;
        assert_eq!(
            snap.judge(en0, Ipv4Addr::new(1, 1, 1, 1)),
            Refused(HostNetwork),
            "no LAN known: every route is refused"
        );
    }

    /// On this Mac: the LAN is the interface of the default route's source,
    /// its route is allowed, and a network only this Mac reaches (a vmnet
    /// bridge, when there is one) is refused by the route probe. The LAN
    /// named as another interface, or as a tunnel, refuses the default route
    /// or its private destinations.
    #[test]
    fn the_default_routes_interface_is_the_lan() {
        let host = HostAddrs::new(true);
        let Some(lan_source) = source_for(DEFAULT_ROUTE_PROBE) else {
            eprintln!("no IPv4 default route: skipped");
            return;
        };
        let snap = snapshot_of(&host);
        let lan = snap
            .ifaces
            .iter()
            .find(|i| i.addr == lan_source)
            .map(|i| i.name.clone());
        assert!(lan.is_some(), "{lan_source} in {snap:?}");
        assert_eq!(host.lan(), lan);
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
        assert_eq!(host.route_refusal(Ipv4Addr::new(1, 1, 1, 1), 443), None);
        assert_eq!(
            host.route_refusal(lan_source, 443),
            Some(HostRefusal::HostAddress)
        );
        match an_address_on_a_host_only_network() {
            Some((ifname, dst)) => assert_eq!(
                host.route_refusal(dst, 8080),
                Some(HostRefusal::HostNetwork),
                "{dst} on {ifname}"
            ),
            None => eprintln!("no interface other than the default route's: that part skipped"),
        }
        let allowed = HostAddrs::new(false);
        assert_eq!(allowed.route_refusal(lan_source, 443), None);

        let mut other = snap.clone();
        other.lan = Some("none0".into());
        host.replace_snapshot(other);
        assert_eq!(
            host.route_refusal(DEFAULT_ROUTE_PROBE, 443),
            Some(HostRefusal::HostNetwork)
        );
        let mut tunnel = snap;
        for i in &mut tunnel.ifaces {
            i.point_to_point |= Some(&i.name) == lan.as_ref();
        }
        host.replace_snapshot(tunnel);
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
        assert_eq!(
            host.route_refusal(Ipv4Addr::new(10, 255, 1, 2), 443),
            Some(HostRefusal::HostNetwork),
            "a private address through a tunnel that carries the default route"
        );
    }

    /// A source the snapshot does not know (an interface address added
    /// since) reads the interfaces again and is judged on them.
    #[test]
    fn an_unknown_source_reads_the_interfaces_again() {
        let Some(lan_source) = source_for(DEFAULT_ROUTE_PROBE) else {
            eprintln!("no IPv4 default route: skipped");
            return;
        };
        let host = HostAddrs::with_snapshot(true, Snapshot::default(), None);
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
        assert_eq!(host.refreshes(), 1);
        assert!(host.is_host(lan_source), "the refresh read the interfaces");
        assert!(host.lan().is_some());
    }

    /// A destination's route verdict is probed once and kept: a change the
    /// snapshot does not see stays unseen for it until a routing message
    /// (any route, a host route too, which does not refresh) or a refresh
    /// drops the verdicts.
    #[test]
    fn a_route_verdict_is_kept_until_a_route_or_the_snapshot_changes() {
        let mut fds = [0; 2];
        assert_eq!(
            unsafe { libc::socketpair(libc::AF_UNIX, libc::SOCK_DGRAM, 0, fds.as_mut_ptr()) },
            0
        );
        let (ours, theirs) =
            unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) };
        unsafe {
            let fl = libc::fcntl(ours.as_raw_fd(), libc::F_GETFL, 0);
            libc::fcntl(ours.as_raw_fd(), libc::F_SETFL, fl | libc::O_NONBLOCK);
        }
        let host = HostAddrs::with_snapshot(true, Snapshot::default(), Some(ours));
        host.refresh();
        if host.lan().is_none() {
            eprintln!("no IPv4 default route: skipped");
            return;
        }
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
        assert_eq!(host.routes_known(), 1);
        // The LAN moves without a refresh: the kept verdict still answers.
        host.snap.write().unwrap().lan = Some("none0".into());
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
        // A host route's RTM_ADD drops the verdicts without a refresh.
        let at = std::mem::offset_of!(libc::rt_msghdr, rtm_flags);
        let mut add = vec![0u8; std::mem::size_of::<libc::rt_msghdr>()];
        add[2] = 5;
        add[3] = RTM_ADD;
        add[at..at + 4].copy_from_slice(&(libc::RTF_UP | libc::RTF_HOST).to_ne_bytes());
        unsafe { libc::send(theirs.as_raw_fd(), add.as_ptr().cast(), add.len(), 0) };
        let before = host.refreshes();
        assert!(!host.on_route_readable(), "a host route does not refresh");
        assert_eq!(host.refreshes(), before);
        assert_eq!(host.routes_known(), 0);
        assert_eq!(
            host.route_refusal(DEFAULT_ROUTE_PROBE, 443),
            Some(HostRefusal::HostNetwork),
            "probed again against the moved LAN"
        );
        host.refresh();
        assert_eq!(host.routes_known(), 0, "a refresh drops them too");
        assert_eq!(host.route_refusal(DEFAULT_ROUTE_PROBE, 443), None);
    }

    /// Route messages that may move the default route refresh; ARP
    /// entries, clones and host routes (every new LAN neighbour) do not.
    #[test]
    fn a_route_message_refreshes_unless_it_is_a_host_route() {
        let at = std::mem::offset_of!(libc::rt_msghdr, rtm_flags);
        let msg = |ty: u8, flags: i32| {
            let mut m = vec![0u8; std::mem::size_of::<libc::rt_msghdr>()];
            m[2] = 5;
            m[3] = ty;
            m[at..at + 4].copy_from_slice(&flags.to_ne_bytes());
            m
        };
        let gateway = libc::RTF_UP | libc::RTF_GATEWAY | libc::RTF_STATIC;
        for ty in [RTM_ADD, RTM_DELETE, RTM_CHANGE] {
            assert!(route_message_changes_addresses(&msg(ty, gateway)), "{ty}");
            for f in [libc::RTF_HOST, libc::RTF_LLINFO, libc::RTF_WASCLONED] {
                assert!(
                    !route_message_changes_addresses(&msg(ty, gateway | f)),
                    "{ty} {f:#x}"
                );
            }
        }
        assert!(route_message_changes_addresses(&[0, 0, 5, RTM_ADD]));
        assert!(!route_message_changes_addresses(&msg(
            libc::RTM_GET as u8,
            gateway
        )));
    }

    #[test]
    fn the_snapshot_holds_every_interface_address() {
        let addrs = enumerate_host_ipv4().expect("getifaddrs");
        assert!(addrs.contains(&Ipv4Addr::LOCALHOST), "{addrs:?}");
        if let Some(ip) = a_local_address() {
            assert!(addrs.contains(&ip));
        }
        let guard = HostAddrs::new(true);
        assert!(guard.is_host(Ipv4Addr::LOCALHOST));
        assert!(!guard.is_host(Ipv4Addr::new(1, 1, 1, 1)));
        assert!(!guard.is_host(Ipv4Addr::new(10, 42, 0, 1)));
        assert!(
            guard.route_fd().is_some(),
            "an unprivileged process opens a routing socket"
        );
        let allowed = HostAddrs::new(false);
        assert!(
            !allowed.is_host(Ipv4Addr::LOCALHOST),
            "host reach allowed refuses nothing"
        );
        assert!(allowed.route_fd().is_none());
    }

    #[test]
    fn a_broadcast_address_of_a_local_subnet_is_the_host() {
        let addrs = enumerate_host_ipv4().unwrap();
        let mut ifap: *mut libc::ifaddrs = std::ptr::null_mut();
        assert_eq!(unsafe { libc::getifaddrs(&mut ifap) }, 0);
        let mut p = ifap;
        while !p.is_null() {
            let ifa = unsafe { &*p };
            if sockaddr_ipv4(ifa.ifa_addr).is_some()
                && ifa.ifa_flags & (libc::IFF_BROADCAST as u32) != 0
                && let Some(b) = sockaddr_ipv4(ifa.ifa_dstaddr)
            {
                assert!(addrs.contains(&b), "{b} missing from {addrs:?}");
            }
            p = ifa.ifa_next;
        }
        unsafe { libc::freeifaddrs(ifap) };
    }

    /// The refresh follows the interfaces: a snapshot that lacks an address
    /// (one added after it was taken) learns it from a routing message, and
    /// one that holds an address gone since forgets it.
    #[test]
    fn a_routing_change_refreshes_the_snapshot() {
        let guard = HostAddrs::with_addrs(true, vec![Ipv4Addr::new(198, 51, 100, 7)], None);
        assert!(guard.is_host(Ipv4Addr::new(198, 51, 100, 7)));
        assert!(
            !guard.is_host(Ipv4Addr::LOCALHOST),
            "stale: lo0's address is not in it yet"
        );
        // A real routing socket with a message on it: an RTM_NEWADDR the
        // test writes to the other end of a socket pair.
        let mut fds = [0; 2];
        assert_eq!(
            unsafe { libc::socketpair(libc::AF_UNIX, libc::SOCK_DGRAM, 0, fds.as_mut_ptr()) },
            0
        );
        let (ours, theirs) =
            unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) };
        unsafe {
            let fl = libc::fcntl(ours.as_raw_fd(), libc::F_GETFL, 0);
            libc::fcntl(ours.as_raw_fd(), libc::F_SETFL, fl | libc::O_NONBLOCK);
        }
        let guard = HostAddrs::with_addrs(true, vec![Ipv4Addr::new(198, 51, 100, 7)], Some(ours));
        // RTM_GET (a `route get` anywhere on the Mac) changes nothing.
        let get = [0x10u8, 0x00, 5, 0x4];
        unsafe { libc::send(theirs.as_raw_fd(), get.as_ptr().cast(), get.len(), 0) };
        assert!(!guard.on_route_readable());
        assert!(guard.is_host(Ipv4Addr::new(198, 51, 100, 7)));
        let newaddr = [0x14u8, 0x00, 5, RTM_NEWADDR];
        unsafe {
            libc::send(
                theirs.as_raw_fd(),
                newaddr.as_ptr().cast(),
                newaddr.len(),
                0,
            )
        };
        assert!(guard.on_route_readable());
        assert!(
            guard.is_host(Ipv4Addr::LOCALHOST),
            "the refresh read the interfaces"
        );
        assert!(
            !guard.is_host(Ipv4Addr::new(198, 51, 100, 7)),
            "an address gone is forgotten"
        );
        assert_eq!(guard.refreshes(), 1);
        for t in [RTM_DELADDR, RTM_IFINFO, RTM_IFINFO2] {
            assert!(route_message_changes_addresses(&[0, 0, 5, t]));
        }
        assert!(!route_message_changes_addresses(&[0, 0, 5]));
    }

    #[test]
    fn a_due_refresh_runs_only_after_its_interval() {
        let guard = HostAddrs::with_addrs(true, vec![], None);
        guard.refresh_if_due();
        assert_eq!(guard.refreshes(), 0);
        *guard.last_refresh.lock().unwrap() = Instant::now() - PERIODIC_REFRESH;
        guard.refresh_if_due();
        assert_eq!(guard.refreshes(), 1);
        assert!(guard.is_host(Ipv4Addr::LOCALHOST));
    }

    /// The socket check needs no snapshot: a connection to any local address
    /// has that address as its source, a remote one does not.
    #[test]
    fn a_socket_to_this_mac_has_its_destination_as_source() {
        let mut locals = vec![Ipv4Addr::LOCALHOST];
        locals.extend(a_local_address());
        for ip in locals {
            let ln = TcpListener::bind(SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, 0)).unwrap();
            let port = ln.local_addr().unwrap().port();
            let s = std::net::TcpStream::connect(SocketAddrV4::new(ip, port)).unwrap();
            assert!(reaches_self(s.as_raw_fd(), ip), "tcp {ip}");
            let u = UdpSocket::bind("0.0.0.0:0").unwrap();
            u.connect(SocketAddrV4::new(ip, port)).unwrap();
            assert!(reaches_self(u.as_raw_fd(), ip), "udp {ip}");
        }
        // 0.0.0.0 connects to loopback.
        let u = UdpSocket::bind("0.0.0.0:0").unwrap();
        u.connect("0.0.0.0:9").unwrap();
        assert!(reaches_self(u.as_raw_fd(), Ipv4Addr::UNSPECIFIED));
        // A remote destination (a UDP connect sends nothing).
        let u = UdpSocket::bind("0.0.0.0:0").unwrap();
        if u.connect("192.0.2.1:9").is_ok() {
            assert!(!reaches_self(u.as_raw_fd(), Ipv4Addr::new(192, 0, 2, 1)));
        }
    }

    #[test]
    fn refusals_are_counted_and_logged_at_most_once_per_interval() {
        let guard = HostAddrs::with_addrs(true, vec![], None);
        let metrics = crate::NetMetrics::default();
        let ip = Ipv4Addr::new(192, 168, 0, 66);
        for _ in 0..5 {
            guard.note_refused(HostRefusal::HostAddress, "tcp", ip, 5560, &metrics);
        }
        guard.note_refused(
            HostRefusal::GatewayPort,
            "udp",
            Ipv4Addr::new(10, 42, 0, 1),
            22,
            &metrics,
        );
        assert_eq!(metrics.egress_host_refused.load(Ordering::Relaxed), 5);
        assert_eq!(metrics.egress_gateway_refused.load(Ordering::Relaxed), 1);
        assert_eq!(
            guard.log.lock().unwrap().suppressed,
            5,
            "one line logged, five held back"
        );
        let line = refusal_line(HostRefusal::HostAddress, "tcp", ip, 5560, None, 5);
        assert!(line.contains("192.168.0.66:5560"), "{line}");
        assert!(line.contains("hostReach"), "{line}");
        assert!(
            line.ends_with("5 more refused since the last line"),
            "{line}"
        );
        guard.note_refused(
            HostRefusal::HostNetwork,
            "tcp",
            Ipv4Addr::new(192, 168, 139, 77),
            8080,
            &metrics,
        );
        assert_eq!(
            metrics.egress_host_network_refused.load(Ordering::Relaxed),
            1
        );
        let line = refusal_line(
            HostRefusal::HostNetwork,
            "udp",
            Ipv4Addr::new(192, 168, 139, 77),
            8080,
            Some("en0"),
            0,
        );
        assert!(
            line.contains("192.168.139.77:8080, on a network only this Mac reaches"),
            "{line}"
        );
        assert!(line.contains("another interface than en0"), "{line}");
    }
}
