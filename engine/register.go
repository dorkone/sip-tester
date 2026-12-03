package engine

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

type registration struct {
	p      Profile
	callID string
	cseq   uint32
	cancel context.CancelFunc
	done   chan struct{}

	mu    sync.Mutex
	state string
	ok    bool
}

func (r *registration) set(state string, ok bool) {
	r.mu.Lock()
	r.state, r.ok = state, ok
	r.mu.Unlock()
}

// RegState returns a display string and whether the profile is registered.
func (e *Engine) RegState(profileID string) (string, bool) {
	e.mu.Lock()
	r := e.regs[profileID]
	e.mu.Unlock()
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state, r.ok
}

func (e *Engine) regChanged(id string) {
	if f := e.OnRegChange; f != nil {
		f(id)
	}
}

// Register starts (or restarts) registration for a profile and keeps it
// refreshed until Unregister. Returns the session ID of its trace.
func (e *Engine) Register(p Profile) string {
	ctx, cancel := context.WithCancel(context.Background())
	r := &registration{p: p, callID: newCallID(), cseq: uint32(time.Now().Unix() % 10000),
		cancel: cancel, done: make(chan struct{}), state: "Registering…"}

	e.mu.Lock()
	old := e.regs[p.ID]
	e.regs[p.ID] = r
	e.mu.Unlock()
	if old != nil {
		old.cancel()
	}

	target := p.User + "@" + p.Server
	e.Rec.Begin(r.callID, "register", p.Name, target)
	e.regChanged(p.ID)

	go func() {
		defer close(r.done)
		expires := p.Expires
		if expires <= 0 {
			expires = 300
		}
		for {
			granted, err := e.sendRegister(ctx, r, expires)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				d := describeErr(err)
				r.set("Failed: "+d, false)
				e.Rec.Note(r.callID, "Registration failed: "+d)
				e.Rec.SetResult(r.callID, d, false)
				e.regChanged(p.ID)
				return
			}
			r.set("Registered", true)
			e.Rec.SetResult(r.callID, fmt.Sprintf("Registered · expires %ds", granted), true)
			e.regChanged(p.ID)

			wait := time.Duration(granted) * time.Second * 8 / 10
			if wait < 5*time.Second {
				wait = 5 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
	return r.callID
}

// Unregister stops refreshing and removes the binding on the server.
func (e *Engine) Unregister(profileID string) {
	go func() {
		e.unregister(profileID, 8*time.Second)
		e.regChanged(profileID)
	}()
}

func (e *Engine) unregister(profileID string, timeout time.Duration) {
	e.mu.Lock()
	r := e.regs[profileID]
	delete(e.regs, profileID)
	e.mu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
	r.mu.Lock()
	wasOK := r.ok
	r.mu.Unlock()
	if !wasOK {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := e.sendRegister(ctx, r, 0); err != nil {
		e.Rec.SetResult(r.callID, "Unregister failed: "+describeErr(err), false)
		return
	}
	e.Rec.SetResult(r.callID, "Unregistered", false)
}

func (e *Engine) sendRegister(ctx context.Context, r *registration, expires int) (int, error) {
	ep, err := e.endpoint(r.p)
	if err != nil {
		return 0, err
	}
	uri := sip.Uri{Scheme: "sip", Host: ep.host, Port: ep.port}
	if r.p.FromDomain != "" && r.p.Mode != ModeDirect {
		uri = sip.Uri{Scheme: "sip", Host: ep.domain}
	}
	if ep.transport != "UDP" {
		uri.UriParams = sip.NewParams()
		uri.UriParams.Add("transport", netLower(ep.transport))
	}
	req := sip.NewRequest(sip.REGISTER, uri)
	ep.prepare(req, r.callID)
	if r.p.Proxy == "" && uri.Host != ep.host {
		port := ep.port
		if port == 0 {
			port = int(sip.DefaultPort(ep.transport))
		}
		req.SetDestination(net.JoinHostPort(ep.host, strconv.Itoa(port)))
	}
	from := ep.from()
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{DisplayName: from.DisplayName, Address: from.Address})
	r.cseq++
	req.AppendHeader(&sip.CSeqHeader{SeqNo: r.cseq, MethodName: sip.REGISTER})
	c := ep.contact
	req.AppendHeader(&c)
	req.AppendHeader(sip.NewHeader("Expires", strconv.Itoa(expires)))
	req.AppendHeader(sip.NewHeader("Allow", allowHeader))

	tctx, cancel := context.WithTimeout(ctx, 32*time.Second)
	defer cancel()
	res, err := ep.doWithAuth(tctx, req)
	if cs := req.CSeq(); cs != nil {
		r.cseq = cs.SeqNo
	}
	if err != nil {
		return 0, err
	}
	if res.StatusCode != 200 {
		if (res.StatusCode == 401 || res.StatusCode == 407) && r.p.Password == "" {
			return 0, fmt.Errorf("%d %s (no password set in profile)", res.StatusCode, res.Reason)
		}
		return 0, fmt.Errorf("%d %s", res.StatusCode, res.Reason)
	}
	granted := expires
	if h := res.GetHeader("Expires"); h != nil {
		if n, err := strconv.Atoi(h.Value()); err == nil {
			granted = n
		}
	} else if ct := res.Contact(); ct != nil {
		if v, ok := ct.Params.Get("expires"); ok {
			if n, err := strconv.Atoi(v); err == nil {
				granted = n
			}
		}
	}
	return granted, nil
}
