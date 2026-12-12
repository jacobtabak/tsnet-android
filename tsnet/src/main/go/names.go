package tsnet

// The proxy's index of the network map's peers by MagicDNS name, kept up to date from the node's notifications (the
// IPN bus), so a dial by name is a lookup in memory rather than a status built from the whole node each time.

import (
	"net/netip"
	"strings"
	"sync"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/tsaddr"
	"tailscale.com/tailcfg"
)

// peerNames maps the network map's peers by their whole MagicDNS name (lower case, no trailing dot) to their Tailscale
// addresses. Only whole names: the machine name alone could be a node shared in from another tailnet, and the name on
// a peer's certificate is the whole one anyway.
type peerNames struct {
	mu     sync.Mutex
	byID   map[tailcfg.NodeID]namedPeer
	byName map[string]tailcfg.NodeID
}

type namedPeer struct {
	name string
	ips  []netip.Addr
}

func canonicalName(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

// lookUp gives the addresses of the peer called name (already canonical), nil when none is.
func (p *peerNames) lookUp(name string) []netip.Addr {
	p.mu.Lock()
	defer p.mu.Unlock()
	id, ok := p.byName[name]
	if !ok {
		return nil
	}
	return p.byID[id].ips
}

// seed starts over from a status's peers (the bus's first notification, which describes the network map as it is).
func (p *peerNames) seed(st *ipnstate.Status) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byID, p.byName = nil, nil
	if st == nil {
		return
	}
	for _, ps := range st.Peer {
		p.setLocked(ps.NodeID, ps.DNSName, ps.TailscaleIPs)
	}
}

// changed takes in peers added or replaced, and removed (a whole new network map comes as both: every peer it has,
// and every one it no longer has).
func (p *peerNames) changed(nodes []*tailcfg.Node, removed []tailcfg.NodeID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range removed {
		p.deleteLocked(id)
	}
	for _, n := range nodes {
		var ips []netip.Addr
		for _, pfx := range n.Addresses {
			if pfx.IsSingleIP() && tsaddr.IsTailscaleIP(pfx.Addr()) {
				ips = append(ips, pfx.Addr())
			}
		}
		p.setLocked(n.ID, n.Name, ips)
	}
}

// clear forgets every peer: the node has left its tailnet (signed out, stopped), and a new network map will name them
// again.
func (p *peerNames) clear() { p.seed(nil) }

func (p *peerNames) setLocked(id tailcfg.NodeID, name string, ips []netip.Addr) {
	p.deleteLocked(id)
	name = canonicalName(name)
	if name == "" || len(ips) == 0 {
		return
	}
	if p.byID == nil {
		p.byID, p.byName = map[tailcfg.NodeID]namedPeer{}, map[string]tailcfg.NodeID{}
	}
	p.byID[id] = namedPeer{name: name, ips: ips}
	p.byName[name] = id
}

func (p *peerNames) deleteLocked(id tailcfg.NodeID) {
	old, ok := p.byID[id]
	if !ok {
		return
	}
	delete(p.byID, id)
	if p.byName[old.name] == id {
		delete(p.byName, old.name)
	}
}
