package tsnet

// The device's network as Tailscale's network monitor (netmon) sees it.
//
// Android doesn't let apps list interfaces (net.Interfaces needs the netlink socket it denies them). Without help,
// netmon gets feature/androidbin's stand-in: one interface named "android". But NetworkChanged tells netmon the default
// route's real interface ("wlan0", "rmnet0"), which then isn't in the list, so netmon never thought the network
// viable, and a switch from Wi-Fi to mobile data never counted as major: no rebind, and the node's connections
// stayed on the network that had gone. So the node reports the interface the app says is the default, by that name,
// with the addresses its traffic goes out from; and none while there's no network, which netmon takes as every
// link down.

import (
	"net"
	"net/netip"
	"sync"
	"time"

	"tailscale.com/net/netmon"
)

// The default network's interface as the app last said ("" for none yet, or no network).
var defaultInterface struct {
	sync.Mutex
	name  string
	known bool // the app has said, at least once
}

func setDefaultInterface(name string) {
	defaultInterface.Lock()
	defer defaultInterface.Unlock()
	defaultInterface.name = name
	defaultInterface.known = true
}

// interfaces is the list netmon reads (netmon.RegisterInterfaceGetter).
func interfaces() ([]netmon.Interface, error) {
	defaultInterface.Lock()
	name, known := defaultInterface.name, defaultInterface.known
	defaultInterface.Unlock()
	if known && name == "" {
		return nil, nil // no network
	}
	return interfacesNamed(name, outboundAddrs()), nil
}

// interfacesNamed is the one interface the device's traffic goes out on: up, named as the app says (androidbin's
// "android" until it has), with those addresses. None without an address: there's no route out.
func interfacesNamed(name string, addrs []net.Addr) []netmon.Interface {
	if len(addrs) == 0 {
		return nil
	}
	if name == "" {
		name = "android"
	}
	return []netmon.Interface{{
		Interface: &net.Interface{
			Index: 1,
			MTU:   1500,
			Name:  name,
			Flags: net.FlagUp | net.FlagRunning,
		},
		AltAddrs: addrs,
	}}
}

// outboundAddrs are the addresses the kernel sends from to the internet, IPv4 and IPv6, as androidbin finds them:
// connecting a UDP socket picks a route and a source address without sending anything.
func outboundAddrs() []net.Addr {
	var addrs []net.Addr
	if ip, ok := outboundIP("udp4", "8.8.8.8:53"); ok {
		addrs = append(addrs, &net.IPNet{IP: ip.AsSlice(), Mask: net.CIDRMask(32, 32)})
	}
	if ip, ok := outboundIP("udp6", "[2001:4860:4860::8888]:53"); ok {
		addrs = append(addrs, &net.IPNet{IP: ip.AsSlice(), Mask: net.CIDRMask(128, 128)})
	}
	return addrs
}

func outboundIP(network, addr string) (netip.Addr, bool) {
	d := net.Dialer{Timeout: 2 * time.Second}
	c, err := d.Dial(network, addr)
	if err != nil {
		return netip.Addr{}, false
	}
	defer c.Close()
	ua, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return netip.Addr{}, false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsUnspecified() {
		return netip.Addr{}, false
	}
	return ip, true
}
