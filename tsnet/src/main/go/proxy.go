package tsnet

// The loopback SOCKS5 proxy's own rules, apart from the node so they can be tested off Android: what it dials and how,
// and how long and how many connections it lets in. Every app on the device can reach the loopback interface.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/net/tsaddr"
)

// How long a connection through the proxy waits for its peer: the node may still be starting, and until it has its
// network map it knows no peers. Tailscale's SOCKS server gives a dial only 5 s, so the wait has a context of its own.
const dialTimeout = 15 * time.Second

// How often a waiting connection looks again (the node takes about a second to come up).
const peerPoll = 50 * time.Millisecond

// How long a name a running node's network map lacks is looked for before it's refused: a peer that has just joined
// is named by a notification that can arrive a moment after its address works.
const newPeerWait = 500 * time.Millisecond

// How long a connection has to sign in and ask for its address (and wait for it, dialTimeout): one that doesn't is
// closed, so connections that never finish can't pile up.
const handshakeTimeout = dialTimeout + 10*time.Second

// The most connections the proxy holds at once; more are closed as they arrive, so the app's file descriptors can't be
// used up through it.
const maxProxyConns = 512

// tunnel is what the proxy needs of the node to dial: whether an address is a peer (WireGuard reaches it), dialing a
// peer through the tunnel, whether the node is running (once it is, an address that's no peer won't become one), and
// the addresses of the peer its network map gives a MagicDNS name, with whether the names known so far are a running
// node's (none until it has a network map).
type tunnel interface {
	isPeer(ip netip.Addr) bool
	dialPeer(ctx context.Context, dst netip.AddrPort) (net.Conn, error)
	running(ctx context.Context) (bool, error)
	peerNamed(name string) (ips []netip.Addr, running bool)
}

// dialThroughTunnel connects to a peer on the tailnet over TCP, through the tunnel and nowhere else.
//
// Not tsnet's Server.Dial: on Android, an address it has no peer for (one the ACLs hide, a removed device, the node
// still starting) goes out on the device's own network, unencrypted, and 100.64.0.0/10 is also carriers' NAT space.
//
// An address may be a peer's whole MagicDNS name (an HTTPS client sends the name, so the server's certificate can be
// checked against it). It's resolved from the node's network map alone, never the device's DNS or the internet: a
// name no peer has is refused as an address that's no peer is, and the peer's address then goes through the same
// checks as any other (on the tailnet, a peer), so the map can only ever lead to a peer.
func dialThroughTunnel(ctx context.Context, t tunnel, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("tsnet proxy: only TCP, not %s", network)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialTimeout)
	defer cancel()
	dst, err := netip.ParseAddrPort(address)
	if err != nil {
		name, port, ok := nameAndPort(address)
		if !ok {
			return nil, fmt.Errorf("tsnet proxy: %q is not an IP address or name, and port", address)
		}
		ip, err := resolvePeerName(ctx, t, network, name)
		if err != nil {
			return nil, err
		}
		dst = netip.AddrPortFrom(ip, port)
	}
	if !tsaddr.IsTailscaleIP(dst.Addr()) {
		return nil, fmt.Errorf("tsnet proxy: %v is not on the tailnet", dst.Addr())
	}
	for !t.isPeer(dst.Addr()) {
		running, err := t.running(ctx)
		if err != nil {
			return nil, err
		}
		// Looked at again once running: the node may have got its network map, and gone running, since the first look.
		if running && !t.isPeer(dst.Addr()) {
			return nil, fmt.Errorf("tsnet proxy: %v is not a peer on the tailnet", dst.Addr())
		}
		if running {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("tsnet proxy: no peer %v yet: %w", dst.Addr(), ctx.Err())
		case <-time.After(peerPoll):
		}
	}
	return t.dialPeer(ctx, dst)
}

// nameAndPort splits a host name and port, the name as MagicDNS keys it (lower case, no trailing dot). An IP address
// with a bad port, or a host that's no DNS name, isn't one.
func nameAndPort(address string) (name string, port uint16, ok bool) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return "", 0, false
	}
	p, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return "", 0, false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", 0, false
	}
	name = canonicalName(host)
	if name == "" || len(name) > 253 || strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.')
	}) {
		return "", 0, false
	}
	return name, uint16(p), true
}

// resolvePeerName finds the peer the network map calls name, waiting (as a dial to a peer's address does) while the
// node starts and has no network map yet.
//
// "Running" here is the names' own, from the notifications that fill them, not the backend's state (tunnel.running):
// the backend goes running a moment before the notification with its network map's peers has been applied, and a
// name asked for then would be refused though it's on the map. Even once the names are a running node's, a name they
// lack is looked for a little longer (newPeerWait), for a peer that has just joined or been shared in: its addresses
// may already be a peer's while the notification naming it is still on its way.
func resolvePeerName(ctx context.Context, t tunnel, network, name string) (netip.Addr, error) {
	var missingSince time.Time
	for {
		ips, running := t.peerNamed(name)
		if ips != nil {
			return addrFor(ips, network, name)
		}
		if running {
			if missingSince.IsZero() {
				missingSince = time.Now()
			} else if time.Since(missingSince) >= newPeerWait {
				return netip.Addr{}, fmt.Errorf("tsnet proxy: no peer on the tailnet is called %s", name)
			}
		} else {
			missingSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return netip.Addr{}, fmt.Errorf("tsnet proxy: no peer called %s yet: %w", name, ctx.Err())
		case <-time.After(peerPoll):
		}
	}
}

// addrFor picks the peer's address for the network ("tcp4", "tcp6", or "tcp": IPv4 if it has one).
func addrFor(ips []netip.Addr, network, name string) (netip.Addr, error) {
	var v6 netip.Addr
	for _, ip := range ips {
		switch {
		case ip.Is4() && network != "tcp6":
			return ip, nil
		case ip.Is6() && network == "tcp6":
			return ip, nil
		case ip.Is6() && !v6.IsValid() && network == "tcp":
			v6 = ip
		}
	}
	if v6.IsValid() {
		return v6, nil
	}
	return netip.Addr{}, fmt.Errorf("tsnet proxy: the peer %s has no address for %s", name, network)
}

// proxyListener lets in at most maxProxyConns connections at once, each with handshakeTimeout to finish its SOCKS5
// handshake.
type proxyListener struct {
	net.Listener
	slots chan struct{}
}

func newProxyListener(l net.Listener) *proxyListener {
	return &proxyListener{Listener: l, slots: make(chan struct{}, maxProxyConns)}
}

func (l *proxyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
		default:
			c.Close() // full
			continue
		}
		if err := c.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
			c.Close()
			<-l.slots
			continue
		}
		return &proxyConn{Conn: c, release: sync.OnceFunc(func() { <-l.slots })}, nil
	}
}

// proxyConn is a connection to the proxy: it gives its slot back when closed, and drops the handshake's deadline once
// the handshake is done.
//
// The handshake is done at the server's third write. A SOCKS5 server answers the client's methods (RFC 1928), then
// its user name and password (RFC 1929; only that method is offered, as the proxy has a password), then its
// CONNECT, after dialing; one that fails the password closes the connection instead of answering. So the third write
// is the reply to an authenticated CONNECT, and what follows is the relayed data, which may be idle for as long as
// the app likes.
type proxyConn struct {
	net.Conn
	release func()

	mu     sync.Mutex
	writes int
}

func (c *proxyConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	if c.writes == 3 {
		c.Conn.SetDeadline(time.Time{})
	}
	c.mu.Unlock()
	return c.Conn.Write(b)
}

// CloseWrite half-closes it, as the SOCKS server does when the peer has sent everything.
func (c *proxyConn) CloseWrite() error {
	if hc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return errors.New("tsnet proxy: can't half-close")
}

func (c *proxyConn) Close() error {
	c.release()
	return c.Conn.Close()
}
