package media

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/stun/v3"
)

// iceAgent is a small ICE implementation (RFC 8445) for one RTP component:
// we are always the offerer and therefore the controlling side. It shares
// the session's UDP socket, runs connectivity checks against the peer's
// candidates, answers the peer's checks, and reports the first pair that
// works. Every step is written to the trace.
type iceAgent struct {
	s          *Session
	lufrag     string
	lpwd       string
	tiebreaker uint64

	mu       sync.Mutex
	rufrag   string
	rpwd     string
	cands    []*net.UDPAddr
	sel      *net.UDPAddr
	selRelay bool         // selected pair goes through the TURN relay
	relayOK  *net.UDPAddr // a relayed pair that works, held back in favour of a direct one
	relayAt  time.Time
	state    int // 0 idle, 1 checking, 2 connected, 3 failed
	tx       map[[stun.TransactionIDSize]byte]icePair
	gen      int
	began    time.Time
}

// icePair is one candidate pair: a remote address reached directly or via the relay.
type icePair struct {
	addr  *net.UDPAddr
	relay bool
}

const (
	iceIdle = iota
	iceChecking
	iceConnected
	iceFailed
)

func randToken(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

func newICE(s *Session) *iceAgent {
	return &iceAgent{s: s, lufrag: randToken(8), lpwd: randToken(24),
		tiebreaker: ^uint64(0), // always win role conflicts: we made the offer
		tx:         map[[stun.TransactionIDSize]byte]icePair{}}
}

// route tells the sender whether to hold RTP (checks running) and which
// address ICE selected, if any.
func (a *iceAgent) route() (hold bool, sel *net.UDPAddr, relay bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state == iceChecking, a.sel, a.selRelay
}

// paths says which local paths exist: the direct socket and/or the relay.
func (a *iceAgent) paths() (direct, relay bool) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	relay = a.s.turn != nil
	return !(relay && a.s.cfg.TURNForce), relay
}

func (a *iceAgent) start(ufrag, pwd string, cands []*net.UDPAddr) {
	a.mu.Lock()
	if a.rufrag == ufrag && a.rpwd == pwd && a.state != iceIdle {
		a.mu.Unlock()
		return // same ICE session (e.g. 183 followed by 200)
	}
	a.rufrag, a.rpwd, a.cands, a.sel, a.relayOK = ufrag, pwd, cands, nil, nil
	a.state, a.began = iceChecking, time.Now()
	a.gen++
	gen := a.gen
	a.mu.Unlock()

	var list []string
	for _, c := range cands {
		list = append(list, c.String())
	}
	a.s.setICEState("checking")
	a.s.note(fmt.Sprintf("ICE: peer offered %d candidate(s): %s — starting connectivity checks", len(cands), strings.Join(list, ", ")))
	go a.run(gen)
}

func (a *iceAgent) run(gen int) {
	deadline := time.Now().Add(8 * time.Second)
	for {
		a.mu.Lock()
		if a.gen != gen {
			a.mu.Unlock()
			return
		}
		// A relayed pair that works is used only if no direct pair shows up soon.
		if a.state == iceChecking && a.relayOK != nil && time.Since(a.relayAt) > 600*time.Millisecond {
			a.state, a.sel, a.selRelay = iceConnected, a.relayOK, true
			took := time.Since(a.began).Round(time.Millisecond)
			sel := a.sel
			a.mu.Unlock()
			a.s.setICEState("connected (relay)")
			a.s.note(fmt.Sprintf("ICE: connected in %s through the TURN relay — no direct path answered; media flows relay ↔ %s", took, sel))
			continue
		}
		state, sel, selRelay := a.state, a.sel, a.selRelay
		targets := append([]*net.UDPAddr(nil), a.cands...)
		a.mu.Unlock()
		direct, relay := a.paths()

		wait := 250 * time.Millisecond
		switch state {
		case iceConnected:
			targets, wait = []*net.UDPAddr{sel}, 2500*time.Millisecond // keep-alive / consent
			direct, relay = !selRelay, selRelay
		case iceChecking:
			if time.Now().After(deadline) {
				a.mu.Lock()
				a.state = iceFailed
				a.mu.Unlock()
				a.s.setICEState("failed")
				a.s.note("ICE: no candidate pair answered within 8 s — ICE failed. Falling back to plain RTP towards the address in the SDP c=/m= lines.")
				return
			}
		default:
			return
		}
		for _, t := range targets {
			if direct {
				a.check(t, false)
			}
			if relay {
				a.check(t, true)
			}
		}
		select {
		case <-a.s.closed:
			return
		case <-time.After(wait):
		}
	}
}

func be32(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
func be64(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }

func (a *iceAgent) check(to *net.UDPAddr, relay bool) {
	a.mu.Lock()
	user, pwd := a.rufrag+":"+a.lufrag, a.rpwd
	a.mu.Unlock()
	m, err := stun.Build(stun.TransactionID, stun.BindingRequest,
		stun.NewUsername(user),
		stun.RawAttribute{Type: stun.AttrPriority, Value: be32(110<<24 | 65535<<8 | 255)},
		stun.RawAttribute{Type: stun.AttrICEControlling, Value: be64(a.tiebreaker)},
		stun.RawAttribute{Type: stun.AttrUseCandidate},
		stun.NewShortTermIntegrity(pwd), stun.Fingerprint)
	if err != nil {
		return
	}
	a.mu.Lock()
	if len(a.tx) > 512 {
		clear(a.tx)
	}
	a.tx[m.TransactionID] = icePair{to, relay}
	a.mu.Unlock()
	_ = a.s.write(m.Raw, to, relay)
}

// handle processes a STUN datagram that arrived on the RTP socket.
func (a *iceAgent) handle(data []byte, from *net.UDPAddr, viaRelay bool) {
	m := &stun.Message{Raw: append([]byte(nil), data...)}
	if m.Decode() != nil {
		return
	}
	switch m.Type {
	case stun.BindingRequest:
		a.onRequest(m, from, viaRelay)
	case stun.BindingSuccess:
		a.mu.Lock()
		pair, ours := a.tx[m.TransactionID]
		delete(a.tx, m.TransactionID)
		if !ours || a.state != iceChecking {
			a.mu.Unlock()
			return
		}
		if stun.NewShortTermIntegrity(a.rpwd).Check(m) != nil {
			a.mu.Unlock()
			a.s.note(fmt.Sprintf("ICE: %s answered a check but its MESSAGE-INTEGRITY is wrong (ice-pwd mismatch) — ignored", from))
			return
		}
		direct, _ := a.pathsLocked()
		if pair.relay && direct {
			// Works through the relay; give a direct pair a moment to win.
			if a.relayOK == nil {
				a.relayOK, a.relayAt = from, time.Now()
			}
			a.mu.Unlock()
			return
		}
		a.state, a.sel, a.selRelay = iceConnected, from, pair.relay
		took := time.Since(a.began).Round(time.Millisecond)
		a.mu.Unlock()
		if pair.relay {
			a.s.setICEState("connected (relay)")
			a.s.note(fmt.Sprintf("ICE: connected in %s — media flows TURN relay ↔ %s (nominated)", took, from))
		} else {
			a.s.setICEState("connected")
			a.s.note(fmt.Sprintf("ICE: connected in %s — media now flows local port %d ↔ %s (nominated)", took, a.s.LocalPort(), from))
		}
	case stun.BindingError:
		a.mu.Lock()
		_, ours := a.tx[m.TransactionID]
		delete(a.tx, m.TransactionID)
		a.mu.Unlock()
		var ec stun.ErrorCodeAttribute
		if ours && ec.GetFrom(m) == nil {
			a.s.note(fmt.Sprintf("ICE: %s rejected a check: %d %s", from, ec.Code, ec.Reason))
		}
	}
}

// pathsLocked is paths() for callers that hold a.mu (it must not take s.mu
// while a.mu is held elsewhere in the opposite order, so it reads fields
// that only change before checks start).
func (a *iceAgent) pathsLocked() (direct, relay bool) {
	relay = a.s.turn != nil
	return !(relay && a.s.cfg.TURNForce), relay
}

func (a *iceAgent) onRequest(m *stun.Message, from *net.UDPAddr, viaRelay bool) {
	integrity := stun.NewShortTermIntegrity(a.lpwd)
	if integrity.Check(m) != nil {
		return // not for this session
	}
	id := stun.NewTransactionIDSetter(m.TransactionID)
	if m.Contains(stun.AttrICEControlling) {
		// The peer also believes it is controlling; we made the offer, so it must yield.
		if res, err := stun.Build(id, stun.BindingError,
			stun.ErrorCodeAttribute{Code: stun.CodeRoleConflict, Reason: []byte("Role Conflict")},
			integrity, stun.Fingerprint); err == nil {
			_ = a.s.write(res.Raw, from, viaRelay)
		}
		return
	}
	res, err := stun.Build(id, stun.BindingSuccess,
		&stun.XORMappedAddress{IP: from.IP, Port: from.Port}, integrity, stun.Fingerprint)
	if err != nil {
		return
	}
	_ = a.s.write(res.Raw, from, viaRelay)

	// A check from an address the SDP did not list is a peer-reflexive candidate.
	a.mu.Lock()
	known := false
	for _, c := range a.cands {
		if c.IP.Equal(from.IP) && c.Port == from.Port {
			known = true
		}
	}
	learn := !known && a.state == iceChecking
	if learn {
		a.cands = append(a.cands, from)
	}
	a.mu.Unlock()
	if learn {
		a.s.note(fmt.Sprintf("ICE: peer is checking from %s, which was not in its SDP (peer-reflexive candidate) — adding it", from))
	}
}
