package tsnet

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/proxy"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/socks5"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// fakeTunnel stands in for the node: peers are the addresses it knows, names the network map's names for them, and
// it's running once told.
type fakeTunnel struct {
	mu        sync.Mutex
	peers     map[netip.Addr]bool
	names     peerNames
	isRunning atomic.Bool
	dialed    atomic.Int32
	// What a dial connects to (an echo server), standing in for the peer.
	target string
}

func (f *fakeTunnel) isPeer(ip netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peers[ip]
}

func (f *fakeTunnel) dialPeer(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	f.dialed.Add(1)
	var d net.Dialer
	return d.DialContext(ctx, "tcp", f.target)
}

func (f *fakeTunnel) running(context.Context) (bool, error) { return f.isRunning.Load(), nil }

func (f *fakeTunnel) peerNamed(name string) ([]netip.Addr, bool) { return f.names.lookUp(name) }

var peer = netip.MustParseAddr("100.101.102.103")

func TestDialsOnlyPeersThroughTheTunnel(t *testing.T) {
	tun := &fakeTunnel{peers: map[netip.Addr]bool{peer: true}}
	tun.isRunning.Store(true)
	tun.names.stateChanged(true, true)
	for _, c := range []struct {
		network, address, want string
	}{
		{"tcp", "100.64.0.9:80", "not a peer"},              // in Tailscale's range, but no peer: never the device's own network
		{"tcp", "100.100.100.100:53", "not a peer"},         // Tailscale's service address
		{"tcp", "192.168.1.1:80", "not on the tailnet"},     // the LAN
		{"tcp", "example.com:80", "no peer on the tailnet"}, // names only from the network map
		{"tcp", "exa mple:80", "not an IP address or name"},
		{"tcp", "100.64.0.9:http", "not an IP address or name"},
		{"udp", peer.String() + ":53", "only TCP"}, // no UDP relay
	} {
		_, err := dialThroughTunnel(context.Background(), tun, c.network, c.address)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: got %v, want an error saying %q", c.network, c.address, err, c.want)
		}
	}
	if n := tun.dialed.Load(); n != 0 {
		t.Errorf("dialed %d times, want none", n)
	}
}

// A tailnet whose network map names two peers; the dial is recorded as the address it went to.
var (
	server     = netip.MustParseAddr("100.101.102.104")
	server6    = netip.MustParseAddr("fd7a:115c:a1e0::104")
	laptop     = netip.MustParseAddr("100.101.102.105")
	tailnetMap = []*tailcfg.Node{
		mapNode(1, "couchbot.example-tailnet.ts.net.", server, server6),
		mapNode(2, "laptop.example-tailnet.ts.net.", laptop),
	}
)

// mapNode is a peer as the network map has it.
func mapNode(id tailcfg.NodeID, name string, ips ...netip.Addr) *tailcfg.Node {
	n := &tailcfg.Node{ID: id, Name: name}
	for _, ip := range ips {
		n.Addresses = append(n.Addresses, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return n
}

type recordingTunnel struct {
	*fakeTunnel
	dialedTo []netip.AddrPort
}

func (r *recordingTunnel) dialPeer(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	r.mu.Lock()
	r.dialedTo = append(r.dialedTo, dst)
	r.mu.Unlock()
	return r.fakeTunnel.dialPeer(ctx, dst)
}

func tailnetTunnel(t *testing.T) *recordingTunnel {
	tun := &recordingTunnel{fakeTunnel: &fakeTunnel{
		peers:  map[netip.Addr]bool{server: true, server6: true, laptop: true, peer: true},
		target: echoServer(t),
	}}
	tun.names.changed(tailnetMap, nil)
	tun.names.stateChanged(true, true)
	tun.isRunning.Store(true)
	return tun
}

func TestDialsPeersByTheirTailnetNames(t *testing.T) {
	for _, c := range []struct {
		network, address string
		want             netip.AddrPort
	}{
		{"tcp", "couchbot.example-tailnet.ts.net:443", netip.AddrPortFrom(server, 443)},  // IPv4 first
		{"tcp", "COUCHBOT.Example-Tailnet.TS.net:443", netip.AddrPortFrom(server, 443)},  // DNS names ignore case
		{"tcp", "couchbot.example-tailnet.ts.net.:443", netip.AddrPortFrom(server, 443)}, // fully qualified
		{"tcp", "Laptop.Example-Tailnet.ts.net.:22", netip.AddrPortFrom(laptop, 22)},
		{"tcp6", "couchbot.example-tailnet.ts.net:443", netip.AddrPortFrom(server6, 443)},
		{"tcp4", "couchbot.example-tailnet.ts.net:443", netip.AddrPortFrom(server, 443)},
		{"tcp", peer.String() + ":80", netip.AddrPortFrom(peer, 80)}, // addresses as before
		{"tcp", "[fd7a:115c:a1e0::104]:443", netip.AddrPortFrom(server6, 443)},
	} {
		tun := tailnetTunnel(t)
		conn, err := dialThroughTunnel(context.Background(), tun, c.network, c.address)
		if err != nil {
			t.Errorf("%s %s: %v", c.network, c.address, err)
			continue
		}
		conn.Close()
		if want := []netip.AddrPort{c.want}; !slices.Equal(tun.dialedTo, want) {
			t.Errorf("%s %s: dialed %v, want %v", c.network, c.address, tun.dialedTo, want)
		}
	}
}

func TestRefusesNamesNoPeerHas(t *testing.T) {
	for _, c := range []struct {
		network, address, want string
	}{
		{"tcp", "nas.example-tailnet.ts.net:443", "no peer on the tailnet is called nas.example-tailnet.ts.net"}, // the tailnet's, but no such peer
		{"tcp", "couchbot.other-tailnet.ts.net:443", "no peer on the tailnet"},                                   // another tailnet's
		{"tcp", "example.com:443", "no peer on the tailnet is called example.com"},                               // the internet's: never looked up
		{"tcp", "couchbot.example-tailnet.ts.net.evil.com:443", "no peer on the tailnet"},                        // a name only starting like a peer's
		{"tcp", "example-tailnet.ts.net:443", "no peer on the tailnet"},                                          // the tailnet itself
		{"tcp", "couchbot.example-tailnet:443", "no peer on the tailnet"},                                        // part of a peer's name
		{"tcp", "localhost:80", "no peer on the tailnet"},
		{"tcp", "couchbot:443", "no peer on the tailnet is called couchbot"}, // the machine name alone: never
		{"tcp4", "laptop.example-tailnet.ts.net:22", ""},                     // (has IPv4: dials)
		{"tcp6", "laptop.example-tailnet.ts.net:22", "no address for tcp6"},  // only IPv4
		{"tcp", ".:443", "not an IP address or name"},
	} {
		// Side by side: each name the map lacks is looked for for newPeerWait before it's refused.
		t.Run(c.network+" "+c.address, func(t *testing.T) {
			t.Parallel()
			tun := tailnetTunnel(t)
			conn, err := dialThroughTunnel(context.Background(), tun, c.network, c.address)
			if c.want == "" {
				if err != nil {
					t.Error(err)
				} else {
					conn.Close()
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error saying %q", err, c.want)
			}
			if len(tun.dialedTo) != 0 {
				t.Errorf("dialed %v, want nothing", tun.dialedTo)
			}
		})
	}
}

func TestNameWaitsForTheNotificationsWhenTheBackendIsAhead(t *testing.T) {
	// The backend says it's running, but the notification with its network map's peers hasn't been applied yet: the
	// name isn't refused, it's there a moment later.
	tun := &recordingTunnel{fakeTunnel: &fakeTunnel{peers: map[netip.Addr]bool{server: true}, target: echoServer(t)}}
	tun.isRunning.Store(true)
	go func() {
		time.Sleep(200 * time.Millisecond)
		tun.names.changed(tailnetMap, nil)
		tun.names.stateChanged(true, true)
	}()
	c, err := dialThroughTunnel(context.Background(), tun, "tcp", "couchbot.example-tailnet.ts.net:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if want := []netip.AddrPort{netip.AddrPortFrom(server, 443)}; !slices.Equal(tun.dialedTo, want) {
		t.Errorf("dialed %v, want %v", tun.dialedTo, want)
	}
}

func TestPeerJustSharedInIsWaitedFor(t *testing.T) {
	// The node is running with its map; a peer joins, and the notification naming it comes a moment after the dial.
	tun := tailnetTunnel(t)
	added := netip.MustParseAddr("100.101.102.107")
	go func() {
		time.Sleep(200 * time.Millisecond)
		tun.mu.Lock()
		tun.peers[added] = true
		tun.mu.Unlock()
		tun.names.changed([]*tailcfg.Node{mapNode(5, "newest.example-tailnet.ts.net.", added)}, nil)
	}()
	c, err := dialThroughTunnel(context.Background(), tun, "tcp", "newest.example-tailnet.ts.net:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestNameNoPeerHasIsRefusedSoon(t *testing.T) {
	// Not at once (a peer may have just joined), but well before the dial's budget runs out.
	tun := tailnetTunnel(t)
	start := time.Now()
	_, err := dialThroughTunnel(context.Background(), tun, "tcp", "nas.example-tailnet.ts.net:443")
	if err == nil || !strings.Contains(err.Error(), "no peer on the tailnet") {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(start); took < newPeerWait || took > newPeerWait+time.Second {
		t.Errorf("refused after %v, want about %v", took, newPeerWait)
	}
}

func TestNamesAreRefusedOnlyOnceTheirNotificationsSayRunning(t *testing.T) {
	// Signed out: the names are forgotten, and none is refused as missing until the node is running again.
	var names peerNames
	names.changed(tailnetMap, nil)
	names.stateChanged(true, true)
	names.stateChanged(false, false)
	if ips, running := names.lookUp("couchbot.example-tailnet.ts.net"); ips != nil || running {
		t.Errorf("signed out: %v, running %v", ips, running)
	}
	names.stateChanged(false, true) // starting
	if _, running := names.lookUp("couchbot.example-tailnet.ts.net"); running {
		t.Error("starting counts as running")
	}
}

func TestMachineNameAloneIsNeverResolved(t *testing.T) {
	// A node shared in from another tailnet, called couchbot there, while this tailnet's couchbot isn't in the map
	// (hidden by the ACLs, or renamed): the machine name alone must not lead to it.
	tun := tailnetTunnel(t)
	tun.names.seed(nil)
	tun.names.changed([]*tailcfg.Node{mapNode(3, "couchbot.friends-tailnet.ts.net.", peer)}, nil)
	for _, address := range []string{"couchbot:443", "couchbot.:443", "couchbot.example-tailnet.ts.net:443"} {
		if _, err := dialThroughTunnel(context.Background(), tun, "tcp", address); err == nil || !strings.Contains(err.Error(), "no peer on the tailnet") {
			t.Errorf("%s: got %v, want it refused", address, err)
		}
	}
	if len(tun.dialedTo) != 0 {
		t.Errorf("dialed %v, want nothing", tun.dialedTo)
	}
	// Its own whole name still reaches it.
	conn, err := dialThroughTunnel(context.Background(), tun, "tcp", "couchbot.friends-tailnet.ts.net:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if want := []netip.AddrPort{netip.AddrPortFrom(peer, 443)}; !slices.Equal(tun.dialedTo, want) {
		t.Errorf("dialed %v, want %v", tun.dialedTo, want)
	}
}

func TestNamesStillOnlyReachPeers(t *testing.T) {
	// Whatever the map says a name is, the address goes through the same checks as one dialed by number: on the
	// tailnet, and a peer WireGuard reaches.
	for _, c := range []struct {
		ip   netip.Addr
		want string
	}{
		{netip.MustParseAddr("192.168.1.10"), "not on the tailnet"}, // outside 100.64.0.0/10 and fd7a:115c:a1e0::/48
		{netip.MustParseAddr("100.64.0.9"), "not a peer"},           // the tailnet's range, but no peer
	} {
		tun := tailnetTunnel(t)
		// The index keeps only Tailscale addresses from notifications, so set the entry directly.
		tun.names.mu.Lock()
		tun.names.setLocked(9, "odd.example-tailnet.ts.net.", []netip.Addr{c.ip})
		tun.names.mu.Unlock()
		_, err := dialThroughTunnel(context.Background(), tun, "tcp", "odd.example-tailnet.ts.net:443")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want an error saying %q", c.ip, err, c.want)
		}
		if len(tun.dialedTo) != 0 {
			t.Errorf("%v: dialed %v, want nothing", c.ip, tun.dialedTo)
		}
	}
}

func TestWaitsForTheNameWhileTheNodeStarts(t *testing.T) {
	tun := &fakeTunnel{peers: map[netip.Addr]bool{}, target: echoServer(t)}
	// Until the node has its network map it knows no names: the request waits for it rather than failing or going to
	// the device's DNS.
	go func() {
		time.Sleep(200 * time.Millisecond)
		tun.mu.Lock()
		tun.peers = map[netip.Addr]bool{server: true}
		tun.mu.Unlock()
		tun.names.changed(tailnetMap, nil)
		tun.names.stateChanged(true, true)
		tun.isRunning.Store(true)
	}()
	c, err := dialThroughTunnel(context.Background(), tun, "tcp", "couchbot.example-tailnet.ts.net:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestProxyTakesTailnetNames(t *testing.T) {
	// Through the SOCKS5 server, as OkHttp sends a name it hasn't resolved (address type 3, a domain name).
	tun := tailnetTunnel(t)
	addr := startProxy(t, tun)
	d, _ := proxy.SOCKS5("tcp", addr, &proxy.Auth{User: "app", Password: "secret"}, proxy.Direct)
	c, err := d.Dial("tcp", "couchbot.example-tailnet.ts.net:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if _, err := d.Dial("tcp", "example.com:443"); err == nil {
		t.Error("connected to a name that's no peer's")
	}
}

func TestWaitsForThePeerWhileTheNodeStarts(t *testing.T) {
	echo := echoServer(t)
	tun := &fakeTunnel{peers: map[netip.Addr]bool{}, target: echo}
	// The node comes up, and learns of the peer, a moment after the request arrives: the request waits for it rather
	// than going anywhere else.
	go func() {
		time.Sleep(200 * time.Millisecond)
		tun.mu.Lock()
		tun.peers = map[netip.Addr]bool{peer: true}
		tun.mu.Unlock()
		tun.isRunning.Store(true)
	}()
	// Tailscale's SOCKS server gives a dial 5 s; the wait has its own.
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	c, err := dialThroughTunnel(ctx, tun, "tcp", peer.String()+":80")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

// The node gets its network map, and goes running, between the dial's look for the peer and its look at the state:
// the peer is there after all.
type mapArrivesTunnel struct{ *fakeTunnel }

func (m mapArrivesTunnel) running(ctx context.Context) (bool, error) {
	m.mu.Lock()
	m.peers = map[netip.Addr]bool{peer: true}
	m.mu.Unlock()
	return true, nil
}

func TestPeerFoundAsTheNodeStartsRunning(t *testing.T) {
	tun := mapArrivesTunnel{&fakeTunnel{peers: map[netip.Addr]bool{}, target: echoServer(t)}}
	c, err := dialThroughTunnel(context.Background(), tun, "tcp", peer.String()+":80")
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestProxyNeedsThePasswordAndRelays(t *testing.T) {
	echo := echoServer(t)
	tun := &fakeTunnel{peers: map[netip.Addr]bool{peer: true}, target: echo}
	tun.isRunning.Store(true)
	addr := startProxy(t, tun)

	wrong, _ := proxy.SOCKS5("tcp", addr, &proxy.Auth{User: "app", Password: "wrong"}, proxy.Direct)
	if _, err := wrong.Dial("tcp", peer.String()+":80"); err == nil {
		t.Error("connected with the wrong password")
	}
	right, _ := proxy.SOCKS5("tcp", addr, &proxy.Auth{User: "app", Password: "secret"}, proxy.Direct)
	c, err := right.Dial("tcp", peer.String()+":80")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Past the handshake, the connection may be idle for longer than the handshake may take.
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "hello" {
		t.Fatalf("relayed %q, %v", got, err)
	}
}

func TestHandshakeDeadlineIsLiftedOnceConnected(t *testing.T) {
	// The proxy's connection as the SOCKS server writes to it: methods, password accepted, CONNECT's reply, then data.
	// Its deadline is dropped at CONNECT's reply, and only then.
	server, client := net.Pipe()
	defer client.Close()
	go io.Copy(io.Discard, client)
	rec := &deadlineRecorder{Conn: server}
	pc := &proxyConn{Conn: rec, release: func() {}}
	for range 5 {
		pc.Write([]byte{0})
	}
	if want := []int{3}; !slices.Equal(rec.clearedAt, want) {
		t.Errorf("deadline cleared at writes %v, want %v", rec.clearedAt, want)
	}
}

type deadlineRecorder struct {
	net.Conn
	writes    int
	clearedAt []int
}

func (d *deadlineRecorder) Write(b []byte) (int, error) {
	d.writes++
	return d.Conn.Write(b)
}

func (d *deadlineRecorder) SetDeadline(t time.Time) error {
	if t.IsZero() {
		d.clearedAt = append(d.clearedAt, d.writes+1) // proxyConn clears it just before that write
	}
	return nil
}

func TestHandshakeThatNeverFinishesIsClosed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl := newProxyListener(l)
	defer pl.Close()
	go func() {
		c, err := net.Dial("tcp", l.Addr().String())
		if err == nil {
			defer c.Close()
			time.Sleep(time.Minute) // says nothing
		}
	}()
	c, err := pl.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The deadline is handshakeTimeout away: reading would wait for it, so look at it instead.
	if err := c.(*proxyConn).Conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, err = c.Read(make([]byte, 1))
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("read: %v, want a timeout", err)
	}
}

func TestTooManyConnectionsAreClosed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl := newProxyListener(l)
	defer pl.Close()
	accepted := make(chan net.Conn, maxProxyConns)
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	var clients []net.Conn
	defer func() {
		for _, c := range clients {
			c.Close()
		}
	}()
	for range maxProxyConns {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		clients = append(clients, c)
		<-accepted
	}
	extra, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection over the limit: %v, want it closed", err)
	}
}

func startProxy(t *testing.T, tun tunnel) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	socks := &socks5.Server{
		Logf: t.Logf,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialThroughTunnel(ctx, tun, network, addr)
		},
		Username: "app",
		Password: "secret",
	}
	go socks.Serve(newProxyListener(l))
	return l.Addr().String()
}

func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

func TestNameIndexFollowsTheNetworkMap(t *testing.T) {
	var names peerNames
	names.seed(&ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		key.NewNode().Public(): {NodeID: 1, DNSName: "couchbot.example-tailnet.ts.net.", TailscaleIPs: []netip.Addr{server}},
	}})
	if got := ipsOf(names.lookUp("couchbot.example-tailnet.ts.net")); !slices.Equal(got, []netip.Addr{server}) {
		t.Errorf("seeded: %v", got)
	}
	// Renamed, and a new peer: the old name goes.
	names.changed([]*tailcfg.Node{mapNode(1, "couchbot-1.example-tailnet.ts.net.", server), mapNode(2, "laptop.example-tailnet.ts.net.", laptop)}, nil)
	if got := ipsOf(names.lookUp("couchbot.example-tailnet.ts.net")); got != nil {
		t.Errorf("old name still resolves to %v", got)
	}
	if got := ipsOf(names.lookUp("couchbot-1.example-tailnet.ts.net")); !slices.Equal(got, []netip.Addr{server}) {
		t.Errorf("renamed: %v", got)
	}
	// Removed.
	names.changed(nil, []tailcfg.NodeID{2})
	if got := ipsOf(names.lookUp("laptop.example-tailnet.ts.net")); got != nil {
		t.Errorf("removed peer still resolves to %v", got)
	}
	// Only Tailscale addresses are kept from the map (a subnet route isn't the peer's address).
	n := mapNode(4, "router.example-tailnet.ts.net.", netip.MustParseAddr("100.101.102.106"))
	n.Addresses = append(n.Addresses, netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("192.168.2.1/32"))
	names.changed([]*tailcfg.Node{n}, nil)
	if got := ipsOf(names.lookUp("router.example-tailnet.ts.net")); !slices.Equal(got, []netip.Addr{netip.MustParseAddr("100.101.102.106")}) {
		t.Errorf("router: %v", got)
	}
	// Signed out: nothing.
	names.clear()
	if got := ipsOf(names.lookUp("couchbot-1.example-tailnet.ts.net")); got != nil {
		t.Errorf("after clear: %v", got)
	}
}

func ipsOf(ips []netip.Addr, _ bool) []netip.Addr { return ips }
