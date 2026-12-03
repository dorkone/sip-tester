package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"siptester/media"
)

// dialog returns what a mid-call request needs, or an error when the call
// is not established.
func (c *Call) dialog() (*sipgo.DialogClientSession, *media.Session, *endpoint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateInCall || c.sess == nil || c.media == nil {
		return nil, nil, nil, fmt.Errorf("the call is not connected")
	}
	return c.sess, c.media, c.ep, nil
}

// remoteTarget is the URI in-dialog requests are addressed to.
func remoteTarget(sess *sipgo.DialogClientSession) sip.Uri {
	if sess.InviteResponse != nil {
		if ct := sess.InviteResponse.Contact(); ct != nil {
			return *ct.Address.Clone()
		}
	}
	return *sess.InviteRequest.Recipient.Clone()
}

// request sends an in-dialog request and waits for the final answer.
func (c *Call) request(sess *sipgo.DialogClientSession, req *sip.Request, timeout time.Duration) (*sip.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := sess.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == 401 || res.StatusCode == 407 {
		c.e.Rec.Note(c.ID, fmt.Sprintf("The server challenged the %s inside the call (%d). Re-authenticating mid-call requests is not supported by this tool.", req.Method, res.StatusCode))
	}
	return res, nil
}

// reinvite sends a re-INVITE with the given SDP and completes it with ACK.
func (c *Call) reinvite(sess *sipgo.DialogClientSession, ms *media.Session, body []byte, extra ...sip.Header) (*sip.Response, error) {
	req := sip.NewRequest(sip.INVITE, remoteTarget(sess))
	req.AppendHeader(sip.NewHeader("Allow", allowHeader))
	for _, h := range extra {
		req.AppendHeader(h)
	}
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(body)
	res, err := c.request(sess, req, 20*time.Second)
	if err != nil {
		return nil, err
	}
	if res.IsSuccess() {
		target := remoteTarget(sess)
		if ct := res.Contact(); ct != nil {
			target = *ct.Address.Clone()
		}
		ack := sip.NewRequest(sip.ACK, target)
		if err := sess.WriteRequest(ack); err != nil {
			c.e.Rec.Note(c.ID, "ACK for the re-INVITE could not be sent: "+describeErr(err))
		}
		if len(res.Body()) > 0 {
			if err := ms.SetRemoteSDP(res.Body()); err != nil {
				c.e.Rec.Note(c.ID, "SDP in re-INVITE answer: "+err.Error())
			}
		}
	}
	return res, nil
}

// Hold puts the call on hold (re-INVITE with a=sendonly) or resumes it.
func (c *Call) Hold(hold bool) error {
	sess, ms, _, err := c.dialog()
	if err != nil {
		return err
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	what := "resume"
	if hold {
		what = "hold"
	}
	was := ms.Held()
	res, err := c.reinvite(sess, ms, ms.Reoffer(hold), c.sessionHeaders()...)
	if err == nil && !res.IsSuccess() {
		err = fmt.Errorf("%d %s", res.StatusCode, res.Reason)
	}
	if err != nil {
		ms.Reoffer(was) // roll the media state back
		c.e.Rec.Note(c.ID, fmt.Sprintf("Could not %s the call: %s", what, describeErr(err)))
		return fmt.Errorf("%s failed: %s", what, describeErr(err))
	}
	c.touchSession()
	if hold {
		c.e.Rec.Note(c.ID, "Call placed on hold (re-INVITE with a=sendonly accepted)")
	} else {
		c.e.Rec.Note(c.ID, "Call resumed (re-INVITE with a=sendrecv accepted)")
	}
	if f := c.OnChange; f != nil {
		f()
	}
	return nil
}

// Transfer asks the far end to call target instead (blind transfer, REFER).
// The call ends when the far end reports that the new call was answered.
func (c *Call) Transfer(target string) error {
	sess, _, ep, err := c.dialog()
	if err != nil {
		return err
	}
	target = CleanNumber(target)
	if target == "" {
		return fmt.Errorf("enter a number or SIP URI to transfer to")
	}
	referTo := target
	if !strings.HasPrefix(target, "sip:") && !strings.HasPrefix(target, "sips:") {
		if strings.Contains(target, "@") {
			referTo = "sip:" + target
		} else {
			u := ep.serverURI(c.profile.Prefix + target)
			referTo = u.String()
		}
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	req := sip.NewRequest(sip.REFER, remoteTarget(sess))
	req.AppendHeader(sip.NewHeader("Refer-To", "<"+referTo+">"))
	if f := sess.InviteRequest.From(); f != nil {
		req.AppendHeader(sip.NewHeader("Referred-By", "<"+f.Address.String()+">"))
	}
	res, err := c.request(sess, req, 15*time.Second)
	if err == nil && !res.IsSuccess() {
		err = fmt.Errorf("%d %s", res.StatusCode, res.Reason)
	}
	if err != nil {
		c.e.Rec.Note(c.ID, "Transfer was refused: "+describeErr(err))
		return fmt.Errorf("transfer refused: %s", describeErr(err))
	}
	c.touchSession()
	c.e.Rec.Note(c.ID, fmt.Sprintf("Transfer to %s accepted (%d). Waiting for the far end to report progress via NOTIFY.", referTo, res.StatusCode))
	return nil
}

// onNotify handles transfer progress reports (message/sipfrag).
func (c *Call) onNotify(req *sip.Request) {
	ev := req.GetHeader("Event")
	if ev == nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(ev.Value())), "refer") {
		return
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(req.Body())), "\n")
	line = strings.TrimSpace(line)
	f := strings.Fields(line)
	if len(f) < 2 {
		return
	}
	code, _ := strconv.Atoi(f[1])
	switch {
	case code >= 200 && code < 300:
		c.e.Rec.Note(c.ID, "Transfer succeeded: the far end reports \""+line+"\". Ending this call leg.")
		select {
		case c.events <- "transferred":
		default:
		}
	case code >= 300:
		c.e.Rec.Note(c.ID, "Transfer failed: the far end reports \""+line+"\". This call stays up.")
	default:
		c.e.Rec.Note(c.ID, "Transfer progress: "+line)
	}
}

// SendDTMF sends digits with the given method ("" = the user's default).
func (c *Call) SendDTMF(digits, method string) {
	if method == "" || method == "default" {
		method = c.profile.DTMF
	}
	sess, ms, _, err := c.dialog()
	if err != nil {
		return
	}
	switch method {
	case DTMFInband:
		ms.SendTone(digits)
	case DTMFInfo:
		go func() {
			c.opMu.Lock()
			defer c.opMu.Unlock()
			for _, d := range strings.ToUpper(digits) {
				if !strings.ContainsRune("0123456789*#ABCD", d) {
					continue
				}
				req := sip.NewRequest(sip.INFO, remoteTarget(sess))
				req.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf-relay"))
				req.SetBody([]byte(fmt.Sprintf("Signal=%c\r\nDuration=160\r\n", d)))
				res, err := c.request(sess, req, 8*time.Second)
				switch {
				case err != nil:
					c.e.Rec.Note(c.ID, fmt.Sprintf("DTMF: SIP INFO for '%c' got no answer: %s", d, describeErr(err)))
					return
				case !res.IsSuccess():
					c.e.Rec.Note(c.ID, fmt.Sprintf("DTMF: SIP INFO for '%c' was rejected with %d %s — the far end does not accept DTMF this way", d, res.StatusCode, res.Reason))
					return
				default:
					c.e.Rec.Note(c.ID, fmt.Sprintf("DTMF: sent '%c' with SIP INFO (application/dtmf-relay)", d))
				}
				c.touchSession()
			}
		}()
	default:
		ms.SendDTMF(digits)
	}
}

// Held reports whether we have the call on hold.
func (c *Call) Held() bool {
	c.mu.Lock()
	ms := c.media
	c.mu.Unlock()
	return ms != nil && ms.Held()
}

// FinalStats returns the media statistics captured when the call ended.
func (c *Call) FinalStats() media.Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.final
}

// SetupTime is how long the call took from INVITE to answer (0 if never answered).
func (c *Call) SetupTime() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.answered.IsZero() {
		return 0
	}
	return c.answered.Sub(c.started)
}

// ---------------------------------------------------------------- session timers (RFC 4028)

// minSE is the smallest session interval RFC 4028 allows (a variable so
// tests can run timers in seconds).
var minSE = 90

func parseSessionExpires(v string) (secs int, refresher string) {
	parts := strings.Split(v, ";")
	secs, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
	for _, p := range parts[1:] {
		k, val, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(k, "refresher") {
			refresher = strings.ToLower(strings.TrimSpace(val))
		}
	}
	return secs, refresher
}

func sessionExpiresOf(h interface{ GetHeader(string) sip.Header }) string {
	if v := h.GetHeader("Session-Expires"); v != nil {
		return v.Value()
	}
	if v := h.GetHeader("x"); v != nil { // compact form
		return v.Value()
	}
	return ""
}

// startSessionTimer reads what the 200 OK agreed to.
func (c *Call) startSessionTimer(p Profile, res *sip.Response) {
	note := func(s string) { c.e.Rec.Note(c.ID, s) }
	v := ""
	if res != nil {
		v = sessionExpiresOf(res)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seLast = time.Now()
	switch {
	case v != "":
		c.seInterval, c.seRefresher = parseSessionExpires(v)
		if c.seRefresher == "" {
			c.seRefresher = "uac"
		}
		who := "this tool refreshes"
		if c.seRefresher == "uas" {
			who = "the far end refreshes"
		}
		go note(fmt.Sprintf("Session timer: %d s agreed, %s (refresher=%s)", c.seInterval, who, c.seRefresher))
	case p.SessionTimer > 0:
		// The far end ignored the timer; RFC 4028 lets us refresh on our own.
		c.seInterval, c.seRefresher = max(p.SessionTimer, minSE), "uac"
		go note(fmt.Sprintf("Session timer: the far end did not answer with Session-Expires; this tool will still refresh every %d s", c.seInterval/2))
	}
}

func (c *Call) touchSession() {
	c.mu.Lock()
	c.seLast = time.Now()
	c.mu.Unlock()
}

// sessionHeaders are added to our own re-INVITEs while a timer is active.
func (c *Call) sessionHeaders() []sip.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seInterval <= 0 {
		return nil
	}
	return []sip.Header{
		sip.NewHeader("Supported", "timer"),
		sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=%s", c.seInterval, c.seRefresher)),
	}
}

// sessionRefreshed handles a re-INVITE/UPDATE from the far end: it counts
// as a refresh, and the answer must echo the timer.
func (c *Call) sessionRefreshed(req *sip.Request, res *sip.Response) {
	v := sessionExpiresOf(req)
	c.mu.Lock()
	c.seLast = time.Now()
	if v != "" {
		secs, refresher := parseSessionExpires(v)
		if secs > 0 {
			c.seInterval = secs
		}
		// In a request from the far end, "uac" means the far end itself.
		switch refresher {
		case "uac":
			c.seRefresher = "uas"
		case "uas":
			c.seRefresher = "uac"
		}
	}
	interval, mine := c.seInterval, c.seRefresher == "uac"
	c.mu.Unlock()
	if interval > 0 && res != nil {
		who := "uac" // from the requester's point of view
		if mine {
			who = "uas"
		}
		res.AppendHeader(sip.NewHeader("Require", "timer"))
		res.AppendHeader(sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=%s", interval, who)))
	}
}

// sessionTimerTick runs once a second while the call is up.
func (c *Call) sessionTimerTick() {
	c.mu.Lock()
	interval, mine, last := c.seInterval, c.seRefresher == "uac", c.seLast
	c.mu.Unlock()
	if interval <= 0 {
		return
	}
	age := time.Since(last)
	if mine {
		if age < time.Duration(interval)*time.Second/2 {
			return
		}
		c.touchSession() // do not fire again while this refresh is in flight
		go c.refreshSession()
		return
	}
	// The far end must refresh; give up shortly before the session expires.
	margin := min(32, interval/3)
	if age > time.Duration(interval-margin)*time.Second {
		c.e.Rec.Note(c.ID, fmt.Sprintf("Session timer: the far end did not refresh the session within %d s — ending the call as RFC 4028 requires", interval-margin))
		select {
		case c.events <- "expired":
		default:
		}
		c.touchSession()
	}
}

func (c *Call) refreshSession() {
	sess, ms, _, err := c.dialog()
	if err != nil {
		return
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	res, err := c.reinvite(sess, ms, ms.Reoffer(ms.Held()), c.sessionHeaders()...)
	switch {
	case err != nil:
		c.e.Rec.Note(c.ID, "Session timer: the refresh re-INVITE got no answer ("+describeErr(err)+") — ending the call")
	case res.StatusCode == 408 || res.StatusCode == 481:
		c.e.Rec.Note(c.ID, fmt.Sprintf("Session timer: the refresh was answered %d %s, the far end no longer knows this call — ending it", res.StatusCode, res.Reason))
	case !res.IsSuccess():
		c.e.Rec.Note(c.ID, fmt.Sprintf("Session timer: the refresh was rejected with %d %s; will try again at the next interval", res.StatusCode, res.Reason))
		return
	default:
		c.e.Rec.Note(c.ID, "Session timer: session refreshed with a re-INVITE")
		return
	}
	select {
	case c.events <- "expired":
	default:
	}
}
