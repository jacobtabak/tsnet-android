//go:build android

// Package tsnet runs a Tailscale node inside an Android app's own process (Tailscale's tsnet: WireGuard and a
// TCP/IP stack in user space), so the app reaches its tailnet without the Tailscale app or a VPN.
//
// The app talks to the tailnet through a SOCKS5 proxy on the device's loopback interface: its HTTP client sends
// tailnet addresses through it and everything else directly. The proxy reaches tailnet addresses only, and only for
// whoever has its password: every app on the device can reach the loopback interface.
//
// Built for Android with gomobile (the tsnet module's Gradle build, GomobileBind); the API sticks to the types
// gomobile can bind. From Java and Kotlin it's io.github.jacobtabak.tsnet: Tsnet.start, Node, Listener.
package tsnet

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	// Makes tsnet work as an Android app process: Android denies apps the netlink socket that net.Interfaces needs,
	// and has no /etc/resolv.conf. It reports an interface found by routing a UDP socket, and fixes name resolution.
	_ "tailscale.com/feature/androidbin"
	"tailscale.com/ipn"
	"tailscale.com/net/netmon"
	"tailscale.com/net/socks5"
	"tailscale.com/net/tsaddr"
	tailscale "tailscale.com/tsnet"
)

// How long a connection through the proxy waits for the node to be running (it may still be starting).
const dialTimeout = 15 * time.Second

// How often a connection arriving before the node's backend has started checks on it (it takes about a second).
const backendPoll = 50 * time.Millisecond

// How long signing out waits for Tailscale's control server to hear that the device is leaving.
const logoutTimeout = 10 * time.Second

// Listener hears whenever the node's state may have changed (it started, joined, connected, failed to join…); the
// app then reads Status. Called on one of the node's goroutines: it must return quickly.
type Listener interface {
	Changed()
}

// Node is the app's tailnet node and its loopback proxy.
type Node struct {
	srv   *tailscale.Server
	proxy net.Listener
	// Stops watch.
	stopWatching context.CancelFunc

	mu sync.Mutex
	// The backend's last error since it was last running (a refused auth key, say), for Status.
	lastError string
}

// Start brings the node up in the background and opens the proxy at once (connections wait for the node).
//
// dir keeps the node's identity: it joins the tailnet once and is a member from then on. authKey is only used to
// join; with none, the node waits for someone to sign in at the URL Status reports. The proxy takes only connections
// that sign in with proxyUser and proxyPassword. listener hears of every change until the node is closed.
func Start(dir, hostname, authKey, proxyUser, proxyPassword string, listener Listener) (*Node, error) {
	if proxyUser == "" || proxyPassword == "" {
		return nil, fmt.Errorf("the tailnet proxy needs a user name and password")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	srv := &tailscale.Server{
		Dir:      filepath.Join(dir, "tsnet"),
		Hostname: hostname,
		AuthKey:  authKey,
		UserLogf: log.Printf, // to logcat (gomobile sends Go's log there)
	}
	if err := srv.Start(); err != nil {
		return nil, fmt.Errorf("starting the tailnet node: %w", err)
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		srv.Close()
		return nil, err
	}
	watching, stopWatching := context.WithCancel(context.Background())
	n := &Node{srv: srv, proxy: proxy, stopWatching: stopWatching}
	socks := &socks5.Server{Logf: log.Printf, Dialer: n.dialTailnet, Username: proxyUser, Password: proxyPassword}
	go socks.Serve(proxy)
	go n.watch(watching, listener)
	return n, nil
}

// watch follows the backend's notifications (the IPN bus, as the Tailscale app does) and tells listener of each
// one that may change Status: its state, its own addresses (SelfChange), its sign-in URL, an error. It also keeps
// the errors for Status: when the node can't join (the control server refused the auth key), that's said only once,
// here, and the state just stays NeedsLogin.
func (n *Node) watch(ctx context.Context, listener Listener) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		log.Printf("tsnet: no local client to watch: %v", err)
		return
	}
	watcher, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
	if err != nil {
		log.Printf("tsnet: can't watch the node: %v", err)
		return
	}
	defer watcher.Close()
	for {
		note, err := watcher.Next()
		if err != nil {
			return // closed
		}
		n.mu.Lock()
		if note.ErrMessage != nil {
			n.lastError = *note.ErrMessage
		}
		if note.State != nil && *note.State == ipn.Running {
			n.lastError = ""
		}
		n.mu.Unlock()
		if note.State != nil || note.SelfChange != nil || note.LoginFinished != nil || note.BrowseToURL != nil || note.ErrMessage != nil {
			listener.Changed()
		}
	}
}

// dialTailnet connects to an address on the tailnet, and nowhere else.
func (n *Node) dialTailnet(ctx context.Context, network, address string) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return nil, fmt.Errorf("tsnet proxy: %q is not an IP address and port", address)
	}
	if !tsaddr.IsTailscaleIP(addrPort.Addr()) {
		return nil, fmt.Errorf("tsnet proxy: %v is not on the tailnet", addrPort.Addr())
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if err := n.awaitBackend(ctx); err != nil {
		return nil, err
	}
	return n.srv.Dial(ctx, network, address)
}

// awaitBackend waits for the node's backend to have started. Dial waits while the node is Starting, but refuses
// at once in the moment before that (NoState), which is when the app's first request arrives.
func (n *Node) awaitBackend(ctx context.Context) error {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	for {
		st, err := lc.StatusWithoutPeers(ctx)
		if err != nil {
			return err
		}
		if st.BackendState != ipn.NoState.String() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backendPoll):
		}
	}
}

// ProxyPort is the loopback port of the SOCKS5 proxy into the tailnet.
func (n *Node) ProxyPort() int {
	return n.proxy.Addr().(*net.TCPAddr).Port
}

// Status describes the node as JSON: {"state":"Running","authUrl":"…","ips":["100.…"],"health":["…"],"error":"…"}.
// state is Tailscale's: NoState, NeedsLogin (sign in at authUrl), NeedsMachineAuth (approve it in the admin
// console), Starting, Running, Stopped. error is why it last failed to join, if it did.
func (n *Node) Status() (string, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return "", err
	}
	out := struct {
		State   string   `json:"state"`
		AuthURL string   `json:"authUrl,omitempty"`
		IPs     []string `json:"ips"`
		Health  []string `json:"health"`
		Error   string   `json:"error,omitempty"`
	}{State: st.BackendState, AuthURL: st.AuthURL, IPs: []string{}, Health: st.Health}
	n.mu.Lock()
	out.Error = n.lastError
	n.mu.Unlock()
	for _, ip := range st.TailscaleIPs {
		out.IPs = append(out.IPs, ip.String())
	}
	if out.Health == nil {
		out.Health = []string{}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// NetworkChanged tells the node that Android's default network changed (Wi-Fi to mobile data and back, or lost),
// so it moves its connections to the new one at once. Tailscale built for Android only looks for changes itself
// every 10 minutes, counting on the app to say; until then its connections stay on a network that's gone.
//
// ifName is the new default network's interface (wlan0, rmnet0…), "" when there's none; gateway is its default
// gateway's address, "" if it has none.
func (n *Node) NetworkChanged(ifName, gateway string) {
	netmon.UpdateLastKnownDefaultRouteInterface(ifName)
	netmon.UpdateLastKnownDefaultGateway(gateway)
	if mon, ok := n.srv.Sys().NetMon.GetOK(); ok {
		mon.InjectEvent()
	}
}

// Logout takes this device off the tailnet for good (someone signed out of the app): it gives up its key, so the
// tailnet won't take it back without a new one, and stops. The app can then delete the node's directory.
func (n *Node) Logout() error {
	defer n.Close()
	lc, err := n.srv.LocalClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), logoutTimeout)
	defer cancel()
	return lc.Logout(ctx)
}

// Close stops the proxy and takes the node off the tailnet until it's started again.
func (n *Node) Close() error {
	n.stopWatching()
	n.proxy.Close()
	return n.srv.Close()
}
