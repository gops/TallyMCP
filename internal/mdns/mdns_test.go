package mdns

import (
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/grandcat/zeroconf"
)

func TestBuildInstanceName(t *testing.T) {
	tests := []struct {
		hostname string
		want     string
	}{
		{"OFFICE-PC", "TallyMCP-OFFICE-PC"},
		{"office-pc.local", "TallyMCP-office-pc"},
		{"office-pc.local.", "TallyMCP-office-pc"},
		{"  Accounts Server  ", "TallyMCP-Accounts-Server"},
		{"", "TallyMCP"},
		{"   ", "TallyMCP"},
		{".local", "TallyMCP"},
		{strings.Repeat("a", 80), "TallyMCP-" + strings.Repeat("a", 63-len("TallyMCP-"))},
	}

	for _, tc := range tests {
		if got := BuildInstanceName(tc.hostname); got != tc.want {
			t.Errorf("BuildInstanceName(%q) = %q, want %q", tc.hostname, got, tc.want)
		}
	}
}

func TestBuildTXTRecords(t *testing.T) {
	got := BuildTXTRecords("v1.0.30")
	want := []string{
		"version=v1.0.30",
		"health=/health",
		"sse=/sse",
		"mcp=/mcp",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BuildTXTRecords(v1.0.30) = %v, want %v", got, want)
	}

	gotEmpty := BuildTXTRecords("")
	if gotEmpty[0] != "version=unknown" {
		t.Errorf("expected version=unknown for empty version, got %v", gotEmpty)
	}
}

func TestIsVirtualInterfaceName(t *testing.T) {
	physical := []string{"Ethernet", "Ethernet 2", "Wi-Fi", "Local Area Connection", "eth0", "enp3s0", "wlan0", "en0"}
	for _, name := range physical {
		if IsVirtualInterfaceName(name) {
			t.Errorf("expected %q to be treated as physical interface", name)
		}
	}

	virtual := []string{
		"vEthernet (Default Switch)",
		"vEthernet (WSL)",
		"VMware Network Adapter VMnet8",
		"VirtualBox Host-Only Network",
		"docker0",
		"br-9a1b2c3d",
		"veth12345",
		"Tailscale",
		"WireGuard Tunnel",
		"wg0",
		"tun0",
		"utun3",
		"Loopback Pseudo-Interface 1",
		"Bluetooth Network Connection",
	}
	for _, name := range virtual {
		if !IsVirtualInterfaceName(name) {
			t.Errorf("expected %q to be treated as virtual interface", name)
		}
	}
}

func ipv4Net(cidr string) net.Addr {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	ip, _, _ := net.ParseCIDR(cidr)
	ipNet.IP = ip
	return ipNet
}

func TestSelectMulticastIPv4Interfaces(t *testing.T) {
	upMcast := net.FlagUp | net.FlagMulticast

	lanIface := InterfaceCandidate{
		Interface: net.Interface{Index: 1, Name: "Ethernet", Flags: upMcast},
		Addrs:     []net.Addr{ipv4Net("192.168.1.25/24")},
	}
	wifiIface := InterfaceCandidate{
		Interface: net.Interface{Index: 2, Name: "Wi-Fi", Flags: upMcast},
		Addrs:     []net.Addr{ipv4Net("192.168.1.26/24")},
	}
	vethIface := InterfaceCandidate{
		Interface: net.Interface{Index: 3, Name: "vEthernet (WSL)", Flags: upMcast},
		Addrs:     []net.Addr{ipv4Net("172.24.0.1/20")},
	}
	downIface := InterfaceCandidate{
		Interface: net.Interface{Index: 4, Name: "Ethernet 2", Flags: net.FlagMulticast},
		Addrs:     []net.Addr{ipv4Net("192.168.2.10/24")},
	}
	loopbackIface := InterfaceCandidate{
		Interface: net.Interface{Index: 5, Name: "lo", Flags: upMcast | net.FlagLoopback},
		Addrs:     []net.Addr{ipv4Net("127.0.0.1/8")},
	}
	linkLocalOnly := InterfaceCandidate{
		Interface: net.Interface{Index: 6, Name: "Ethernet 3", Flags: upMcast},
		Addrs:     []net.Addr{ipv4Net("169.254.10.20/16")},
	}
	ipv6Only := InterfaceCandidate{
		Interface: net.Interface{Index: 7, Name: "Ethernet 4", Flags: upMcast},
		Addrs:     []net.Addr{ipv4Net("fe80::1/64")},
	}

	// 1. Prefers real LAN adapters and skips down/loopback/link-local/IPv6-only/virtual
	selected := SelectMulticastIPv4Interfaces([]InterfaceCandidate{
		downIface, loopbackIface, linkLocalOnly, ipv6Only, vethIface, lanIface, wifiIface,
	})
	if len(selected) != 2 || selected[0].Name != "Ethernet" || selected[1].Name != "Wi-Fi" {
		t.Fatalf("expected [Ethernet, Wi-Fi], got %+v", selected)
	}

	// 2. Falls back to virtual IPv4 multicast adapter if no physical adapter exists
	fallback := SelectMulticastIPv4Interfaces([]InterfaceCandidate{downIface, loopbackIface, vethIface})
	if len(fallback) != 1 || fallback[0].Name != "vEthernet (WSL)" {
		t.Fatalf("expected fallback [vEthernet (WSL)], got %+v", fallback)
	}

	// 3. Falls back to nil (all interfaces) if nothing matches
	if none := SelectMulticastIPv4Interfaces([]InterfaceCandidate{downIface, loopbackIface, linkLocalOnly, ipv6Only}); none != nil {
		t.Fatalf("expected nil fallback when no usable interface exists, got %+v", none)
	}
}

func TestStartDisabledAndNonFatalError(t *testing.T) {
	// 1. Disabled mode never calls registerFn
	origRegister := registerFn
	t.Cleanup(func() { registerFn = origRegister })

	called := false
	registerFn = func(instance, service, domain string, port int, text []string, ifaces []net.Interface) (*zeroconf.Server, error) {
		called = true
		return nil, errors.New("should not be called")
	}

	disabled := Start(Config{Enabled: false, Port: 8080, Version: "v1.0.30"})
	if called {
		t.Fatalf("registerFn should not be called when mDNS is disabled")
	}
	st := disabled.Status()
	if st.Enabled || st.Active || st.Service != ServiceType || st.Domain != Domain {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
	disabled.Shutdown() // safe no-op

	// 2. Registration failure is non-fatal and recorded in Status().LastError
	attempts := 0
	var capturedInstance, capturedService, capturedDomain string
	var capturedPort int
	var capturedTXT []string
	registerFn = func(instance, service, domain string, port int, text []string, ifaces []net.Interface) (*zeroconf.Server, error) {
		attempts++
		capturedInstance = instance
		capturedService = service
		capturedDomain = domain
		capturedPort = port
		capturedTXT = append([]string(nil), text...)
		return nil, errors.New("multicast bind failed")
	}

	failed := Start(Config{Enabled: true, Port: 8081, Version: "v1.0.30", Hostname: "TALLY-BOX"})
	if attempts == 0 {
		t.Fatalf("expected registerFn to be attempted")
	}
	if capturedInstance != "TallyMCP-TALLY-BOX" || capturedService != "_tally-mcp._tcp" || capturedDomain != "local." || capturedPort != 8081 {
		t.Fatalf("unexpected registration params: instance=%q service=%q domain=%q port=%d", capturedInstance, capturedService, capturedDomain, capturedPort)
	}
	wantTXT := []string{"version=v1.0.30", "health=/health", "sse=/sse", "mcp=/mcp"}
	if !reflect.DeepEqual(capturedTXT, wantTXT) {
		t.Fatalf("unexpected TXT records: got %v, want %v", capturedTXT, wantTXT)
	}

	fst := failed.Status()
	if !fst.Enabled || fst.Active || fst.Instance != "TallyMCP-TALLY-BOX" || fst.LastError == "" {
		t.Fatalf("unexpected failed status: %+v", fst)
	}
	failed.Shutdown()
}
