package tsnet

import (
	"net"
	"net/netip"
	"testing"

	"tailscale.com/net/netmon"
)

// state is netmon's view of the network with what the node reports and the default route the app said, built as
// netmon builds it on Android (the default route's name is the one NetworkChanged gives it).
func state(defaultRoute string, ifs []netmon.Interface) *netmon.State {
	s := &netmon.State{
		Interface:             map[string]netmon.Interface{},
		InterfaceIPs:          map[string][]netip.Prefix{},
		DefaultRouteInterface: defaultRoute,
	}
	for _, i := range ifs {
		s.Interface[i.Name] = i
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			p, _ := netip.ParsePrefix(a.String())
			s.InterfaceIPs[i.Name] = append(s.InterfaceIPs[i.Name], p)
			s.HaveV4 = s.HaveV4 || p.Addr().Is4()
		}
	}
	return s
}

func addr(cidr string) net.Addr {
	_, n, _ := net.ParseCIDR(cidr)
	ip, _, _ := net.ParseCIDR(cidr)
	n.IP = ip
	return n
}

func TestSwitchingNetworksRebinds(t *testing.T) {
	wifi := state("wlan0", interfacesNamed("wlan0", []net.Addr{addr("192.168.1.20/32")}))
	mobile := state("rmnet0", interfacesNamed("rmnet0", []net.Addr{addr("10.20.30.40/32")}))
	cd, err := netmon.NewChangeDelta(wifi, mobile, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if !cd.RebindLikelyRequired {
		t.Errorf("Wi-Fi to mobile data: no rebind (%+v)", cd)
	}
}

// The bug this replaces: androidbin's stand-in interface ("android") never matched the default route's real name,
// so netmon never thought the network viable and never rebound.
func TestStandInInterfaceNeverRebound(t *testing.T) {
	wifi := state("wlan0", interfacesNamed("", []net.Addr{addr("192.168.1.20/32")}))
	mobile := state("rmnet0", interfacesNamed("", []net.Addr{addr("10.20.30.40/32")}))
	cd, err := netmon.NewChangeDelta(wifi, mobile, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if cd.RebindLikelyRequired {
		t.Error("the stand-in rebinds after all: this test no longer shows the bug")
	}
}

func TestNoNetworkReportsNoInterfaces(t *testing.T) {
	setDefaultInterface("")
	t.Cleanup(func() { defaultInterface.known = false })
	ifs, err := interfaces()
	if err != nil || len(ifs) != 0 {
		t.Fatalf("no network: %v, %v; want none", ifs, err)
	}
	if state("", ifs).AnyInterfaceUp() {
		t.Error("no network, but netmon sees an interface up")
	}
}

func TestInterfaceIsTheDefaultRoutes(t *testing.T) {
	ifs := interfacesNamed("wlan0", []net.Addr{addr("192.168.1.20/32")})
	if len(ifs) != 1 || ifs[0].Name != "wlan0" || !ifs[0].IsUp() {
		t.Fatalf("got %+v, want wlan0, up", ifs)
	}
	if got := interfacesNamed("wlan0", nil); len(got) != 0 {
		t.Errorf("no address (no route out): got %+v, want none", got)
	}
}
