package engine

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/stun/v3"
)

// fakePeer is a minimal SIP server: digest-challenged REGISTER, OPTIONS,
// and INVITE handling driven by the dialled number.
type fakePeer struct {
	addr    string
	rtp     *net.UDPConn
	invites int
	pracks  chan string // RAck values received
	infos   chan string // bodies of INFO requests
	mu      sync.Mutex
	reinv   []string // SDP bodies of re-INVITEs received
	updates int
}

func startPeer(t *testing.T) *fakePeer { return startPeerOn(t, "udp4") }

// startPeerOn runs the peer on "udp4", "udp6" or "ws".
func startPeerOn(t *testing.T, network string) *fakePeer {
	t.Helper()
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("fakepeer"))
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := sipgo.NewServer(ua)
	host, rtpNet, fam := "127.0.0.1", "udp4", "IP4"
	if network == "udp6" {
		host, rtpNet, fam = "::1", "udp6", "IP6"
	}
	cli, _ := sipgo.NewClient(ua, sipgo.WithClientHostname(host))
	var conn *net.UDPConn
	var wsLn net.Listener
	var addr string
	var port int
	if network == "ws" {
		wsLn, err = net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr, port = wsLn.Addr().String(), wsLn.Addr().(*net.TCPAddr).Port
	} else {
		conn, err = net.ListenUDP(network, &net.UDPAddr{IP: net.ParseIP(host)})
		if err != nil {
			t.Skipf("cannot listen on %s: %v", network, err)
		}
		addr, port = conn.LocalAddr().String(), conn.LocalAddr().(*net.UDPAddr).Port
	}
	rtp, _ := net.ListenUDP(rtpNet, &net.UDPAddr{IP: net.ParseIP(host)})
	p := &fakePeer{addr: addr, rtp: rtp, pracks: make(chan string, 8), infos: make(chan string, 16)}

	go func() { // RTP echo
		buf := make([]byte, 2048)
		for {
			n, a, err := rtp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = rtp.WriteToUDP(buf[:n], a)
		}
	}()

	dialogs := sipgo.NewDialogServerCache(cli, sip.ContactHeader{
		Address: sip.Uri{Scheme: "sip", User: "peer", Host: host, Port: port}})

	challenge := func(req *sip.Request, tx sip.ServerTransaction, code int, hdr, authHdr string) bool {
		if req.GetHeader(authHdr) != nil {
			return false
		}
		res := sip.NewResponseFromRequest(req, code, "Unauthorized", nil)
		res.AppendHeader(sip.NewHeader(hdr, `Digest realm="test", nonce="abc123", algorithm=MD5`))
		_ = tx.Respond(res)
		return true
	}

	srv.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		if challenge(req, tx, 401, "WWW-Authenticate", "Authorization") {
			return
		}
		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		res.AppendHeader(sip.NewHeader("Expires", req.GetHeader("Expires").Value()))
		_ = tx.Respond(res)
	})
	srv.OnOptions(func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	})
	answerSDP := func(extra string) string {
		return fmt.Sprintf("v=0\r\no=- 1 1 IN %s %s\r\ns=-\r\nc=IN %s %s\r\nt=0 0\r\nm=audio %d RTP/AVP 8 101\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:101 telephone-event/8000\r\n%s",
			fam, host, fam, host, rtp.LocalAddr().(*net.UDPAddr).Port, extra)
	}
	srv.OnInfo(func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		p.infos <- string(req.Body())
	})
	srv.OnUpdate(func(req *sip.Request, tx sip.ServerTransaction) {
		p.mu.Lock()
		p.updates++
		p.mu.Unlock()
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	})
	srv.OnRefer(func(req *sip.Request, tx sip.ServerTransaction) {
		dlg, err := dialogs.MatchDialogRequest(req)
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "No dialog", nil))
			return
		}
		_ = tx.Respond(sip.NewResponseFromRequest(req, 202, "Accepted", nil))
		frag := "SIP/2.0 200 OK\r\n"
		if h := req.GetHeader("Refer-To"); h != nil && strings.Contains(h.Value(), "busy") {
			frag = "SIP/2.0 486 Busy Here\r\n"
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			n := sip.NewRequest(sip.NOTIFY, req.Contact().Address)
			n.AppendHeader(sip.NewHeader("Event", "refer"))
			n.AppendHeader(sip.NewHeader("Subscription-State", "terminated;reason=noresource"))
			n.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag"))
			n.SetBody([]byte(frag))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = dlg.Do(ctx, n)
		}()
	})
	srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		if to := req.To(); to != nil && to.Params.Has("tag") {
			// re-INVITE inside a call: hold/resume or session refresh.
			body := string(req.Body())
			p.mu.Lock()
			p.reinv = append(p.reinv, body)
			p.mu.Unlock()
			dir := ""
			if strings.Contains(body, "a=sendonly") {
				dir = "a=recvonly\r\n"
			}
			res := sip.NewResponseFromRequest(req, 200, "OK", []byte(answerSDP(dir)))
			res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "peer", Host: host, Port: port}})
			if h := req.GetHeader("Session-Expires"); h != nil {
				res.AppendHeader(sip.NewHeader("Session-Expires", h.Value()))
			}
			_ = tx.Respond(res)
			return
		}
		p.mu.Lock() // several calls can arrive at once (batch test)
		p.invites++
		p.mu.Unlock()
		user := req.Recipient.User
		switch {
		case strings.HasSuffix(user, "486"):
			_ = tx.Respond(sip.NewResponseFromRequest(req, 486, "Busy Here", nil))
			return
		case strings.HasSuffix(user, "407"):
			if challenge(req, tx, 407, "Proxy-Authenticate", "Proxy-Authorization") {
				return
			}
		}
		dlg, err := dialogs.ReadInvite(req, tx)
		if err != nil {
			return
		}
		_ = dlg.Respond(100, "Trying", nil)
		if strings.Contains(user, "rel") {
			// Two reliable provisionals; wait for each PRACK before going on.
			for rseq := 1; rseq <= 2; rseq++ {
				_ = dlg.Respond(183, "Session Progress", nil, sip.NewHeader("Require", "100rel"), sip.NewHeader("RSeq", fmt.Sprint(rseq)))
				select {
				case got := <-p.pracks:
					if !strings.HasPrefix(got, fmt.Sprintf("%d ", rseq)) {
						return
					}
				case <-time.After(3 * time.Second):
					_ = dlg.Respond(504, "No PRACK", nil)
					return
				}
			}
		}
		_ = dlg.Respond(180, "Ringing", nil)
		if strings.HasSuffix(user, "ring") {
			<-dlg.Context().Done()
			return
		}
		time.Sleep(100 * time.Millisecond)
		codec := "8 101\r\na=rtpmap:8 PCMA/8000"
		switch {
		case strings.HasSuffix(user, "opus"):
			codec = "111 101\r\na=rtpmap:111 opus/48000/2"
		case strings.HasSuffix(user, "g729"):
			codec = "18 101\r\na=rtpmap:18 G729/8000"
		}
		proto := "RTP/AVP"
		if strings.HasSuffix(user, "srtp") {
			// The RTP side of this peer only echoes, so it "answers" with the
			// caller's own first key: echoed packets then decrypt correctly.
			body := string(req.Body())
			if i := strings.Index(body, "a=crypto:1 "); i >= 0 {
				line, _, _ := strings.Cut(body[i:], "\r\n")
				codec += "\r\n" + line
				proto = "RTP/SAVP"
			}
		}
		sdp := fmt.Sprintf("v=0\r\no=- 1 1 IN %s %s\r\ns=-\r\nc=IN %s %s\r\nt=0 0\r\nm=audio %d %s %s\r\na=rtpmap:101 telephone-event/8000\r\n",
			fam, host, fam, host, rtp.LocalAddr().(*net.UDPAddr).Port, proto, codec)
		hdrs := []sip.Header{sip.NewHeader("Content-Type", "application/sdp")}
		if se := req.GetHeader("Session-Expires"); se != nil {
			secs, _ := parseSessionExpires(se.Value())
			switch {
			case strings.Contains(user, "seuas"):
				hdrs = append(hdrs, sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=uas", secs)))
			case strings.Contains(user, "seuac"):
				hdrs = append(hdrs, sip.NewHeader("Session-Expires", fmt.Sprintf("%d;refresher=uac", secs)))
			}
		}
		if err := dlg.Respond(200, "OK", []byte(sdp), hdrs...); err != nil {
			return
		}
		if strings.HasSuffix(user, "bye") {
			time.Sleep(400 * time.Millisecond)
			_ = dlg.Bye(context.Background())
			return
		}
		<-dlg.Context().Done()
	})
	srv.OnPrack(func(req *sip.Request, tx sip.ServerTransaction) {
		rack := ""
		if h := req.GetHeader("RAck"); h != nil {
			rack = h.Value()
		}
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		p.pracks <- rack
	})
	srv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) { _ = dialogs.ReadAck(req, tx) })
	srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) { _ = dialogs.ReadBye(req, tx) })

	if wsLn != nil {
		go func() { _ = srv.ServeWS(wsLn) }()
	} else {
		go func() { _ = srv.ServeUDP(conn) }()
	}
	t.Cleanup(func() { _ = ua.Close(); _ = rtp.Close() })
	return p
}

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	rec := NewRecorder("")
	t.Cleanup(rec.Close)
	e := New(rec)
	e.DisableAudio = true
	s := DefaultSettings()
	s.LocalPort = 0
	s.AdvertisedIP = "127.0.0.1"
	s.RTPPortMin, s.RTPPortMax = 0, 0
	if err := e.Start(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Stop)
	return e
}

func dump(t *testing.T, e *Engine, id string) string {
	info, entries, _ := e.Rec.Get(id, 0)
	out := string(ExportText(info, entries))
	t.Logf("\n%s", out)
	return out
}

func waitResult(t *testing.T, e *Engine, id string, want string) string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		info, _, _ := e.Rec.Get(id, 0)
		last = info.Result
		if strings.Contains(last, want) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	dump(t, e, id)
	t.Fatalf("result %q never contained %q", last, want)
	return ""
}

func TestOptions(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	id := e.Options(Profile{Name: "t", Mode: ModeDirect, Server: peer.addr, User: "1000"})
	waitResult(t, e, id, "200 OK")
}

func TestRegisterWithDigest(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{ID: "p1", Name: "acct", Mode: ModeRegister, Server: peer.addr, User: "alice", Password: "secret", Expires: 60}
	id := e.Register(p)
	waitResult(t, e, id, "Registered")
	if s, ok := e.RegState("p1"); !ok || s != "Registered" {
		t.Fatalf("state %q %v", s, ok)
	}
	e.Unregister("p1")
	waitResult(t, e, id, "Unregistered")
	out := dump(t, e, id)
	if !strings.Contains(out, "Authorization: Digest") || !strings.Contains(out, "Expires: 0") {
		t.Fatal("missing auth or unregister")
	}
}

func TestDirectCallLocalHangup(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "15550001111",
		Prefix: "99#", PAI: "15550001111", ExtraHeaders: "X-Test: yes\nX-Account: 42"}
	c, err := e.Call(p, "(555) 123-4567", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitResult(t, e, c.ID, "In call")
	time.Sleep(600 * time.Millisecond)
	c.SendDTMF("1", "")
	time.Sleep(400 * time.Millisecond)
	st, _ := c.MediaStats()
	if st.Sent < 20 || st.Recv < 20 || st.Codec != "PCMA" {
		t.Fatalf("rtp stats %+v", st)
	}
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	for _, want := range []string{"INVITE sip:99#5551234567@", "X-Test: yes", "P-Asserted-Identity: <sip:15550001111@127.0.0.1>",
		"From: <sip:15550001111@127.0.0.1>", "ACK sip:", "BYE sip:", "RTP: first packet", "DTMF: sending"} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q", want)
		}
	}
	if strings.Contains(out, "REGISTER") {
		t.Error("direct call must not register")
	}
}

func TestCallOutcomes(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "acct", Mode: ModeRegister, Server: peer.addr, User: "alice", Password: "secret"}

	c, _ := e.Call(p, "100486", nil)
	waitResult(t, e, c.ID, "486 Busy Here")

	c, _ = e.Call(p, "100bye", nil)
	waitResult(t, e, c.ID, "remote hangup")

	c, _ = e.Call(p, "100407", nil)
	waitResult(t, e, c.ID, "In call")
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	if out := dump(t, e, c.ID); !strings.Contains(out, "Proxy-Authorization: Digest") {
		t.Error("no proxy auth")
	}

	c, _ = e.Call(p, "100ring", nil)
	waitResult(t, e, c.ID, "In progress")
	time.Sleep(300 * time.Millisecond)
	if c.Info().State != StateRinging {
		t.Errorf("state %v", c.Info())
	}
	c.Hangup()
	waitResult(t, e, c.ID, "Cancelled")
	if out := dump(t, e, c.ID); !strings.Contains(out, "CANCEL sip:") {
		t.Error("no CANCEL")
	}
}

func TestNoResponse(t *testing.T) {
	e := newTestEngine(t)
	// A bound socket that never answers.
	dead, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer func() { _ = dead.Close() }()
	id := e.Options(Profile{Name: "t", Mode: ModeDirect, Server: dead.LocalAddr().String(), User: "x"})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if info, _, _ := e.Rec.Get(id, 0); info.Result != "In progress" {
			if !strings.Contains(info.Result, "No response") {
				t.Fatalf("result %q", info.Result)
			}
			_, entries, _ := e.Rec.Get(id, 0)
			if len(entries) < 4 {
				t.Fatalf("expected retransmissions in trace, got %d entries", len(entries))
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("never finished")
}

func TestPCAP(t *testing.T) {
	b := ExportPCAP([]Entry{{Time: time.Now(), Out: true, Local: "10.0.0.1:5060", Remote: "10.0.0.2:5060", Raw: "OPTIONS sip:x SIP/2.0\r\n\r\n"}})
	if len(b) != 24+16+28+len("OPTIONS sip:x SIP/2.0\r\n\r\n") {
		t.Fatalf("pcap size %d", len(b))
	}
}

func TestCodecNegotiationOverSIP(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1"}
	for num, want := range map[string]string{"1opus": "opus", "1g729": "G729", "100": "PCMA"} {
		c, _ := e.Call(p, num, nil)
		waitResult(t, e, c.ID, "In call")
		time.Sleep(500 * time.Millisecond)
		st, _ := c.MediaStats()
		if st.Codec != want || st.Recv < 10 {
			dump(t, e, c.ID)
			t.Fatalf("%s: stats %+v", num, st)
		}
		c.Hangup()
		waitResult(t, e, c.ID, "local hangup")
		info, entries, _ := e.Rec.Get(c.ID, 0)
		out := string(ExportText(info, entries))
		if !strings.Contains(out, "a=rtpmap:111 opus/48000/2") || !strings.Contains(out, "a=rtpmap:18 G729/8000") {
			t.Fatal("offer lacks opus/G729")
		}
	}
}

// With STUN on and a public peer, Via/Contact/SDP carry the mapped address,
// and ICE attributes are offered.
func TestSTUNAndICEInSignalling(t *testing.T) {
	stunConn, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer func() { _ = stunConn.Close() }()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := stunConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if m.Decode() != nil {
				continue
			}
			res, _ := stun.Build(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingSuccess,
				&stun.XORMappedAddress{IP: net.IPv4(198, 51, 100, 7), Port: from.Port + 1})
			_, _ = stunConn.WriteToUDP(res.Raw, from)
		}
	}()
	old := isPublicHost
	isPublicHost = func(string) bool { return true }
	defer func() { isPublicHost = old }()

	peer := startPeer(t)
	e := New(NewRecorder(""))
	e.DisableAudio = true
	s := DefaultSettings()
	s.LocalPort, s.RTPPortMin, s.RTPPortMax = 0, 0, 0
	s.STUN, s.STUNServers, s.ICE = true, stunConn.LocalAddr().String(), true
	if err := e.Start(s); err != nil {
		t.Fatal(err)
	}
	defer e.Stop()

	c, _ := e.Call(Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1"}, "100", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(400 * time.Millisecond)
	st, _ := c.MediaStats()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	_, _, _, port := e.snapshot()
	for _, want := range []string{
		fmt.Sprintf("Via: SIP/2.0/UDP 198.51.100.7:%d;", port+1),
		fmt.Sprintf("Contact: <sip:1@198.51.100.7:%d>", port+1),
		"c=IN IP4 198.51.100.7", "a=ice-ufrag:", "typ srflx raddr",
		"STUN: SIP socket", "STUN: RTP port", "ICE: the peer's SDP has no ICE",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q", want)
		}
	}
	if st.Recv < 5 {
		t.Errorf("media did not fall back to plain RTP: %+v", st)
	}
	if !strings.Contains(e.LocalInfo(), "public address 198.51.100.7") {
		t.Errorf("LocalInfo: %s", e.LocalInfo())
	}
}

// A user's own codec list decides what is offered, and in what order.
func TestPerProfileCodecs(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1", Codecs: "G729,PCMA"}
	c, _ := e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "In call")
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	if !strings.Contains(out, "RTP/AVP 18 8 101") || strings.Contains(out, "opus") || strings.Contains(out, "PCMU") {
		t.Fatal("offer does not follow the profile's codec list")
	}
}

func TestExportImportProfiles(t *testing.T) {
	src := []Profile{
		{ID: "a", Name: "Trunk", Mode: ModeDirect, Server: "1.2.3.4", User: "100", Password: "s3cret", Prefix: "9#", Codecs: "G729,PCMA", ExtraHeaders: "X-A: 1"},
		{ID: "b", Name: "PBX", Mode: ModeRegister, Server: "pbx.example.com", User: "200", Password: "pw", Transport: "TLS"},
	}
	plain, _ := ExportProfiles(src, false)
	if strings.Contains(string(plain), "s3cret") || strings.Contains(string(plain), `"id": "a"`) {
		t.Fatal("export leaked password or id")
	}
	got, err := ImportProfiles(plain, src)
	if err != nil || len(got) != 2 {
		t.Fatal(err, got)
	}
	if got[0].Name != "Trunk (2)" || got[0].ID == "" || got[0].ID == "a" || got[0].Password != "" ||
		got[0].Prefix != "9#" || got[0].Codecs != "G729,PCMA" || got[0].Mode != ModeDirect || got[1].Transport != "TLS" {
		t.Fatalf("%+v", got)
	}
	full, _ := ExportProfiles(src[:1], true)
	got, _ = ImportProfiles(full, nil)
	if got[0].Password != "s3cret" || got[0].Name != "Trunk" {
		t.Fatalf("%+v", got)
	}
	if _, err := ImportProfiles([]byte(`{"hello":1}`), nil); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := ImportProfiles([]byte(`not json`), nil); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSRTPOverSIP(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "pbx", Mode: ModeDirect, Server: peer.addr, User: "1", SRTP: "required"}

	c, _ := e.Call(p, "1srtp", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(500 * time.Millisecond)
	st, _ := c.MediaStats()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	if st.SRTP != "AES_CM_128_HMAC_SHA1_80" || st.Recv < 10 {
		t.Fatalf("stats %+v", st)
	}
	for _, want := range []string{"RTP/SAVP", "a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:", "SRTP: media is encrypted", "use TLS transport"} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q", want)
		}
	}

	// The peer answers plain RTP although SRTP is required: the call is ended.
	c, _ = e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "SRTP not negotiated")
	if out := dump(t, e, c.ID); !strings.Contains(out, "BYE sip:") || !strings.Contains(out, "SRTP is required") {
		t.Error("call was not torn down with an explanation")
	}

	// Optional: same peer, call stays up unencrypted.
	p.SRTP = "optional"
	c, _ = e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(300 * time.Millisecond)
	st, _ = c.MediaStats()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	if st.SRTP != "" || st.Recv < 5 {
		t.Fatalf("optional fallback: %+v", st)
	}
}

// Reliable provisional responses are PRACKed, and the dialog's CSeq
// numbering stays consistent afterwards (INVITE < PRACKs < BYE, ACK = INVITE).
func TestPRACK(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1"}
	cseq := func(out, method string) []int {
		var nums []int
		for _, m := range regexp.MustCompile(`(?m)^CSeq: (\d+) `+method+`\r?$`).FindAllStringSubmatch(out, -1) {
			n, _ := strconv.Atoi(m[1])
			nums = append(nums, n)
		}
		return nums
	}

	c, _ := e.Call(p, "1rel", nil)
	waitResult(t, e, c.ID, "In call")
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	inv, pr, ack, bye := cseq(out, "INVITE"), cseq(out, "PRACK"), cseq(out, "ACK"), cseq(out, "BYE")
	if len(inv) == 0 || len(pr) == 0 || len(ack) == 0 || len(bye) == 0 {
		t.Fatalf("missing requests: INVITE %v PRACK %v ACK %v BYE %v", inv, pr, ack, bye)
	}
	i := inv[0]
	if !strings.Contains(out, "Supported: 100rel") || !strings.Contains(out, fmt.Sprintf("RAck: 1 %d INVITE", i)) ||
		!strings.Contains(out, fmt.Sprintf("RAck: 2 %d INVITE", i)) {
		t.Error("offer or RAck wrong")
	}
	if ack[0] != i {
		t.Errorf("ACK CSeq %d, want the INVITE's %d", ack[0], i)
	}
	maxPrack := 0
	for _, n := range pr {
		maxPrack = max(maxPrack, n)
	}
	if maxPrack != i+2 || bye[0] <= maxPrack {
		t.Errorf("CSeq order wrong: INVITE %d, PRACK up to %d, BYE %d", i, maxPrack, bye[0])
	}

	// Remote hangup after PRACK still ends the call cleanly.
	c, _ = e.Call(p, "1relbye", nil)
	waitResult(t, e, c.ID, "remote hangup")

	// Turned off: no Supported header, and the peer's 100rel demand is not answered.
	p.Rel100 = Rel100Off
	c, _ = e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "In call")
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	if out := dump(t, e, c.ID); strings.Contains(out, "100rel") {
		t.Error("100rel offered although off")
	}
	p.Rel100 = Rel100Required
	c, _ = e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "In call")
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	if out := dump(t, e, c.ID); !strings.Contains(out, "Require: 100rel") {
		t.Error("Require: 100rel missing")
	}
}

// A peer that does not speak DTLS-SRTP: the call is refused media and ended.
func TestDTLSRequiredButPeerPlain(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "webrtc", Mode: ModeDirect, Server: peer.addr, User: "1", SRTP: "dtls"}
	c, _ := e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "SRTP not negotiated")
	out := dump(t, e, c.ID)
	for _, want := range []string{"UDP/TLS/RTP/SAVP", "a=fingerprint:sha-256 ", "a=setup:actpass", "no a=fingerprint", "BYE sip:"} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q", want)
		}
	}
}

func TestHoldResumeTransferAndInfoDTMF(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "pbx", Mode: ModeDirect, Server: peer.addr, User: "1", DTMF: DTMFInfo}
	c, _ := e.Call(p, "100", nil)
	if err := c.Hold(true); err == nil {
		t.Fatal("hold before answer must fail")
	}
	waitResult(t, e, c.ID, "In call")

	if err := c.Hold(true); err != nil {
		t.Fatal(err)
	}
	if !c.Held() {
		t.Fatal("not held")
	}
	if err := c.Hold(false); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	re := append([]string(nil), peer.reinv...)
	peer.mu.Unlock()
	if len(re) != 2 || !strings.Contains(re[0], "a=sendonly") || !strings.Contains(re[1], "a=sendrecv") || c.Held() {
		t.Fatalf("re-INVITEs: %q", re)
	}

	c.SendDTMF("7#", "") // account default: SIP INFO
	for _, want := range []string{"Signal=7", "Signal=#"} {
		select {
		case body := <-peer.infos:
			if !strings.Contains(body, want) {
				t.Fatalf("INFO body %q, want %s", body, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no INFO received")
		}
	}
	c.SendDTMF("5", DTMFInband) // per-call override
	c.SendDTMF("6", "rfc4733")
	time.Sleep(400 * time.Millisecond)

	// Failed transfer keeps the call; successful transfer ends it.
	if err := c.Transfer("busy"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if c.Info().State != StateInCall {
		t.Fatal("call ended although the transfer failed")
	}
	if err := c.Transfer("200"); err != nil {
		t.Fatal(err)
	}
	waitResult(t, e, c.ID, "transferred")
	out := dump(t, e, c.ID)
	for _, want := range []string{"REFER sip:", "Refer-To: <sip:200@", "Transfer failed", "Transfer succeeded", "Call placed on hold",
		"Call resumed", "with SIP INFO", "in-band audio tones", "RFC 4733 event 6", "BYE sip:"} {
		if !strings.Contains(out, want) {
			t.Errorf("trace lacks %q", want)
		}
	}
	// CSeq must keep increasing across every request we sent in the dialog.
	last := 0
	for _, m := range regexp.MustCompile(`(?m)^>>>>.*\n(INVITE|INFO|REFER|BYE) [^\n]*\n(?:[^\n]+\n)*?CSeq: (\d+) `).FindAllStringSubmatch(strings.ReplaceAll(out, "\r", ""), -1) {
		n, _ := strconv.Atoi(m[2])
		if n < last {
			t.Errorf("CSeq went backwards at %s: %d after %d", m[1], n, last)
		}
		last = n
	}
}

func TestSessionTimers(t *testing.T) {
	old := minSE
	minSE = 2
	defer func() { minSE = old }()
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "pbx", Mode: ModeDirect, Server: peer.addr, User: "1", SessionTimer: 2}

	// We are the refresher: a re-INVITE must go out about every second.
	c, _ := e.Call(p, "1seuac", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(3200 * time.Millisecond)
	peer.mu.Lock()
	n := len(peer.reinv)
	peer.mu.Unlock()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	if n < 2 || !strings.Contains(out, "Session-Expires: 2;refresher=uac") || !strings.Contains(out, "session refreshed") ||
		!strings.Contains(out, "Supported: 100rel, timer") {
		t.Fatalf("expected refreshes, saw %d", n)
	}

	// The far end is the refresher and never refreshes: we must end the call.
	c, _ = e.Call(p, "1seuas", nil)
	waitResult(t, e, c.ID, "session timer expired")
	if out := dump(t, e, c.ID); !strings.Contains(out, "did not refresh the session") {
		t.Error("no expiry explanation")
	}
}

func TestIPv6Call(t *testing.T) {
	peer := startPeerOn(t, "udp6")
	e := newTestEngine(t)
	s := DefaultSettings()
	s.LocalPort, s.RTPPortMin, s.RTPPortMax = 0, 0, 0
	if err := e.Start(s); err != nil { // no advertised IPv4 override this time
		t.Fatal(err)
	}
	c, _ := e.Call(Profile{Name: "v6", Mode: ModeDirect, Server: peer.addr, User: "1"}, "100", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(400 * time.Millisecond)
	st, _ := c.MediaStats()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	if st.Recv < 10 || !strings.Contains(out, "INVITE sip:100@[::1]:") || !strings.Contains(out, "c=IN IP6 ::1") ||
		!strings.Contains(out, "Via: SIP/2.0/UDP [::1]:") {
		t.Fatalf("IPv6 call wrong: %+v", st)
	}
}

func TestWebSocketCall(t *testing.T) {
	peer := startPeerOn(t, "ws")
	e := newTestEngine(t)
	p := Profile{Name: "ws", Mode: ModeDirect, Server: peer.addr, User: "1", Transport: "WS", WSPath: "/ws"}
	id := e.Options(p)
	waitResult(t, e, id, "200 OK")
	c, _ := e.Call(p, "100", nil)
	waitResult(t, e, c.ID, "In call")
	time.Sleep(300 * time.Millisecond)
	st, _ := c.MediaStats()
	c.Hangup()
	waitResult(t, e, c.ID, "local hangup")
	out := dump(t, e, c.ID)
	if st.Recv < 5 || !strings.Contains(out, "Via: SIP/2.0/WS ") || !strings.Contains(out, ";transport=ws") {
		t.Fatalf("WebSocket call wrong: %+v", st)
	}
}

func TestBatch(t *testing.T) {
	peer := startPeer(t)
	e := newTestEngine(t)
	p := Profile{Name: "trunk", Mode: ModeDirect, Server: peer.addr, User: "1"}
	run := func(number string, total, conc int) BatchProgress {
		done := make(chan BatchProgress, 1)
		maxLive := 0
		e.RunBatch(p, BatchOptions{Number: number, Total: total, Concurrent: conc, HoldSecs: 1}, func(bp BatchProgress) {
			maxLive = max(maxLive, bp.Started-bp.Finished)
			if !bp.Running {
				done <- bp
			}
		})
		select {
		case bp := <-done:
			if maxLive > conc {
				t.Errorf("%d calls at once, limit %d", maxLive, conc)
			}
			return bp
		case <-time.After(30 * time.Second):
			t.Fatal("batch never finished")
			return BatchProgress{}
		}
	}
	bp := run("100", 6, 3)
	t.Logf("\n%s", bp.Summary())
	if bp.Finished != 6 || bp.Answered != 6 || bp.Failed != 0 || bp.AvgSetup <= 0 || bp.AvgMOS < 4 || bp.NoAudio != 0 {
		t.Fatalf("%+v", bp)
	}
	bp = run("100486", 4, 2)
	if bp.Answered != 0 || bp.Failed != 4 || bp.Results["486 Busy Here"] != 4 {
		t.Fatalf("%+v", bp)
	}
}

func TestDNSNotes(t *testing.T) {
	if dnsNotes("127.0.0.1", "UDP") != nil {
		t.Error("IP addresses need no DNS notes")
	}
	notes := strings.Join(dnsNotes("localhost", "UDP"), "\n")
	if !strings.Contains(notes, "DNS: localhost →") {
		t.Errorf("notes: %s", notes)
	}
}

// Stopping must free the SIP port so that a restart (Settings → Save) can
// bind the same port again instead of drifting to another one.
func TestRestartKeepsPort(t *testing.T) {
	probe, _ := net.ListenUDP("udp4", &net.UDPAddr{})
	port := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()

	e := New(NewRecorder(""))
	e.DisableAudio = true
	s := DefaultSettings()
	s.LocalPort = port
	for i := 0; i < 3; i++ {
		if err := e.Start(s); err != nil {
			t.Fatal(err)
		}
		if info := e.LocalInfo(); !strings.Contains(info, fmt.Sprintf("UDP %d", port)) || strings.Contains(info, "busy") {
			t.Fatalf("start %d: %s", i+1, info)
		}
	}
	e.Stop()
	again, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
	if err != nil {
		t.Fatalf("port %d still held after Stop: %v", port, err)
	}
	_ = again.Close()
}
