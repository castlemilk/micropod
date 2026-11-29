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
//! Two layers:
//! - A snapshot of every IPv4 address of every interface (`getifaddrs`), read
//!   at start, again whenever the kernel's routing socket reports an address
//!   or interface change (a laptop changing networks, a VPN coming up), and
//!   every `PERIODIC_REFRESH` in case a notification was lost. A destination
//!   in it is refused before any socket is made.
//! - The connected socket itself: the kernel picks a source address equal to
//!   the destination for every local address (and a loopback one for
//!   `0.0.0.0`), so `reaches_self` catches an address added after the last
//!   snapshot, before the guest's handshake completes or a datagram is sent.
//!
//! Not covered, because nothing here can tell them apart from another host:
//! the Mac's own public address reached back through the LAN router (NAT
//! hairpin), and other machines on the LAN (kept reachable on purpose: jobs
//! use LAN registries and caches). IPv6 is not forwarded by egress at all.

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
}

#[derive(Default)]
struct RefusalLog {
    last: Option<Instant>,
    suppressed: u64,
}

/// The Mac's own IPv4 addresses, kept current, and the policy that refuses
/// guest connections to them.
pub struct HostAddrs {
    refuse: bool,
    v4: RwLock<Vec<Ipv4Addr>>,
    last_refresh: Mutex<Instant>,
    route: Option<OwnedFd>,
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

    /// A fixed snapshot and no routing socket (tests).
    pub fn with_addrs(refuse: bool, addrs: Vec<Ipv4Addr>, route: Option<OwnedFd>) -> Self {
        Self {
            refuse,
            v4: RwLock::new(addrs),
            last_refresh: Mutex::new(Instant::now()),
            route,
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
        self.refuse && self.v4.read().unwrap().contains(&ip)
    }

    /// The current snapshot (sorted).
    pub fn snapshot(&self) -> Vec<Ipv4Addr> {
        self.v4.read().unwrap().clone()
    }

    /// Snapshots taken since start.
    pub fn refreshes(&self) -> u64 {
        self.refreshes.load(Ordering::Relaxed)
    }

    /// Read the Mac's addresses again. A failed `getifaddrs` keeps the last
    /// snapshot (the socket check still applies).
    pub fn refresh(&self) {
        if !self.refuse {
            return;
        }
        *self.last_refresh.lock().unwrap() = Instant::now();
        if let Some(addrs) = enumerate_host_ipv4() {
            self.replace(addrs);
        }
    }

    /// Install `addrs` as the snapshot.
    pub fn replace(&self, mut addrs: Vec<Ipv4Addr>) {
        addrs.sort_unstable();
        addrs.dedup();
        *self.v4.write().unwrap() = addrs;
        self.refreshes.fetch_add(1, Ordering::Relaxed);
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

    /// Drain the routing socket; refresh when any message says an address or
    /// interface changed, or messages were lost. Returns whether it refreshed.
    pub fn on_route_readable(&self) -> bool {
        let Some(fd) = self.route_fd() else {
            return false;
        };
        let mut changed = false;
        let mut buf = [0u8; 2048];
        loop {
            let rc = unsafe { libc::recv(fd, buf.as_mut_ptr().cast(), buf.len(), 0) };
            if rc > 0 {
                changed |= route_message_changes_addresses(&buf[..rc as usize]);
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
        eprintln!("{}", refusal_line(kind, proto, ip, port, more));
    }
}

/// The console line for one refusal; `more` refusals were not logged since
/// the previous line.
pub fn refusal_line(kind: HostRefusal, proto: &str, ip: Ipv4Addr, port: u16, more: u64) -> String {
    let what = match kind {
        HostRefusal::HostAddress => format!(
            "refused a guest {proto} connection to {ip}:{port}, an address of this Mac: \
             containers do not reach the Mac's own services (machine.json hostReach)"
        ),
        HostRefusal::GatewayPort => format!(
            "refused a guest {proto} connection to the host gateway {ip}:{port}: \
             the gateway forwards only DNS and machine.json allowHostPorts"
        ),
    };
    if more > 0 {
        format!("[micropod-vmm] egress: {what}; {more} more refused since the last line")
    } else {
        format!("[micropod-vmm] egress: {what}")
    }
}

/// Whether one routing socket message reports an address or interface
/// change. Every message starts with `rtm_msglen` (u16), `rtm_version`,
/// `rtm_type`.
pub fn route_message_changes_addresses(msg: &[u8]) -> bool {
    msg.len() >= 4 && matches!(msg[3], RTM_NEWADDR | RTM_DELADDR | RTM_IFINFO | RTM_IFINFO2)
}

/// Every IPv4 address of every interface, and the broadcast address of each
/// broadcast-capable one (a datagram to it is delivered to this Mac too).
/// None when `getifaddrs` fails.
pub fn enumerate_host_ipv4() -> Option<Vec<Ipv4Addr>> {
    let mut ifap: *mut libc::ifaddrs = std::ptr::null_mut();
    if unsafe { libc::getifaddrs(&mut ifap) } != 0 {
        return None;
    }
    let mut out = Vec::with_capacity(16);
    let mut p = ifap;
    while !p.is_null() {
        let ifa = unsafe { &*p };
        if let Some(ip) = sockaddr_ipv4(ifa.ifa_addr) {
            out.push(ip);
            if ifa.ifa_flags & (libc::IFF_BROADCAST as u32) != 0
                && let Some(bcast) = sockaddr_ipv4(ifa.ifa_dstaddr)
            {
                out.push(bcast);
            }
        }
        p = ifa.ifa_next;
    }
    unsafe { libc::freeifaddrs(ifap) };
    out.sort_unstable();
    out.dedup();
    Some(out)
}

fn sockaddr_ipv4(sa: *const libc::sockaddr) -> Option<Ipv4Addr> {
    if sa.is_null() || unsafe { (*sa).sa_family } as i32 != libc::AF_INET {
        return None;
    }
    let sin = unsafe { &*(sa as *const libc::sockaddr_in) };
    Some(Ipv4Addr::from(u32::from_be(sin.sin_addr.s_addr)))
}

/// Whether the connected (or connecting) socket `fd` goes to this Mac
/// itself: for every local destination the kernel chooses a source address
/// equal to it, and a loopback one for an unspecified destination. A socket
/// whose source cannot be read is not judged here (the snapshot check
/// already ran).
pub fn reaches_self(fd: RawFd, dst: Ipv4Addr) -> bool {
    let mut sin: libc::sockaddr_in = unsafe { std::mem::zeroed() };
    let mut len = std::mem::size_of::<libc::sockaddr_in>() as libc::socklen_t;
    let rc =
        unsafe { libc::getsockname(fd, (&mut sin as *mut libc::sockaddr_in).cast(), &mut len) };
    if rc != 0 || sin.sin_family as i32 != libc::AF_INET {
        return false;
    }
    let local = Ipv4Addr::from(u32::from_be(sin.sin_addr.s_addr));
    local == dst || local.is_loopback()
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
        let line = refusal_line(HostRefusal::HostAddress, "tcp", ip, 5560, 5);
        assert!(line.contains("192.168.0.66:5560"), "{line}");
        assert!(line.contains("hostReach"), "{line}");
        assert!(
            line.ends_with("5 more refused since the last line"),
            "{line}"
        );
    }
}
