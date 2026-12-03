package media

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pion/stun/v3"
)

// DefaultSTUNServers are well-known public STUN services.
const DefaultSTUNServers = "stun.l.google.com:19302, stun.cloudflare.com:3478"

// STUN performs binding requests on a socket that something else is also
// reading: the reader hands every datagram to Handle first.
type STUN struct {
	mu      sync.Mutex
	waiting map[[stun.TransactionIDSize]byte]chan *stun.Message
}

// IsSTUN reports whether a datagram is a STUN message (never true for SIP or RTP).
func IsSTUN(b []byte) bool { return len(b) >= 20 && b[0] < 4 && stun.IsMessage(b) }

// Handle consumes a datagram if it answers one of our pending queries.
func (x *STUN) Handle(data []byte) bool {
	if !IsSTUN(data) {
		return false
	}
	m := &stun.Message{Raw: append([]byte(nil), data...)}
	if m.Decode() != nil {
		return false
	}
	return x.deliver(m)
}

func (x *STUN) deliver(m *stun.Message) bool {
	x.mu.Lock()
	ch := x.waiting[m.TransactionID]
	x.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- m:
	default:
	}
	return true
}

// Query asks server for the public address of conn.
func (x *STUN) Query(conn *net.UDPConn, server string, timeout time.Duration) (*net.UDPAddr, error) {
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "3478")
	}
	addr, err := net.ResolveUDPAddr("udp4", server)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", server, err)
	}
	req, err := stun.Build(stun.TransactionID, stun.BindingRequest)
	if err != nil {
		return nil, err
	}
	ch := make(chan *stun.Message, 1)
	x.mu.Lock()
	if x.waiting == nil {
		x.waiting = map[[stun.TransactionIDSize]byte]chan *stun.Message{}
	}
	x.waiting[req.TransactionID] = ch
	x.mu.Unlock()
	defer func() {
		x.mu.Lock()
		delete(x.waiting, req.TransactionID)
		x.mu.Unlock()
	}()

	deadline := time.After(timeout)
	retry := 250 * time.Millisecond
	for {
		if _, err := conn.WriteToUDP(req.Raw, addr); err != nil {
			return nil, err
		}
		select {
		case m := <-ch:
			var xa stun.XORMappedAddress
			if err := xa.GetFrom(m); err != nil {
				var ma stun.MappedAddress
				if err := ma.GetFrom(m); err != nil {
					return nil, fmt.Errorf("%s sent no mapped address", server)
				}
				return &net.UDPAddr{IP: ma.IP, Port: ma.Port}, nil
			}
			return &net.UDPAddr{IP: xa.IP, Port: xa.Port}, nil
		case <-deadline:
			return nil, fmt.Errorf("no reply from %s", server)
		case <-time.After(retry):
			retry *= 2
		}
	}
}

// Discover queries servers (two in parallel when available) and returns the
// mapped address plus whether the NAT hands out a different port per
// destination ("symmetric"), which makes the STUN answer useless to third parties.
func (x *STUN) Discover(conn *net.UDPConn, servers []string) (addr *net.UDPAddr, via string, symmetric bool, err error) {
	if len(servers) == 0 {
		return nil, "", false, fmt.Errorf("no STUN servers configured")
	}
	type res struct {
		a   *net.UDPAddr
		srv string
		err error
	}
	n := min(len(servers), 2)
	ch := make(chan res, n)
	for _, s := range servers[:n] {
		go func() {
			a, err := x.Query(conn, s, 1500*time.Millisecond)
			ch <- res{a, s, err}
		}()
	}
	var got []res
	for i := 0; i < n; i++ {
		if r := <-ch; r.err == nil {
			got = append(got, r)
		} else {
			err = r.err
		}
	}
	if len(got) == 0 {
		for _, s := range servers[n:] { // fall through the rest of the list
			if a, e := x.Query(conn, s, 1500*time.Millisecond); e == nil {
				return a, s, false, nil
			}
		}
		return nil, "", false, err
	}
	if len(got) == 2 && (got[0].a.Port != got[1].a.Port || !got[0].a.IP.Equal(got[1].a.IP)) {
		symmetric = true
	}
	return got[0].a, got[0].srv, symmetric, nil
}

// SplitServers parses a comma/space separated server list.
func SplitServers(s string) []string {
	return splitList(s)
}
