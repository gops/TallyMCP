package mdns

import (
	"log"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/grandcat/zeroconf"
)

const (
	// ServiceType is the DNS-SD service type advertised on the LAN.
	ServiceType = "_tally-mcp._tcp"
	// Domain is the mDNS domain.
	Domain = "local."
)

// Config controls mDNS / ZeroConf advertisement for the TallyMCP HTTP server.
type Config struct {
	Enabled      bool
	Port         int
	Version      string
	Hostname     string // Optional override; defaults to os.Hostname().
	InstanceName string // Optional explicit instance name override.
}

// Status describes the current mDNS advertisement state for /health and diagnostics.
type Status struct {
	Enabled    bool     `json:"enabled"`
	Active     bool     `json:"active"`
	Service    string   `json:"service"`
	Domain     string   `json:"domain"`
	Instance   string   `json:"instance,omitempty"`
	Port       int      `json:"port,omitempty"`
	Interfaces []string `json:"interfaces,omitempty"`
	LastError  string   `json:"last_error,omitempty"`
}

// InterfaceCandidate pairs a network interface with its assigned addresses for testable selection.
type InterfaceCandidate struct {
	Interface net.Interface
	Addrs     []net.Addr
}

// Advertiser manages the lifecycle of a ZeroConf / mDNS service registration.
type Advertiser struct {
	mu     sync.Mutex
	server *zeroconf.Server
	status Status
}

// registerFn allows unit tests to stub out zeroconf.Register.
var registerFn = zeroconf.Register

// Start initializes and begins mDNS advertisement. Registration errors are non-fatal:
// they are logged as warnings and captured in Status().LastError.
func Start(cfg Config) *Advertiser {
	adv := &Advertiser{
		status: Status{
			Enabled: cfg.Enabled,
			Service: ServiceType,
			Domain:  Domain,
			Port:    cfg.Port,
		},
	}

	if !cfg.Enabled {
		log.Printf("[INFO] mDNS advertisement is disabled.")
		return adv
	}

	if cfg.Port <= 0 {
		adv.status.LastError = "invalid HTTP port for mDNS advertisement"
		log.Printf("[WARN] mDNS advertisement skipped: %s (port=%d)", adv.status.LastError, cfg.Port)
		return adv
	}

	instance := strings.TrimSpace(cfg.InstanceName)
	if instance == "" {
		host := strings.TrimSpace(cfg.Hostname)
		if host == "" {
			if h, err := os.Hostname(); err == nil {
				host = h
			}
		}
		instance = BuildInstanceName(host)
	}
	adv.status.Instance = instance

	txt := BuildTXTRecords(cfg.Version)
	ifaces := DiscoverInterfaces()

	srv, err := registerFn(instance, ServiceType, Domain, cfg.Port, txt, ifaces)
	if err != nil && len(ifaces) > 0 {
		log.Printf("[WARN] mDNS registration on filtered interfaces failed (%v); retrying on all interfaces...", err)
		ifaces = nil
		srv, err = registerFn(instance, ServiceType, Domain, cfg.Port, txt, nil)
	}
	if err != nil {
		adv.status.LastError = err.Error()
		log.Printf("[WARN] mDNS advertisement failed (continuing without mDNS): %v", err)
		return adv
	}

	ifaceNames := make([]string, 0, len(ifaces))
	for _, iface := range ifaces {
		ifaceNames = append(ifaceNames, iface.Name)
	}

	adv.server = srv
	adv.status.Active = true
	adv.status.Interfaces = ifaceNames

	if len(ifaceNames) > 0 {
		log.Printf("[INFO] mDNS advertising %s.%s as %q on port %d (interfaces: %s)",
			ServiceType, Domain, instance, cfg.Port, strings.Join(ifaceNames, ", "))
	} else {
		log.Printf("[INFO] mDNS advertising %s.%s as %q on port %d (all available interfaces)",
			ServiceType, Domain, instance, cfg.Port)
	}

	return adv
}

// Status returns a thread-safe snapshot of the advertiser's state.
func (a *Advertiser) Status() Status {
	if a == nil {
		return Status{
			Enabled: false,
			Service: ServiceType,
			Domain:  Domain,
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	st := a.status
	if len(a.status.Interfaces) > 0 {
		st.Interfaces = append([]string(nil), a.status.Interfaces...)
	}
	return st
}

// Shutdown cleanly unregisters the mDNS service and stops the responder. Safe to call multiple times.
func (a *Advertiser) Shutdown() {
	if a == nil {
		return
	}
	a.mu.Lock()
	srv := a.server
	a.server = nil
	a.status.Active = false
	a.mu.Unlock()

	if srv != nil {
		srv.Shutdown()
		log.Printf("[INFO] mDNS advertisement stopped.")
	}
}

// BuildInstanceName builds the DNS-SD instance name "TallyMCP-<hostname>" (or "TallyMCP" fallback).
func BuildInstanceName(hostname string) string {
	clean := strings.TrimSpace(hostname)
	clean = strings.TrimSuffix(clean, ".")
	if strings.HasSuffix(strings.ToLower(clean), ".local") {
		clean = clean[:len(clean)-len(".local")]
	}
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return "TallyMCP"
	}
	// Replace whitespace with hyphens so the instance name stays clean and readable.
	clean = strings.Join(strings.Fields(clean), "-")
	name := "TallyMCP-" + clean
	// DNS-SD instance labels must be at most 63 bytes.
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-.")
	}
	if name == "" || name == "TallyMCP-" {
		return "TallyMCP"
	}
	return name
}

// BuildTXTRecords returns the DNS-SD TXT records advertising version and HTTP endpoints.
func BuildTXTRecords(version string) []string {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "unknown"
	}
	return []string{
		"version=" + v,
		"health=/health",
		"sse=/sse",
		"mcp=/mcp",
	}
}

// DiscoverInterfaces enumerates host network interfaces and selects active, multicast-capable IPv4 LAN adapters.
// Returns nil when no candidate matches, signaling zeroconf to fall back to all interfaces.
func DiscoverInterfaces() []net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		log.Printf("[WARN] mDNS could not enumerate network interfaces (%v); falling back to all interfaces", err)
		return nil
	}

	candidates := make([]InterfaceCandidate, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		candidates = append(candidates, InterfaceCandidate{
			Interface: iface,
			Addrs:     addrs,
		})
	}
	return SelectMulticastIPv4Interfaces(candidates)
}

// SelectMulticastIPv4Interfaces prefers active, up, multicast-capable, non-loopback IPv4 interfaces,
// skipping known virtual/tunnel adapters when real LAN adapters are available.
// Falls back to virtual IPv4 multicast interfaces if no physical ones exist, or nil (all interfaces) if none match.
func SelectMulticastIPv4Interfaces(candidates []InterfaceCandidate) []net.Interface {
	var preferred []net.Interface
	var fallback []net.Interface

	for _, c := range candidates {
		flags := c.Interface.Flags
		if flags&net.FlagUp == 0 || flags&net.FlagMulticast == 0 {
			continue
		}
		if flags&net.FlagLoopback != 0 || flags&net.FlagPointToPoint != 0 {
			continue
		}
		if !hasUsableIPv4(c.Addrs) {
			continue
		}

		if IsVirtualInterfaceName(c.Interface.Name) {
			fallback = append(fallback, c.Interface)
		} else {
			preferred = append(preferred, c.Interface)
		}
	}

	if len(preferred) > 0 {
		return preferred
	}
	if len(fallback) > 0 {
		return fallback
	}
	return nil
}

func hasUsableIPv4(addrs []net.Addr) bool {
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		if ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() || ip4.IsUnspecified() {
			continue
		}
		return true
	}
	return false
}

// IsVirtualInterfaceName identifies common virtual, container, VPN, and tunnel adapter names.
func IsVirtualInterfaceName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}

	substrings := []string{
		"vethernet",
		"hyper-v",
		"vmware",
		"vmnet",
		"virtualbox",
		"vbox",
		"host-only",
		"docker",
		"tailscale",
		"wireguard",
		"zerotier",
		"hamachi",
		"npcap",
		"teredo",
		"isatap",
		"loopback",
		"bluetooth",
		"wsl",
		"radmin",
		"nordlynx",
		"openvpn",
	}
	for _, sub := range substrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}

	prefixes := []string{
		"veth",
		"br-",
		"virbr",
		"cni",
		"flannel",
		"calico",
		"podman",
		"utun",
		"tun",
		"tap",
		"wg",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}

	return false
}
