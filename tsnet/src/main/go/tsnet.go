//go:build android

// Package tsnet runs a Tailscale node inside an Android app's own process (Tailscale's tsnet: WireGuard and a
// TCP/IP stack in user space), so the app reaches its tailnet without the Tailscale app or a VPN.
//
// The app talks to the tailnet through a SOCKS5 proxy on the device's loopback interface: its HTTP client sends
// tailnet addresses through it and everything else directly. The proxy reaches peers on the tailnet only, over TCP,
// through WireGuard, and only for whoever has its password: every app on the device can reach the loopback interface.
//
// Built for Android with gomobile (the tsnet module's Gradle build, GomobileBind); the API sticks to the types
// gomobile can bind. From Java and Kotlin it's io.github.jacobtabak.tsnet: Tsnet.start, Node, Listener.
package tsnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	// Makes tsnet work as an Android app process: Android has no /etc/resolv.conf, and denies apps the netlink socket
	// that net.Interfaces needs (the node reports its interfaces itself: interfaces.go).
	_ "tailscale.com/feature/androidbin"
	"tailscale.com/ipn"
	"tailscale.com/net/netmon"
	"tailscale.com/net/socks5"
	"tailscale.com/net/tsdial"
	tailscale "tailscale.com/tsnet"
)

// How long signing out waits for Tailscale's control server to hear that the device is leaving.
const logoutTimeout = 10 * time.Second

// How long Status waits for the node to answer.
const statusTimeout = 5 * time.Second

// Listener hears whenever the node's state may have changed (it started, joined, connected, failed to join…); the
// app then reads Status. It's called on one of the node's goroutines, and may be called before Start has returned, so
// it mustn't need the Node; it must return quickly, and never throw (gomobile can't hand an exception back to Go).
type Listener interface {
	Changed()
}

// errNotStarted is what a Node not made by Start answers (gomobile gives Java a public constructor for it).
var errNotStarted = errors.New("tsnet: the node wasn't made by Tsnet.start")

// The node reports the device's interfaces itself, once per process (interfaces.go).
var registerInterfaces = sync.OnceFunc(func() { netmon.RegisterInterfaceGetter(interfaces) })

// Node is the app's tailnet node and its loopback proxy.
type Node struct {
	srv   *tailscale.Server
	proxy net.Listener
	// Stops watch.
	stopWatching context.CancelFunc

	// The network map's peers by name, for the proxy; kept by watch.
	names peerNames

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
		return nil, errors.New("tsnet: the proxy needs a user name and password")
	}
	if listener == nil {
		return nil, errors.New("tsnet: no listener")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	registerInterfaces()
	srv := &tailscale.Server{
		Dir:      filepath.Join(dir, "tsnet"),
		Hostname: hostname,
		AuthKey:  authKey,
		UserLogf: log.Printf, // to logcat (gomobile sends Go's log there)
	}
	if err := srv.Start(); err != nil {
		return nil, fmt.Errorf("tsnet: starting the node: %w", err)
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		srv.Close()
		return nil, err
	}
	watching, stopWatching := context.WithCancel(context.Background())
	n := &Node{srv: srv, proxy: proxy, stopWatching: stopWatching}
	socks := &socks5.Server{
		Logf: log.Printf,
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialThroughTunnel(ctx, n, network, address)
		},
		Username: proxyUser,
		Password: proxyPassword,
	}
	go socks.Serve(newProxyListener(proxy))
	go n.watch(watching, listener)
	return n, nil
}

// watch follows the backend's notifications (the IPN bus, as the Tailscale app does) and tells listener of each
// one that may change Status: its state, its own addresses (SelfChange), its sign-in URL, an error. It also keeps
// the errors for Status: when the node can't join (the control server refused the auth key), that's said only once,
// here, and the state just stays NeedsLogin. And it keeps the proxy's index of peers by name: the first notification
// has the network map's peers, and later ones each peer added, changed or removed (a new network map is all of them).
// Patches to a peer (online, endpoints) can't change its name or addresses, so they're asked for only to keep them
// from coming as whole peers.
func (n *Node) watch(ctx context.Context, listener Listener) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		log.Printf("tsnet: no local client to watch: %v", err)
		return
	}
	watcher, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState|ipn.NotifyInitialStatus|ipn.NotifyPeerChanges|ipn.NotifyPeerPatches)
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
		if note.InitialStatus != nil {
			n.names.seed(note.InitialStatus)
		}
		if len(note.PeersChanged) > 0 || len(note.PeersRemoved) > 0 {
			n.names.changed(note.PeersChanged, note.PeersRemoved)
		}
		if note.State != nil {
			n.names.stateChanged(*note.State == ipn.Running, *note.State == ipn.Starting || *note.State == ipn.Running)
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

// The proxy's tunnel (proxy.go): tsnet's dialer, asked only whether an address is a peer and to dial it through
// WireGuard (netstack), never the rest of what it does with an address.

func (n *Node) dialer() (*tsdial.Dialer, bool) {
	return n.srv.Sys().Dialer.GetOK()
}

func (n *Node) isPeer(ip netip.Addr) bool {
	d, ok := n.dialer()
	return ok && d.UseNetstackForIP != nil && d.UseNetstackForIP(ip)
}

func (n *Node) dialPeer(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	d, ok := n.dialer()
	if !ok || d.NetstackDialTCP == nil {
		return nil, errors.New("tsnet proxy: the node can't dial yet")
	}
	return d.NetstackDialTCP(ctx, dst)
}

func (n *Node) running(ctx context.Context) (bool, error) {
	lc, err := n.srv.LocalClient()
	if err != nil {
		return false, err
	}
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil {
		return false, err
	}
	return st.BackendState == ipn.Running.String(), nil
}

// peerNamed reads the index watch keeps: a lookup in memory, never a status built from the node.
func (n *Node) peerNamed(name string) (ips []netip.Addr, running bool) { return n.names.lookUp(name) }

// ProxyPort is the loopback port of the SOCKS5 proxy into the tailnet (0 for a Node not made by Start).
func (n *Node) ProxyPort() int {
	if n.proxy == nil {
		return 0
	}
	return n.proxy.Addr().(*net.TCPAddr).Port
}

// Status describes the node as JSON: {"state":"Running","authUrl":"…","ips":["100.…"],"health":["…"],"error":"…"}.
// state is Tailscale's: NoState, NeedsLogin (sign in at authUrl), NeedsMachineAuth (approve it in the admin
// console), Starting, Running, Stopped. error is why it last failed to join, if it did.
func (n *Node) Status() (string, error) {
	if n.srv == nil {
		return "", errNotStarted
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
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
	setDefaultInterface(ifName)
	netmon.UpdateLastKnownDefaultRouteInterface(ifName)
	netmon.UpdateLastKnownDefaultGateway(gateway)
	if n.srv == nil {
		return
	}
	if mon, ok := n.srv.Sys().NetMon.GetOK(); ok {
		mon.InjectEvent()
	}
}

// Logout takes this device off the tailnet for good (someone signed out of the app): it gives up its key, so the
// tailnet won't take it back without a new one, and stops. The app can then delete the node's directory.
func (n *Node) Logout() error {
	if n.srv == nil {
		return errNotStarted
	}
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
	if n.srv == nil {
		return errNotStarted
	}
	n.stopWatching()
	n.proxy.Close()
	return n.srv.Close()
}
