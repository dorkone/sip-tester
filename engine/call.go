package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"siptester/media"
)

const allowHeader = "INVITE, ACK, CANCEL, BYE, OPTIONS, NOTIFY, INFO, UPDATE, MESSAGE"

func netLower(t string) string { return strings.ToLower(t) }

type CallState int

const (
	StateCalling CallState = iota
	StateRinging
	StateInCall
	StateEnded
)

// Call is one outbound call attempt.
type Call struct {
	ID     string
	Number string

	e      *Engine
	cancel context.CancelFunc
	hang   chan struct{}
	done   chan struct{}
	once   sync.Once

	userHangup atomic.Bool
	timedOut   atomic.Bool
	remoteEnd  atomic.Bool

	mu       sync.Mutex
	state    CallState
	status   string
	answered time.Time
	ended    time.Time
	sess     *sipgo.DialogClientSession
	media    *media.Session
	contact  sip.ContactHeader

	// 100rel state, touched only by the goroutine running the INVITE.
	lastRSeq uint32
	pracks   uint32

	opts    CallOptions
	profile Profile
	ep      *endpoint
	started time.Time
	opMu    sync.Mutex  // one mid-call request (hold, refresh, REFER, INFO) at a time
	events  chan string // "transferred", "expired", "refresh"
	final   media.Stats // media statistics captured when the call ended

	// session timer (RFC 4028)
	seInterval  int       // negotiated Session-Expires, 0 = none
	seRefresher string    // "uac" (us) or "uas"
	seLast      time.Time // last refresh seen or sent

	// OnChange fires (from engine goroutines) whenever state/status changes.
	OnChange func()
}

// Info is a snapshot for display.
type CallInfo struct {
	State    CallState
	Status   string
	Answered time.Time
	Ended    time.Time
}

func (c *Call) Info() CallInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CallInfo{c.state, c.status, c.answered, c.ended}
}

func (c *Call) set(state CallState, status string) {
	c.mu.Lock()
	c.state, c.status = state, status
	if state == StateEnded {
		c.ended = time.Now()
	}
	c.mu.Unlock()
	if f := c.OnChange; f != nil {
		f()
	}
}

// Hangup cancels a ringing call or ends an established one.
func (c *Call) Hangup() {
	c.once.Do(func() {
		c.userHangup.Store(true)
		close(c.hang)
		c.cancel()
	})
}

// Wait blocks until the call has fully ended or the timeout passes.
func (c *Call) Wait(timeout time.Duration) {
	select {
	case <-c.done:
	case <-time.After(timeout):
	}
}

func (c *Call) Done() <-chan struct{} { return c.done }

func (c *Call) SetMute(m bool) {
	c.mu.Lock()
	ms := c.media
	c.mu.Unlock()
	if ms != nil {
		ms.SetMute(m)
	}
}

func (c *Call) MediaStats() (media.Stats, bool) {
	c.mu.Lock()
	ms := c.media
	c.mu.Unlock()
	if ms == nil {
		return media.Stats{}, false
	}
	return ms.Stats(), true
}

// CleanNumber strips the punctuation people type into phone numbers.
func CleanNumber(n string) string {
	n = strings.TrimSpace(n)
	if strings.Contains(n, "@") || strings.HasPrefix(n, "sip:") || strings.HasPrefix(n, "sips:") {
		return n
	}
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -()./", r) {
			return -1
		}
		return r
	}, n)
}

// CallOptions adjusts a single call.
type CallOptions struct {
	OnChange func()
	NoDevice bool // do not open the microphone/speaker (batch tests)
	NoRecord bool // do not record even when recording is enabled
	MaxSecs  int  // hang up this long after answer; 0 = until someone hangs up
}

// Call dials number (digits, or a full sip: URI) through the profile.
func (e *Engine) Call(p Profile, number string, onChange func()) (*Call, error) {
	return e.CallWith(p, number, CallOptions{OnChange: onChange})
}

// CallWith is Call with per-call options.
func (e *Engine) CallWith(p Profile, number string, opts CallOptions) (*Call, error) {
	onChange := opts.OnChange
	number = CleanNumber(number)
	if number == "" {
		return nil, fmt.Errorf("enter a number or SIP URI to call")
	}
	if h, _ := p.ServerHostPort(); h == "" {
		return nil, fmt.Errorf("profile %q has no server configured", p.Name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Call{ID: newCallID(), Number: number, e: e, cancel: cancel,
		hang: make(chan struct{}), done: make(chan struct{}),
		status: "Calling…", OnChange: onChange, opts: opts, profile: p,
		started: time.Now(), events: make(chan string, 8)}

	e.mu.Lock()
	e.calls[c.ID] = c
	e.mu.Unlock()

	e.Rec.Begin(c.ID, "call", p.Name, number)
	go c.run(ctx, p)
	return c, nil
}

func (c *Call) finish(result string) {
	c.e.Rec.SetResult(c.ID, result, false)
	c.set(StateEnded, result)
}

func (c *Call) run(ctx context.Context, p Profile) {
	e := c.e
	note := func(s string) { e.Rec.Note(c.ID, s) }
	defer func() {
		c.cancel()
		e.mu.Lock()
		delete(e.calls, c.ID)
		e.mu.Unlock()
		close(c.done)
	}()

	settings, _, _, _ := e.snapshot()
	ep, err := e.endpoint(p)
	if err != nil {
		note(err.Error())
		c.finish("Failed: " + err.Error())
		return
	}

	c.mu.Lock()
	c.ep = ep
	c.mu.Unlock()
	for _, n := range dnsNotes(ep.host, ep.transport) {
		note(n)
	}

	// Request-URI
	var recipient sip.Uri
	if strings.Contains(c.Number, "@") || strings.HasPrefix(c.Number, "sip") {
		raw := c.Number
		if !strings.HasPrefix(raw, "sip:") && !strings.HasPrefix(raw, "sips:") {
			raw = "sip:" + raw
		}
		if err := sip.ParseUri(raw, &recipient); err != nil {
			note("Invalid SIP URI: " + err.Error())
			c.finish("Failed: invalid SIP URI")
			return
		}
		if ep.p.Proxy == "" {
			// A full URI is still sent via the profile's server, as a trunk would.
			ep.p.Proxy = p.Server
		}
	} else {
		recipient = ep.serverURI(p.Prefix + c.Number)
	}

	if ep.stunNote != "" {
		note(ep.stunNote)
	}
	codecList := settings.Codecs
	if strings.TrimSpace(p.Codecs) != "" {
		codecList = p.Codecs
	}
	mcfg := media.Config{
		PortMin: settings.RTPPortMin, PortMax: settings.RTPPortMax,
		UseAudio: !e.DisableAudio && !c.opts.NoDevice, Codecs: media.SplitServers(codecList),
		TURNTransport: settings.TURNTransport, InputDevice: settings.InputDevice, OutputDevice: settings.OutputDevice,
		ICE: settings.ICE, LocalIP: ep.ifaceIP, AdvertisedIP: settings.AdvertisedIP,
		PeerPublic: ep.peerPublic, Note: note, SRTP: p.SRTP,
		TURNServer: strings.TrimSpace(settings.TURNServer), TURNUser: settings.TURNUser,
		TURNPass: settings.TURNPass, TURNForce: settings.TURNForce,
	}
	if (p.SRTP == media.SRTPOptional || p.SRTP == media.SRTPRequired) && ep.transport != "TLS" {
		note("SRTP: the media keys travel inside the SDP (SDES). Signalling for this user is " + ep.transport + ", so anyone who can read the SIP packets can read the keys — use TLS transport to protect them.")
	}
	if settings.STUN {
		mcfg.STUNServers = media.SplitServers(settings.STUNServers)
	}
	if settings.UseFile && strings.TrimSpace(settings.PlayFile) != "" {
		mcfg.PlayFile = settings.PlayFile
	}
	if settings.Record && !c.opts.NoRecord {
		dir := strings.TrimSpace(settings.RecordDir)
		if dir == "" {
			dir = filepath.Join(DataDir(), "recordings")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			note("Recording: cannot create folder " + dir + ": " + err.Error())
		} else {
			mcfg.RecordPath = filepath.Join(dir, fmt.Sprintf("%s_%s.wav", time.Now().Format("20060102-150405"), safeName(c.Number)))
		}
	}
	ms, err := media.NewSession(mcfg)
	if err != nil {
		note(err.Error())
		c.finish("Failed: " + err.Error())
		return
	}
	defer func() {
		st := ms.Stats()
		c.mu.Lock()
		c.final = st
		c.mu.Unlock()
		ms.Close()
	}()
	offer := ms.Offer()
	c.mu.Lock()
	c.media, c.contact = ms, ep.contact
	c.mu.Unlock()

	mode := "registered account"
	if p.Mode == ModeDirect {
		mode = "direct trunk, no registration"
	}
	note(fmt.Sprintf("Calling %s via %s (%s, %s) · local %s · RTP port %d",
		recipient.String(), p.Server, ep.transport, mode, ep.ifaceIP, ms.LocalPort()))

	req := sip.NewRequest(sip.INVITE, recipient)
	ep.prepare(req, c.ID)
	req.AppendHeader(ep.from())
	to := sip.Uri{Scheme: recipient.Scheme, User: recipient.User, Host: recipient.Host, Port: recipient.Port}
	req.AppendHeader(&sip.ToHeader{Address: to})
	req.AppendHeader(sip.NewHeader("Allow", allowHeader))
	var supported []string
	if p.Rel100 != Rel100Off {
		supported = append(supported, "100rel")
	}
	if p.SessionTimer > 0 {
		supported = append(supported, "timer")
	}
	if len(supported) > 0 {
		req.AppendHeader(sip.NewHeader("Supported", strings.Join(supported, ", ")))
	}
	if p.Rel100 == Rel100Required {
		req.AppendHeader(sip.NewHeader("Require", "100rel"))
	}
	if p.SessionTimer > 0 {
		req.AppendHeader(sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=uac", max(p.SessionTimer, minSE))))
		req.AppendHeader(sip.NewHeader("Min-SE", fmt.Sprint(minSE)))
	}
	ep.extraHeaders(req)
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(offer)

	// For IPv6 the in-dialog requests are sent to the packet source: the SIP
	// library cannot yet route to an IPv6 literal taken from a Contact URI.
	dua := sipgo.DialogUA{Client: ep.client, ContactHDR: ep.contact, RewriteContact: settings.IgnoreContact || ep.v6}

	if settings.RingTimeout > 0 {
		t := time.AfterFunc(time.Duration(settings.RingTimeout)*time.Second, func() {
			if c.Info().State < StateInCall {
				c.timedOut.Store(true)
				c.cancel()
			}
		})
		defer t.Stop()
	}

	sess, err := dua.WriteInvite(ctx, req)
	if err != nil {
		d := describeErr(err)
		note("Could not send INVITE: " + d)
		c.finish("Failed: " + d)
		return
	}
	defer func() { _ = sess.Close() }()
	c.mu.Lock()
	c.sess = sess
	c.mu.Unlock()

	applySDP := func(body []byte, what string) {
		if len(body) == 0 {
			return
		}
		if err := ms.SetRemoteSDP(body); err != nil {
			note("SDP in " + what + ": " + err.Error())
		}
	}

	opts := sipgo.AnswerOptions{
		Username: p.authUser(),
		Password: p.Password,
		OnResponse: func(res *sip.Response) error {
			switch {
			case res.StatusCode == 100:
				// 100 and 18x can be delivered out of order; never step back.
				if c.Info().State == StateCalling {
					c.set(StateCalling, "Trying…")
				}
			case res.StatusCode == 180:
				c.set(StateRinging, "Ringing…")
			case res.StatusCode > 100 && res.StatusCode < 200:
				status := fmt.Sprintf("%d %s", res.StatusCode, res.Reason)
				if len(res.Body()) > 0 {
					status += " (early media)"
				}
				c.set(StateRinging, status)
			case res.StatusCode == 401 || res.StatusCode == 407:
				if p.Password != "" {
					c.set(StateCalling, "Authenticating…")
				}
			}
			if res.StatusCode > 100 && res.StatusCode < 300 {
				applySDP(res.Body(), fmt.Sprint(res.StatusCode))
			}
			if res.StatusCode > 100 && res.StatusCode < 200 && p.Rel100 != Rel100Off {
				c.prack(ctx, ep, req, res, settings.IgnoreContact)
			}
			return nil
		},
	}
	for {
		err = sess.WaitAnswer(ctx, opts)
		// sipgo gives up after 10 responses; long ringing phases exceed that.
		if err != nil && strings.Contains(err.Error(), "more than 10 responses") {
			continue
		}
		break
	}

	if err != nil {
		// The far end may have answered while our CANCEL was in flight.
		if r := sess.InviteResponse; r != nil && r.IsSuccess() {
			note("Call was answered while cancelling — acknowledging and hanging up")
			bctx, bc := context.WithTimeout(context.Background(), 5*time.Second)
			if sess.Ack(bctx) == nil {
				_ = sess.Bye(bctx)
			}
			bc()
			c.finish("Cancelled")
			return
		}
		var dr *sipgo.ErrDialogResponse
		switch {
		case c.timedOut.Load():
			note(fmt.Sprintf("No answer within %d s, call cancelled", settings.RingTimeout))
			c.finish("No answer")
		case c.userHangup.Load():
			c.finish("Cancelled")
		case errors.As(err, &dr):
			code := dr.Res.StatusCode
			c.explain(code, p)
			c.finish(fmt.Sprintf("%d %s", code, dr.Res.Reason))
		default:
			d := describeErr(err)
			if d == "No response (timeout)" {
				note(fmt.Sprintf("No reply at all from %s over %s. Typical causes: wrong host/port, a firewall dropping the packets, or the far end silently discarding traffic from an IP it does not trust.", p.Server, ep.transport))
			} else {
				note("Call failed: " + d)
			}
			c.finish(d)
		}
		return
	}

	if err := sess.Ack(context.Background()); err != nil {
		note("Sending ACK failed: " + describeErr(err))
	}
	if c.pracks > 0 {
		// The PRACKs used CSeq numbers after the INVITE's. Tell the dialog,
		// so the BYE (and anything else we send) continues after them.
		cs := sess.InviteRequest.CSeq()
		orig := cs.SeqNo
		cs.SeqNo = orig + c.pracks
		sess.InitWithState(sip.DialogStateConfirmed)
		cs.SeqNo = orig
	}
	if ms.Blocked() {
		note("Hanging up: the call was answered but media encryption could not be agreed, so no audio is possible.")
		bctx, bc := context.WithTimeout(context.Background(), 5*time.Second)
		_ = sess.Bye(bctx)
		bc()
		c.finish("Failed: SRTP not negotiated")
		return
	}
	if st := ms.Stats(); st.Codec == "" {
		note("The 200 OK carried no usable SDP answer, so no audio can be sent")
	}
	ms.StartSending()
	c.mu.Lock()
	c.answered = time.Now()
	c.mu.Unlock()
	e.Rec.SetResult(c.ID, "In call", true)
	c.set(StateInCall, "In call")

	c.startSessionTimer(p, sess.InviteResponse)
	var maxC <-chan time.Time
	if c.opts.MaxSecs > 0 {
		maxC = time.After(time.Duration(c.opts.MaxSecs) * time.Second)
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	bye := func() {
		bctx, bc := context.WithTimeout(context.Background(), 5*time.Second)
		if err := sess.Bye(bctx); err != nil {
			note("BYE was not confirmed: " + describeErr(err))
		}
		bc()
	}
	who := "local hangup"
loop:
	for {
		select {
		case <-c.hang:
			bye()
			break loop
		case <-maxC:
			bye()
			who = "test duration reached"
			break loop
		case <-sess.Context().Done():
			who = "remote hangup"
			if !c.remoteEnd.Load() {
				who = "dialog ended"
			}
			break loop
		case <-ms.Fatal():
			note("Hanging up: media encryption failed after the call was answered, so no audio is possible.")
			bye()
			c.finish("Failed: media encryption (DTLS)")
			return
		case ev := <-c.events:
			switch ev {
			case "transferred":
				bye()
				who = "transferred"
				break loop
			case "expired":
				bye()
				who = "session timer expired"
				break loop
			}
		case <-tick.C:
			c.sessionTimerTick()
		}
	}
	dur := time.Since(c.answered).Round(time.Second)
	c.finish(fmt.Sprintf("Answered · %s · %s", fmtDur(dur), who))
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>| @`, r) {
			return '_'
		}
		return r
	}, s)
}

func fmtDur(d time.Duration) string {
	s := int(d.Seconds())
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// explain adds a hint to the trace for the failure codes that most often
// puzzle people debugging trunks.
func (c *Call) explain(code int, p Profile) {
	note := func(s string) { c.e.Rec.Note(c.ID, s) }
	switch code {
	case 401, 407:
		if p.Password == "" {
			if p.Mode == ModeDirect {
				note(fmt.Sprintf("The server asked for digest credentials. For an IP-authenticated trunk this means it did not recognise the source address of this request (your public IP as the server sees it — check the 'received=' value in the Via of the %d above).", code))
			} else {
				note("The server asked for credentials but this profile has no password.")
			}
		} else {
			note("Credentials were rejected: check auth username, password and realm.")
		}
	case 403:
		if p.Mode == ModeDirect {
			note("403 on a direct trunk usually means the source IP is not whitelisted, the tech prefix is wrong, or the caller ID is not allowed. Compare the 'received=' address in the Via of the response with what the carrier has on file.")
		}
	case 404:
		note("404: the server accepted the request but has no route for this number — check the dialled format and tech prefix (Request-URI user was '" + p.Prefix + c.Number + "').")
	case 488, 415, 606:
		note("Media negotiation was rejected. Check the codec list and order in Settings against what the far end accepts.")
	}
}

// remoteBye handles a BYE from the far end. Returns false if no dialog exists yet.
func (c *Call) remoteBye(req *sip.Request, tx sip.ServerTransaction) bool {
	c.mu.Lock()
	sess := c.sess
	c.mu.Unlock()
	if sess == nil {
		return false
	}
	c.remoteEnd.Store(true)
	_ = sess.ReadBye(req, tx)
	return true
}

// reInvite answers an in-dialog INVITE (hold, session refresh, media change).
func (c *Call) reInvite(req *sip.Request, tx sip.ServerTransaction) {
	c.mu.Lock()
	ms, contact := c.media, c.contact
	c.mu.Unlock()
	if ms == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 491, "Request Pending", nil))
		return
	}
	if body := req.Body(); len(body) > 0 {
		if err := ms.SetRemoteSDP(body); err != nil {
			c.e.Rec.Note(c.ID, "SDP in re-INVITE: "+err.Error())
		}
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", ms.Answer())
	c.sessionRefreshed(req, res)
	res.AppendHeader(&contact)
	res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	_ = tx.Respond(res)
}

// hasToken reports whether any header of the given name lists token.
func hasToken(res *sip.Response, name, token string) bool {
	for _, h := range res.GetHeaders(name) {
		for _, v := range strings.Split(h.Value(), ",") {
			if strings.EqualFold(strings.TrimSpace(v), token) {
				return true
			}
		}
	}
	return false
}

// prack acknowledges a reliable provisional response (RFC 3262): a 1xx that
// carries "Require: 100rel" and an RSeq must be answered with a PRACK, or
// the far end keeps retransmitting it and eventually gives up on the call.
func (c *Call) prack(ctx context.Context, ep *endpoint, invite *sip.Request, res *sip.Response, toSource bool) {
	if !hasToken(res, "Require", "100rel") {
		return
	}
	note := func(s string) { c.e.Rec.Note(c.ID, s) }
	h := res.GetHeader("RSeq")
	if h == nil {
		note(fmt.Sprintf("100rel: the %d requires 100rel but has no RSeq header, so it cannot be acknowledged", res.StatusCode))
		return
	}
	rseq64, err := strconv.ParseUint(strings.TrimSpace(h.Value()), 10, 32)
	if err != nil {
		note("100rel: unparsable RSeq " + h.Value())
		return
	}
	rseq := uint32(rseq64)
	if c.lastRSeq != 0 && rseq <= c.lastRSeq {
		return // retransmission of a response we already acknowledged
	}
	c.lastRSeq = rseq
	c.pracks++

	uri := invite.Recipient
	if ct := res.Contact(); ct != nil {
		uri = ct.Address
	}
	req := sip.NewRequest(sip.PRACK, *uri.Clone())
	req.SetTransport(ep.transport)
	req.AppendHeader(sip.HeaderClone(invite.From()))
	req.AppendHeader(sip.HeaderClone(res.To()))
	req.AppendHeader(sip.HeaderClone(invite.CallID()))
	inviteSeq := invite.CSeq().SeqNo
	req.AppendHeader(&sip.CSeqHeader{SeqNo: inviteSeq + c.pracks, MethodName: sip.PRACK})
	maxfwd := sip.MaxForwardsHeader(70)
	req.AppendHeader(&maxfwd)
	req.AppendHeader(sip.NewHeader("RAck", fmt.Sprintf("%d %d INVITE", rseq, inviteSeq)))
	req.AppendHeader(sip.NewHeader("User-Agent", ep.userAgent))
	rr := res.GetHeaders("Record-Route")
	for i := len(rr) - 1; i >= 0; i-- {
		req.AppendHeader(sip.NewHeader("Route", rr[i].Value()))
	}
	if len(rr) == 0 && (toSource || ep.v6) {
		req.SetDestination(res.Source())
	}

	tx, err := ep.client.TransactionRequest(ctx, req, sipgo.ClientRequestBuild)
	if err != nil {
		note("100rel: could not send PRACK: " + describeErr(err))
		return
	}
	note(fmt.Sprintf("100rel: the %d is a reliable provisional response (RSeq %d) — acknowledged with PRACK", res.StatusCode, rseq))
	go func() {
		defer tx.Terminate()
		for {
			select {
			case r := <-tx.Responses():
				if r.IsProvisional() {
					continue
				}
				if r.StatusCode != 200 {
					note(fmt.Sprintf("100rel: PRACK was rejected with %d %s", r.StatusCode, r.Reason))
				}
				return
			case <-tx.Done():
				if e := tx.Err(); e != nil {
					note("100rel: no answer to PRACK: " + describeErr(e))
				}
				return
			case <-time.After(35 * time.Second):
				return
			}
		}
	}()
}
