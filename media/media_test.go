package media

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v3"
	"github.com/pion/turn/v4"
)

func TestG711RoundTrip(t *testing.T) {
	for s := -32768; s <= 32767; s += 7 {
		in := int16(s)
		u := int(ulawToLinear(linearToUlaw(in)))
		a := int(alawToLinear(linearToAlaw(in)))
		tol := abs(s)/16 + 40
		if abs(u-s) > tol || abs(a-s) > tol {
			t.Fatalf("%d -> ulaw %d alaw %d", s, u, a)
		}
	}
	if linearToUlaw(0) != 0xFF || linearToAlaw(0) != 0xD5 {
		t.Fatalf("silence encodes to %#x / %#x", linearToUlaw(0), linearToAlaw(0))
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Every codec must carry a 400 Hz tone through encode+decode with its
// energy roughly intact.
func TestCodecsCarryATone(t *testing.T) {
	for _, name := range []string{"PCMU", "PCMA", "opus", "G729"} {
		spec, ok := lookupCodec(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		enc, err := spec.New()
		if err != nil {
			t.Fatal(err)
		}
		dec, _ := spec.New()
		pcm := make([]int16, frameSize)
		out := make([]int16, 5760)
		pkt := make([]byte, 1500)
		var inE, outE float64
		bytes := 0
		for f := 0; f < 50; f++ {
			for i := range pcm {
				pcm[i] = int16(8000 * math.Sin(2*math.Pi*400*float64(f*frameSize+i)/sampleRate))
			}
			n := enc.Encode(pcm, pkt)
			if n <= 0 {
				t.Fatalf("%s: encode returned %d", name, n)
			}
			bytes += n
			k := dec.Decode(pkt[:n], out)
			if k != frameSize {
				t.Fatalf("%s: decoded %d samples, want %d", name, k, frameSize)
			}
			if f >= 10 { // skip codec warm-up
				for i := 0; i < k; i++ {
					inE += float64(pcm[i]) * float64(pcm[i])
					outE += float64(out[i]) * float64(out[i])
				}
			}
		}
		ratio := outE / inE
		t.Logf("%-5s %3d bytes/frame, energy ratio %.2f", name, bytes/50, ratio)
		if ratio < 0.4 || ratio > 1.8 {
			t.Errorf("%s: tone energy ratio %.2f", name, ratio)
		}
	}
}

func TestSDPNegotiation(t *testing.T) {
	offered := []CodecSpec{codecs["opus"], codecs["pcmu"], codecs["pcma"], codecs["g729"]}
	sdp := "v=0\r\no=- 1 1 IN IP4 1.2.3.4\r\ns=-\r\nc=IN IP4 1.2.3.4\r\nt=0 0\r\n" +
		"m=audio 4000 RTP/AVP 96 8 0 97 98\r\nc=IN IP4 5.6.7.8\r\na=rtpmap:96 opus/48000/2\r\n" +
		"a=rtpmap:97 telephone-event/8000\r\na=rtpmap:98 telephone-event/48000\r\n" +
		"a=ice-ufrag:abcd\r\na=ice-pwd:0123456789012345678901\r\n" +
		"a=candidate:1 1 UDP 2130706431 10.0.0.5 4000 typ host\r\na=candidate:2 2 UDP 1 10.0.0.5 4001 typ host\r\n" +
		"m=video 5000 RTP/AVP 99\r\nc=IN IP4 9.9.9.9\r\n"
	r, err := parseSDP([]byte(sdp))
	if err != nil {
		t.Fatal(err)
	}
	spec, pt, dpt, drate, err := r.pick(offered)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Name != "opus" || pt != 96 || dpt != 98 || drate != 48000 {
		t.Fatalf("%s pt=%d dtmf=%d/%d", spec.Name, pt, dpt, drate)
	}
	if r.addr.String() != "5.6.7.8:4000" || r.ufrag != "abcd" || len(r.cands) != 1 {
		t.Fatalf("%+v", r)
	}
	r, _ = parseSDP([]byte("v=0\r\nc=IN IP4 1.1.1.1\r\nm=audio 1 RTP/AVP 18 101\r\na=rtpmap:101 telephone-event/8000\r\n"))
	spec, pt, dpt, _, err = r.pick(offered)
	if err != nil {
		t.Fatal("g729: ", err)
	}
	if spec.Name != "G729" || pt != 18 || dpt != 101 {
		t.Fatalf("g729: %s %d %d", spec.Name, pt, dpt)
	}
	r, _ = parseSDP([]byte("v=0\r\nc=IN IP4 1.1.1.1\r\nm=audio 1 RTP/AVP 9\r\na=rtpmap:9 G722/8000\r\n"))
	if _, _, _, _, err := r.pick(offered); err == nil || !strings.Contains(err.Error(), "g722") {
		t.Fatalf("expected unsupported codec error, got %v", err)
	}
}

type notes struct {
	mu sync.Mutex
	l  []string
}

func (n *notes) add(s string) { n.mu.Lock(); n.l = append(n.l, s); n.mu.Unlock() }
func (n *notes) String() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.l, "\n")
}

// Two sessions exchange RTP with each codec.
func TestSessionsExchangeRTP(t *testing.T) {
	for _, name := range []string{"PCMU", "PCMA", "opus", "G729"} {
		var na, nb notes
		a, err := NewSession(Config{Codecs: []string{name}, LocalIP: "127.0.0.1", Note: na.add})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := NewSession(Config{Codecs: []string{"PCMU", "PCMA", "opus", "G729"}, LocalIP: "127.0.0.1", Note: nb.add})
		offer := a.Offer()
		b.Offer()
		if err := b.SetRemoteSDP(offer); err != nil {
			t.Fatal(err)
		}
		if err := a.SetRemoteSDP(b.Answer()); err != nil {
			t.Fatal(err)
		}
		a.StartSending()
		b.StartSending()
		time.Sleep(700 * time.Millisecond)
		a.SendDTMF("5")
		time.Sleep(500 * time.Millisecond)
		sa, sb := a.Stats(), b.Stats()
		a.Close()
		b.Close()
		if sa.Codec != name || sb.Codec != name || sa.Recv < 30 || sb.Recv < 30 {
			t.Errorf("%s: a=%+v b=%+v\n%s", name, sa, sb, na.String())
		}
		if !strings.Contains(na.String(), "DTMF: sending '5'") {
			t.Errorf("%s: no dtmf note", name)
		}
	}
}

// A tiny STUN server that reports a fixed "public" address.
func fakeSTUN(t *testing.T, mappedPort int) string {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if m.Decode() != nil {
				continue
			}
			port := from.Port
			if mappedPort != 0 {
				port = mappedPort
			}
			res, _ := stun.Build(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingSuccess,
				&stun.XORMappedAddress{IP: net.IPv4(198, 51, 100, 7), Port: port})
			_, _ = conn.WriteToUDP(res.Raw, from)
		}
	}()
	return conn.LocalAddr().String()
}

func TestSTUNPutsPublicAddressInSDP(t *testing.T) {
	var n notes
	s, _ := NewSession(Config{LocalIP: "192.168.1.20", PeerPublic: true, Note: n.add,
		STUNServers: []string{fakeSTUN(t, 0), fakeSTUN(t, 0)}})
	defer s.Close()
	offer := string(s.Offer())
	want := fmt.Sprintf("c=IN IP4 198.51.100.7\r\nt=0 0\r\nm=audio %d ", s.LocalPort())
	if !strings.Contains(offer, want) {
		t.Fatalf("offer lacks %q:\n%s\n%s", want, offer, n.String())
	}
	if strings.Contains(n.String(), "symmetric") {
		t.Error("false symmetric NAT warning")
	}

	// Different mapped ports from two servers = symmetric NAT.
	var n2 notes
	s2, _ := NewSession(Config{LocalIP: "192.168.1.20", PeerPublic: true, Note: n2.add,
		STUNServers: []string{fakeSTUN(t, 40000), fakeSTUN(t, 40002)}})
	defer s2.Close()
	s2.Offer()
	if !strings.Contains(n2.String(), "symmetric") {
		t.Errorf("no symmetric NAT warning:\n%s", n2.String())
	}

	// Unreachable server: falls back to the local address.
	dead, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer func() { _ = dead.Close() }()
	var n3 notes
	s3, _ := NewSession(Config{LocalIP: "192.168.1.20", PeerPublic: true, Note: n3.add, STUNServers: []string{dead.LocalAddr().String()}})
	defer s3.Close()
	if o := string(s3.Offer()); !strings.Contains(o, "c=IN IP4 192.168.1.20") || !strings.Contains(n3.String(), "could not discover") {
		t.Errorf("fallback failed:\n%s\n%s", o, n3.String())
	}
}

// Our ICE agent must interoperate with a real ICE stack (pion/ice).
func TestICEAgainstPion(t *testing.T) {
	var n notes
	s, err := NewSession(Config{ICE: true, LocalIP: "127.0.0.1", Note: n.add})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	offer := string(s.Offer())
	ufrag := regexp.MustCompile(`a=ice-ufrag:(\S+)`).FindStringSubmatch(offer)
	pwd := regexp.MustCompile(`a=ice-pwd:(\S+)`).FindStringSubmatch(offer)
	cand := regexp.MustCompile(`a=(candidate:\S+ 1 UDP \d+ 127\.0\.0\.1 \d+ typ host)`).FindStringSubmatch(offer)
	if ufrag == nil || pwd == nil || cand == nil {
		t.Fatalf("offer lacks ICE attributes:\n%s", offer)
	}

	agent, err := ice.NewAgentWithOptions(
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
		ice.WithIncludeLoopback(),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithIPFilter(func(ip net.IP) bool { return ip.IsLoopback() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = agent.Close() }()
	gathered := make(chan struct{})
	_ = agent.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(gathered)
		}
	})
	if err := agent.GatherCandidates(); err != nil {
		t.Fatal(err)
	}
	<-gathered
	locals, _ := agent.GetLocalCandidates()
	if len(locals) == 0 {
		t.Fatal("pion gathered no candidates")
	}
	rufrag, rpwd, _ := agent.GetLocalUserCredentials()
	rc, err := ice.UnmarshalCandidate(cand[1])
	if err != nil {
		t.Fatal(err)
	}
	_ = agent.AddRemoteCandidate(rc)

	// Answer SDP: c=/m= deliberately point at a dead port, so media can
	// only work if ICE really selects pion's candidate.
	answer := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 9 RTP/AVP 0 101\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\na=ice-ufrag:" + rufrag + "\r\na=ice-pwd:" + rpwd + "\r\n"
	for _, c := range locals {
		line := c.Marshal()
		if !strings.HasPrefix(line, "candidate:") {
			line = "candidate:" + line
		}
		answer += "a=" + line + "\r\n"
	}

	type accepted struct {
		c   *ice.Conn
		err error
	}
	ch := make(chan accepted, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		c, err := agent.Accept(ctx, ufrag[1], pwd[1])
		ch <- accepted{c, err}
	}()

	if err := s.SetRemoteSDP([]byte(answer)); err != nil {
		t.Fatal(err)
	}
	s.StartSending()
	acc := <-ch
	if acc.err != nil {
		t.Fatalf("pion did not connect: %v\n%s", acc.err, n.String())
	}
	// pion echoes whatever RTP it gets.
	go func() {
		buf := make([]byte, 1500)
		for {
			k, err := acc.c.Read(buf)
			if err != nil {
				return
			}
			_, _ = acc.c.Write(buf[:k])
		}
	}()
	time.Sleep(1200 * time.Millisecond)
	st := s.Stats()
	t.Logf("%+v\n%s", st, n.String())
	if st.ICE != "connected" || st.Recv < 20 || !strings.Contains(n.String(), "ICE: connected") {
		t.Fatalf("ICE media did not flow: %+v", st)
	}
}

// A peer without ICE must still get plain RTP.
func TestICEFallsBackWhenPeerHasNone(t *testing.T) {
	var n notes
	a, _ := NewSession(Config{ICE: true, LocalIP: "127.0.0.1", Note: n.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer a.Close()
	defer b.Close()
	offer := a.Offer()
	b.Offer()
	_ = b.SetRemoteSDP(offer)
	_ = a.SetRemoteSDP(b.Answer())
	a.StartSending()
	b.StartSending()
	time.Sleep(500 * time.Millisecond)
	if st := a.Stats(); st.Recv < 10 || st.Sent < 10 || st.ICE != "not offered by peer" {
		t.Fatalf("%+v\n%s", st, n.String())
	}
}

// Live check against the default public STUN servers (needs internet).
func TestLiveSTUNDefaults(t *testing.T) {
	if testing.Short() {
		t.Skip("network test")
	}
	conn, _ := net.ListenUDP("udp4", &net.UDPAddr{})
	defer func() { _ = conn.Close() }()
	var x STUN
	go func() {
		buf := make([]byte, 1500)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			x.Handle(buf[:n])
		}
	}()
	for _, srv := range SplitServers(DefaultSTUNServers) {
		a, err := x.Query(conn, srv, 3*time.Second)
		if err != nil {
			t.Errorf("%s: %v", srv, err)
			continue
		}
		t.Logf("%s reports a public mapping (port %d, public=%v)", srv, a.Port, !a.IP.IsPrivate())
	}
}

// Two sessions negotiate SDES-SRTP; what crosses the wire must be
// encrypted, and mismatched expectations must be reported, not hidden.
func TestSRTP(t *testing.T) {
	var na, nb notes
	a, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPRequired, Note: na.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPOptional, Note: nb.add})
	offer := string(a.Offer())
	if !strings.Contains(offer, "RTP/SAVP") || strings.Count(offer, "a=crypto:") != 2 {
		t.Fatalf("offer:\n%s", offer)
	}
	b.Offer()
	if err := b.SetRemoteSDP([]byte(offer)); err != nil {
		t.Fatal(err)
	}
	answer := string(b.Answer())
	if !strings.Contains(answer, "RTP/SAVP") || strings.Count(answer, "a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:") != 1 {
		t.Fatalf("answer:\n%s", answer)
	}
	if err := a.SetRemoteSDP([]byte(answer)); err != nil {
		t.Fatal(err)
	}

	// Sniff what A actually sends by pointing it at a tap first.
	tap, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer func() { _ = tap.Close() }()
	a.mu.Lock()
	peerAddr := a.remote
	a.remote = tap.LocalAddr().(*net.UDPAddr)
	a.mu.Unlock()
	a.StartSending()
	buf := make([]byte, 1500)
	_ = tap.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := tap.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	// Plain PCMU silence would be 12 + 160 bytes of 0xFF; SRTP adds a 10-byte tag and scrambles it.
	if n != 12+160+10 || strings.Count(string(buf[12:n-10]), "\xff") > 40 {
		t.Fatalf("packet does not look encrypted: %d bytes", n)
	}
	a.mu.Lock()
	a.remote = peerAddr
	a.mu.Unlock()

	b.StartSending()
	time.Sleep(700 * time.Millisecond)
	sa, sb := a.Stats(), b.Stats()
	a.Close()
	b.Close()
	if sa.SRTP != "AES_CM_128_HMAC_SHA1_80" || sb.SRTP != sa.SRTP || sa.Recv < 20 || sb.Recv < 20 {
		t.Fatalf("a=%+v b=%+v\n%s\n%s", sa, sb, na.String(), nb.String())
	}
	if strings.Contains(na.String()+nb.String(), "failed authentication") {
		t.Fatalf("auth failures:\n%s\n%s", na.String(), nb.String())
	}

	// Required, but the peer answers plain: no audio, clear error.
	var nc notes
	c, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPRequired, Note: nc.add})
	d, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer c.Close()
	defer d.Close()
	c.Offer()
	d.Offer()
	err = c.SetRemoteSDP(d.Answer())
	if err == nil || !strings.Contains(err.Error(), "SRTP is required") {
		t.Fatalf("expected SRTP-required error, got %v", err)
	}
	c.StartSending()
	time.Sleep(200 * time.Millisecond)
	if c.Stats().Sent != 0 {
		t.Fatal("sent plain RTP although SRTP was required")
	}

	// Optional, peer answers plain: falls back and says so.
	var ne notes
	e, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPOptional, Note: ne.add})
	f, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer e.Close()
	defer f.Close()
	eo := string(e.Offer())
	f.Offer()
	if !strings.Contains(eo, "RTP/AVP") || !strings.Contains(eo, "a=crypto:") {
		t.Fatalf("optional offer:\n%s", eo)
	}
	if err := f.SetRemoteSDP([]byte(eo)); err != nil {
		t.Fatal(err)
	}
	if err := e.SetRemoteSDP(f.Answer()); err != nil {
		t.Fatal(err)
	}
	e.StartSending()
	f.StartSending()
	time.Sleep(300 * time.Millisecond)
	if st := e.Stats(); st.SRTP != "" || st.Recv < 5 || !strings.Contains(ne.String(), "NOT encrypted") {
		t.Fatalf("%+v\n%s", st, ne.String())
	}

	// Wrong key from the peer: packets are rejected and the trace says why.
	var ng notes
	g, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPRequired, Note: ng.add})
	h, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPOptional})
	defer g.Close()
	defer h.Close()
	g.Offer()
	h.Offer()
	_ = h.SetRemoteSDP([]byte(string(g.Offer())))
	bad := regexp.MustCompile(`inline:\S+`).ReplaceAllString(string(h.Answer()), "inline:"+newSRTPKey())
	if err := g.SetRemoteSDP([]byte(bad)); err != nil {
		t.Fatal(err)
	}
	h.StartSending()
	time.Sleep(300 * time.Millisecond)
	if !strings.Contains(ng.String(), "failed authentication") {
		t.Fatalf("no auth failure note:\n%s", ng.String())
	}
}

// startTURN runs a real TURN server (pion/turn) on loopback.
func startTURN(t *testing.T) string {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const realm = "test"
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm: realm,
		AuthHandler: func(username, realm string, _ net.Addr) ([]byte, bool) {
			if username != "alice" {
				return nil, false
			}
			return turn.GenerateAuthKey(username, realm, "s3cret"), true
		},
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn: conn,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return conn.LocalAddr().String()
}

func TestTURNForcedRelay(t *testing.T) {
	srv := startTURN(t)
	var na notes
	a, _ := NewSession(Config{LocalIP: "127.0.0.1", TURNServer: srv, TURNUser: "alice", TURNPass: "s3cret", TURNForce: true, Note: na.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer a.Close()
	defer b.Close()
	offer := string(a.Offer())
	relay := a.Stats().Relay
	if relay == "" {
		t.Fatalf("no relay allocated:\n%s", na.String())
	}
	_, rport, _ := net.SplitHostPort(relay)
	if !strings.Contains(offer, "m=audio "+rport+" ") {
		t.Fatalf("offer does not advertise the relay port %s:\n%s", rport, offer)
	}
	b.Offer()
	if err := b.SetRemoteSDP([]byte(offer)); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRemoteSDP(b.Answer()); err != nil {
		t.Fatal(err)
	}
	a.StartSending()
	b.StartSending()
	time.Sleep(900 * time.Millisecond)
	sa, sb := a.Stats(), b.Stats()
	t.Logf("a=%+v\nb=%+v\n%s", sa, sb, na.String())
	if sa.Path != "relay" || sa.Recv < 20 || sb.Recv < 20 || sb.RecvFrom != relay {
		t.Fatalf("media did not flow through the relay")
	}

	// Wrong password: reported, and the call carries on without a relay.
	var nc notes
	c, _ := NewSession(Config{LocalIP: "127.0.0.1", TURNServer: srv, TURNUser: "alice", TURNPass: "wrong", TURNForce: true, Note: nc.add})
	defer c.Close()
	co := string(c.Offer())
	if c.Stats().Relay != "" || !strings.Contains(nc.String(), "TURN: no relay available") ||
		!strings.Contains(co, fmt.Sprintf("m=audio %d ", c.LocalPort())) {
		t.Fatalf("bad-credentials fallback failed:\n%s\n%s", nc.String(), co)
	}
}

// ICE where the only candidate we offer is the TURN relay, against pion/ice.
func TestICEThroughTURNAgainstPion(t *testing.T) {
	srv := startTURN(t)
	var n notes
	s, _ := NewSession(Config{ICE: true, LocalIP: "127.0.0.1", TURNServer: srv, TURNUser: "alice", TURNPass: "s3cret", TURNForce: true, Note: n.add})
	defer s.Close()
	offer := string(s.Offer())
	ufrag := regexp.MustCompile(`a=ice-ufrag:(\S+)`).FindStringSubmatch(offer)
	pwd := regexp.MustCompile(`a=ice-pwd:(\S+)`).FindStringSubmatch(offer)
	cands := regexp.MustCompile(`a=(candidate:\S+ 1 UDP \d+ \S+ \d+ typ \S+[^\r]*)`).FindAllStringSubmatch(offer, -1)
	if len(cands) != 1 || !strings.Contains(cands[0][1], "typ relay") {
		t.Fatalf("expected exactly one relay candidate:\n%s", offer)
	}
	agent, err := ice.NewAgentWithOptions(
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
		ice.WithIncludeLoopback(),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithIPFilter(func(ip net.IP) bool { return ip.IsLoopback() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = agent.Close() }()
	gathered := make(chan struct{})
	_ = agent.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(gathered)
		}
	})
	_ = agent.GatherCandidates()
	<-gathered
	locals, _ := agent.GetLocalCandidates()
	rufrag, rpwd, _ := agent.GetLocalUserCredentials()
	rc, err := ice.UnmarshalCandidate(cands[0][1])
	if err != nil {
		t.Fatal(err)
	}
	_ = agent.AddRemoteCandidate(rc)
	answer := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 9 RTP/AVP 0 101\r\n" +
		"a=rtpmap:101 telephone-event/8000\r\na=ice-ufrag:" + rufrag + "\r\na=ice-pwd:" + rpwd + "\r\n"
	for _, c := range locals {
		line := c.Marshal()
		if !strings.HasPrefix(line, "candidate:") {
			line = "candidate:" + line
		}
		answer += "a=" + line + "\r\n"
	}
	type accepted struct {
		c   *ice.Conn
		err error
	}
	ch := make(chan accepted, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		c, err := agent.Accept(ctx, ufrag[1], pwd[1])
		ch <- accepted{c, err}
	}()
	if err := s.SetRemoteSDP([]byte(answer)); err != nil {
		t.Fatal(err)
	}
	s.StartSending()
	acc := <-ch
	if acc.err != nil {
		t.Fatalf("pion did not connect through the relay: %v\n%s", acc.err, n.String())
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			k, err := acc.c.Read(buf)
			if err != nil {
				return
			}
			_, _ = acc.c.Write(buf[:k])
		}
	}()
	time.Sleep(1200 * time.Millisecond)
	st := s.Stats()
	t.Logf("%+v\n%s", st, n.String())
	if st.ICE != "connected (relay)" || st.Path != "relay" || st.Recv < 20 {
		t.Fatalf("relayed ICE media did not flow")
	}
}

// Two sessions negotiate DTLS-SRTP end to end (offerer + answerer).
func TestDTLSSRTP(t *testing.T) {
	var na, nb notes
	a, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS, Note: na.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS, Note: nb.add})
	defer a.Close()
	defer b.Close()
	offer := string(a.Offer())
	for _, want := range []string{"UDP/TLS/RTP/SAVP", "a=fingerprint:sha-256 ", "a=setup:actpass", "a=rtcp-mux"} {
		if !strings.Contains(offer, want) {
			t.Fatalf("offer lacks %q:\n%s", want, offer)
		}
	}
	b.Offer()
	if err := b.SetRemoteSDP([]byte(offer)); err != nil {
		t.Fatal(err)
	}
	answer := string(b.Answer())
	if !strings.Contains(answer, "a=setup:active") || !strings.Contains(answer, "a=fingerprint:sha-256 ") {
		t.Fatalf("answer:\n%s", answer)
	}
	if err := a.SetRemoteSDP([]byte(answer)); err != nil {
		t.Fatal(err)
	}
	a.StartSending()
	b.StartSending()
	time.Sleep(1500 * time.Millisecond)
	sa, sb := a.Stats(), b.Stats()
	t.Logf("a=%+v\nb=%+v\n%s\n--\n%s", sa, sb, na.String(), nb.String())
	if !strings.HasPrefix(sa.SRTP, "DTLS-SRTP ") || sa.SRTP != sb.SRTP || sa.Recv < 20 || sb.Recv < 20 {
		t.Fatal("DTLS-SRTP media did not flow")
	}
	if strings.Contains(na.String()+nb.String(), "failed authentication") {
		t.Fatal("SRTP auth failures after DTLS")
	}

	// A lying fingerprint must be caught.
	var nc notes
	c, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS, Note: nc.add})
	d, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS})
	defer c.Close()
	defer d.Close()
	co := c.Offer()
	d.Offer()
	_ = d.SetRemoteSDP(co)
	forged := regexp.MustCompile(`a=fingerprint:sha-256 \S+`).ReplaceAllString(string(d.Answer()),
		"a=fingerprint:sha-256 "+strings.TrimSuffix(strings.Repeat("AB:", 32), ":"))
	_ = c.SetRemoteSDP([]byte(forged))
	select {
	case <-c.Fatal():
	case <-time.After(5 * time.Second):
		t.Fatalf("forged fingerprint not detected:\n%s", nc.String())
	}
	if !strings.Contains(nc.String(), "does not match the fingerprint") || !c.Blocked() {
		t.Fatalf("wrong failure:\n%s", nc.String())
	}

	// Peer without DTLS: refused with a clear reason.
	e, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS})
	f, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer e.Close()
	defer f.Close()
	e.Offer()
	f.Offer()
	if err := e.SetRemoteSDP(f.Answer()); err == nil || !strings.Contains(err.Error(), "no a=fingerprint") {
		t.Fatalf("expected fingerprint error, got %v", err)
	}
}

// Independent check: OpenSSL as the DTLS client must derive the same SRTP
// keying material as we do (RFC 5764 exporter).
func TestDTLSSRTPAgainstOpenSSL(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not installed")
	}
	dir := t.TempDir()
	key, crt := dir+"/k.pem", dir+"/c.pem"
	if out, err := exec.Command(openssl, "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
		"-nodes", "-keyout", key, "-out", crt, "-days", "1", "-subj", "/CN=peer").CombinedOutput(); err != nil {
		t.Skipf("openssl req: %v %s", err, out)
	}
	fp, err := exec.Command(openssl, "x509", "-in", crt, "-noout", "-fingerprint", "-sha256").Output()
	if err != nil {
		t.Fatal(err)
	}
	_, fpHex, _ := strings.Cut(strings.TrimSpace(string(fp)), "=")

	var n notes
	s, _ := NewSession(Config{LocalIP: "127.0.0.1", SRTP: SRTPDTLS, Note: n.add})
	defer s.Close()
	s.Offer()
	// Reserve the port OpenSSL will send from, so our SDP "answer" can name it.
	tmp, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	peerPort := tmp.LocalAddr().(*net.UDPAddr).Port
	_ = tmp.Close()
	answer := fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d UDP/TLS/RTP/SAVP 0\r\na=setup:active\r\na=fingerprint:sha-256 %s\r\n", peerPort, fpHex)
	if err := s.SetRemoteSDP([]byte(answer)); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(openssl, "s_client", "-dtls1_2", "-connect", fmt.Sprintf("127.0.0.1:%d", s.LocalPort()),
		"-bind", fmt.Sprintf("127.0.0.1:%d", peerPort), "-cert", crt, "-key", key,
		"-use_srtp", "SRTP_AES128_CM_SHA1_80", "-keymatexport", "EXTRACTOR-dtls_srtp", "-keymatexportlen", "60")
	stdin, _ := cmd.StdinPipe()
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !strings.HasPrefix(s.Stats().SRTP, "DTLS-SRTP ") {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if !strings.HasPrefix(s.Stats().SRTP, "DTLS-SRTP ") {
		t.Fatalf("handshake with OpenSSL did not complete:\n%s\n%s", n.String(), out.String())
	}
	m := regexp.MustCompile(`Keying material: ([0-9A-Fa-f]+)`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("no keying material in openssl output:\n%s", out.String())
	}
	km, _ := hex.DecodeString(m[1])
	// RFC 5764: client key, server key, client salt, server salt. We are the server.
	s.dtls.mu.Lock()
	k := s.dtls.keys
	s.dtls.mu.Unlock()
	ours := append(append(append(append([]byte{}, k.RemoteMasterKey...), k.LocalMasterKey...), k.RemoteMasterSalt...), k.LocalMasterSalt...)
	if hex.EncodeToString(ours) != hex.EncodeToString(km) {
		t.Fatalf("keying material differs from OpenSSL's\nours:    %x\nopenssl: %x", ours, km)
	}
	t.Logf("OpenSSL and this tool derived identical SRTP keys\n%s", n.String())
}

// goertzel returns the relative power of freq in pcm (16 kHz).
func goertzel(pcm []int16, freq float64) float64 {
	w := 2 * math.Pi * freq / sampleRate
	c := 2 * math.Cos(w)
	var s1, s2 float64
	for _, v := range pcm {
		s0 := float64(v) + c*s1 - s2
		s2, s1 = s1, s0
	}
	return (s1*s1 + s2*s2 - c*s1*s2) / float64(len(pcm)) / float64(len(pcm))
}

func TestAudioFileFormats(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg needed to generate test files")
	}
	dir := t.TempDir()
	cases := map[string][]string{
		"wav16.wav": {"-ar", "44100", "-ac", "2"},
		"wav8.wav":  {"-ar", "8000", "-ac", "1", "-acodec", "pcm_mulaw"},
		"tone.mp3":  {"-ar", "44100", "-ac", "2"},
		"tone.flac": {"-ar", "48000", "-ac", "2"},
		"tone.ogg":  {"-ar", "44100", "-ac", "2", "-acodec", "libvorbis"},
		"tone.aac":  {"-ar", "44100", "-ac", "2"},
		"tone.m4a":  {"-ar", "44100", "-ac", "2"},
		"tone.opus": {"-ar", "48000", "-ac", "1"}, // not native: goes through ffmpeg
	}
	for name, args := range cases {
		path := dir + "/" + name
		cmd := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2"}, args...)
		if out, err := exec.Command(ff, append(cmd, path)...).CombinedOutput(); err != nil {
			t.Logf("skip %s: ffmpeg cannot create it (%s)", name, strings.TrimSpace(string(out)))
			continue
		}
		pcm, err := LoadAudio(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		secs := float64(len(pcm)) / sampleRate
		on, off := goertzel(pcm, 440), goertzel(pcm, 1000)
		t.Logf("%-10s %.2f s, 440 Hz power %.0f vs 1 kHz %.0f", name, secs, on, off)
		if secs < 1.8 || secs > 2.3 || on < 100*off || on < 1000 {
			t.Errorf("%s decoded wrongly: %.2f s, tone power %.0f / %.0f", name, secs, on, off)
		}
	}
	if _, err := LoadAudio("/etc/hostname"); err == nil {
		t.Error("garbage accepted as audio")
	}
}

// File playback, recording, in-band DTMF, hold and RTCP quality in one call.
func TestFileRecordToneHoldRTCP(t *testing.T) {
	old := rtcpInterval
	rtcpInterval = 400 * time.Millisecond
	defer func() { rtcpInterval = old }()

	dir := t.TempDir()
	// A 440 Hz source file, written with our own recorder.
	src := dir + "/src.wav"
	r, _ := newRecorder(src)
	tone := make([]int16, sampleRate)
	for i := range tone {
		tone[i] = int16(10000 * math.Sin(2*math.Pi*440*float64(i)/sampleRate))
	}
	r.write(tone, tone)
	_ = r.close()

	var na, nb notes
	a, _ := NewSession(Config{LocalIP: "127.0.0.1", PlayFile: src, Note: na.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1", RecordPath: dir + "/rec.wav", Note: nb.add})
	offer := a.Offer()
	b.Offer()
	_ = b.SetRemoteSDP(offer)
	_ = a.SetRemoteSDP(b.Answer())
	a.StartSending()
	b.StartSending()
	time.Sleep(1500 * time.Millisecond)

	st := a.Stats()
	if st.RTTMs < 0 || st.RemoteLossPct < 0 || st.MOS < 4 || st.JitterMs > 30 {
		t.Errorf("quality not measured: %+v\n%s", st.Quality, na.String())
	}
	t.Logf("quality: %s", st.Quality.Describe())

	a.SendTone("5")
	time.Sleep(500 * time.Millisecond)

	// Hold: our re-offer says sendonly, the far end notices and answers recvonly.
	hold := string(a.Reoffer(true))
	if !strings.Contains(hold, "a=sendonly") || !a.Stats().Held {
		t.Fatalf("hold offer:\n%s", hold)
	}
	_ = b.SetRemoteSDP([]byte(hold))
	if ans := string(b.Answer()); !strings.Contains(ans, "a=recvonly") {
		t.Fatalf("hold answer:\n%s", ans)
	}
	if !strings.Contains(nb.String(), "put the call on hold") {
		t.Errorf("hold not noted:\n%s", nb.String())
	}
	resume := string(a.Reoffer(false))
	_ = b.SetRemoteSDP([]byte(resume))
	if !strings.Contains(resume, "a=sendrecv") || !strings.Contains(nb.String(), "resumed the call") {
		t.Errorf("resume failed:\n%s", nb.String())
	}
	a.Close()
	b.Close()

	raw, err := os.ReadFile(dir + "/rec.wav")
	if err != nil || len(raw) < 44+4*sampleRate {
		t.Fatalf("recording missing or short: %v %d", err, len(raw))
	}
	var right []int16
	for i := 44; i+4 <= len(raw); i += 4 {
		right = append(right, int16(uint16(raw[i+2])|uint16(raw[i+3])<<8))
	}
	if p440, p1k := goertzel(right[:sampleRate], 440), goertzel(right[:sampleRate], 1000); p440 < 1000 || p440 < 50*p1k {
		t.Errorf("recorded audio lacks the 440 Hz file tone: %.0f vs %.0f", p440, p1k)
	}
	if lo, hi := goertzel(right, 770), goertzel(right, 1336); lo < 20 || hi < 20 {
		t.Errorf("recorded audio lacks the in-band DTMF '5' tones: %.1f / %.1f", lo, hi)
	}
	if !strings.Contains(nb.String(), "Recording saved") || !strings.Contains(na.String(), "Quality: MOS") {
		t.Errorf("missing notes:\n%s\n%s", na.String(), nb.String())
	}
}

func TestIPv6Media(t *testing.T) {
	if c, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback}); err != nil {
		t.Skip("no IPv6 loopback on this machine")
	} else {
		_ = c.Close()
	}
	a, _ := NewSession(Config{LocalIP: "::1"})
	b, _ := NewSession(Config{LocalIP: "::1"})
	defer a.Close()
	defer b.Close()
	offer := string(a.Offer())
	if !strings.Contains(offer, "c=IN IP6 ::1") {
		t.Fatalf("offer:\n%s", offer)
	}
	b.Offer()
	if err := b.SetRemoteSDP([]byte(offer)); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRemoteSDP(b.Answer()); err != nil {
		t.Fatal(err)
	}
	a.StartSending()
	b.StartSending()
	time.Sleep(500 * time.Millisecond)
	if sa, sb := a.Stats(), b.Stats(); sa.Recv < 10 || sb.Recv < 10 || !strings.HasPrefix(sa.RecvFrom, "[::1]:") {
		t.Fatalf("a=%+v b=%+v", sa, sb)
	}
}

func TestTURNOverTCP(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm: "test",
		AuthHandler: func(username, realm string, _ net.Addr) ([]byte, bool) {
			return turn.GenerateAuthKey(username, realm, "s3cret"), username == "alice"
		},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener: ln,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	var na notes
	a, _ := NewSession(Config{LocalIP: "127.0.0.1", TURNServer: ln.Addr().String(), TURNUser: "alice", TURNPass: "s3cret",
		TURNForce: true, TURNTransport: "TCP", Note: na.add})
	b, _ := NewSession(Config{LocalIP: "127.0.0.1"})
	defer a.Close()
	defer b.Close()
	offer := a.Offer()
	if a.Stats().Relay == "" {
		t.Fatalf("no relay over TCP:\n%s", na.String())
	}
	b.Offer()
	_ = b.SetRemoteSDP(offer)
	_ = a.SetRemoteSDP(b.Answer())
	a.StartSending()
	b.StartSending()
	time.Sleep(800 * time.Millisecond)
	if sa, sb := a.Stats(), b.Stats(); sa.Path != "relay" || sa.Recv < 15 || sb.Recv < 15 {
		t.Fatalf("a=%+v\nb=%+v\n%s", sa, sb, na.String())
	}
}

// lockedBuffer collects a child process's output while the test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
