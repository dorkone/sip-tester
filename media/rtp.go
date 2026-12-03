package media

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/srtp/v3"
)

// Stats is a snapshot of an RTP session, shown live in the UI.
type Stats struct {
	LocalPort int
	Public    string // STUN-mapped address of the RTP socket, if discovered
	Sent      uint64
	Recv      uint64
	Lost      uint64
	Codec     string
	Remote    string // where we send
	RecvFrom  string // where packets actually come from
	ICE       string // "", "checking", "connected", "failed", "not offered by peer"
	SRTP      string // negotiated suite, "" when media is not encrypted
	Relay     string // TURN relay address allocated for this call
	Path      string // "direct" or "relay": how media is currently sent
	Audio     string // "" when the sound device works, else the reason it does not
	Quality          // jitter, loss, round trip, MOS estimate
	Held      bool   // we put the call on hold
}

// Config describes one media session.
type Config struct {
	PortMin, PortMax int
	UseAudio         bool
	Codecs           []string // preference order; empty = PCMU, PCMA
	STUNServers      []string // empty = no STUN
	ICE              bool
	LocalIP          string // interface address facing the peer
	AdvertisedIP     string // manual override for the SDP address
	PeerPublic       bool   // signalling peer has a public address
	SRTP             string // SRTPOff, SRTPOptional, SRTPRequired or SRTPDTLS
	TURNServer       string // host[:port] of a TURN server; empty = no relay
	TURNUser         string
	TURNPass         string
	TURNForce        bool   // send and receive all media through the relay
	TURNTransport    string // "UDP" (default), "TCP" or "TLS": how we reach the TURN server
	PlayFile         string // audio file sent instead of the microphone (looped)
	RecordPath       string // write a stereo WAV of the call here (left = sent, right = received)
	InputDevice      string // capture device name; "" = system default
	OutputDevice     string // playback device name; "" = system default
	Note             func(string)
}

// Session is one RTP audio stream bound to a local UDP port.
type Session struct {
	cfg   Config
	conn  *net.UDPConn
	note  func(string)
	audio atomic.Pointer[Audio]
	stun  STUN
	specs []CodecSpec
	ice   *iceAgent

	mu       sync.Mutex
	stats    Stats
	sdp      sdpParams
	remote   *net.UDPAddr // from SDP
	spec     CodecSpec
	sendPT   uint8
	dtmfPT   uint8
	dtmfRate int
	enc      Codec
	sending  bool
	noICE    bool

	dtls      *dtlsState // nil unless DTLS-SRTP is on
	dtlsHold  bool       // handshake in progress: send no media yet
	fatal     chan struct{}
	fatalOnce sync.Once

	turn *turnRelay // nil without a TURN allocation
	rxMu sync.Mutex // serialises packets from the direct socket and the relay
	rx   rxState

	srtpKeys    map[string]string // our key per suite
	srtpSuite   string
	srtpRemote  string
	srtpEnc     *srtp.Context
	srtpDec     atomic.Pointer[srtp.Context]
	srtpBlocked bool // SRTP required but not negotiated: send nothing
	srtpNoted   string

	q        quality // guarded by rxMu
	rtcpMux  bool
	rtcpConn *net.UDPConn
	txSSRC   atomic.Uint32
	txTS     atomic.Uint32
	txClock  atomic.Uint32
	txOctets atomic.Uint64

	v6        bool // session uses IPv6 sockets and addresses
	file      []int16
	filePos   int
	rec       *recorder
	tapMu     sync.Mutex
	tap       []int16 // decoded received audio waiting for the recorder
	held      atomic.Bool
	tones     chan byte
	remoteDir string

	muted  atomic.Bool
	sent   atomic.Uint64
	recv   atomic.Uint64
	lost   atomic.Uint64
	dtmf   chan byte
	closed chan struct{}
	once   sync.Once
}

// NewSession binds an RTP port in [PortMin, PortMax] (falling back to any
// free port) and starts receiving.
func NewSession(cfg Config) (*Session, error) {
	note := cfg.Note
	if note == nil {
		note = func(string) {}
	}
	var conn *net.UDPConn
	network := "udp4"
	if strings.Contains(cfg.LocalIP, ":") {
		network = "udp6"
	}
	if cfg.PortMin > 0 && cfg.PortMax >= cfg.PortMin {
		span := (cfg.PortMax-cfg.PortMin)/2 + 1
		start := rand.IntN(span)
		for i := 0; i < span && conn == nil; i++ {
			port := cfg.PortMin + ((start+i)%span)*2
			if port > cfg.PortMax {
				continue
			}
			conn, _ = net.ListenUDP(network, &net.UDPAddr{Port: port})
		}
	}
	if conn == nil {
		c, err := net.ListenUDP(network, &net.UDPAddr{})
		if err != nil {
			return nil, fmt.Errorf("bind RTP port: %w", err)
		}
		conn = c
		if cfg.PortMin > 0 {
			note(fmt.Sprintf("RTP: no free port in %d-%d, using %d instead", cfg.PortMin, cfg.PortMax, c.LocalAddr().(*net.UDPAddr).Port))
		}
	}
	s := &Session{cfg: cfg, conn: conn, note: note, dtmf: make(chan byte, 64), tones: make(chan byte, 64),
		closed: make(chan struct{}), fatal: make(chan struct{}), v6: network == "udp6"}
	if cfg.PlayFile != "" {
		if pcm, err := LoadAudio(cfg.PlayFile); err != nil {
			note("Audio file: " + err.Error() + " — using the microphone instead")
		} else {
			s.file = pcm
			note(fmt.Sprintf("Audio file: sending %s (%.1f s, looped) instead of the microphone", cfg.PlayFile, float64(len(pcm))/sampleRate))
		}
	}
	if cfg.RecordPath != "" {
		if r, err := newRecorder(cfg.RecordPath); err != nil {
			note("Recording: cannot create " + cfg.RecordPath + ": " + err.Error())
		} else {
			s.rec = r
		}
	}
	s.stats.LocalPort = conn.LocalAddr().(*net.UDPAddr).Port

	names := cfg.Codecs
	if len(names) == 0 {
		names = []string{"PCMU", "PCMA"}
	}
	for _, n := range names {
		if spec, ok := lookupCodec(n); ok {
			s.specs = append(s.specs, spec)
		} else {
			note(fmt.Sprintf("Codec %q is not available in this build and was left out of the offer", n))
		}
	}
	if len(s.specs) == 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("no usable codec configured")
	}
	if cfg.ICE {
		s.ice = newICE(s)
	}
	if cfg.SRTP == SRTPDTLS {
		d, err := newDTLS()
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("DTLS certificate: %w", err)
		}
		s.dtls = d
	} else if cfg.SRTP != SRTPOff {
		s.srtpKeys = map[string]string{}
		for _, su := range srtpSuites {
			s.srtpKeys[su.name] = newSRTPKey()
		}
	}
	// RTCP travels on the next port unless both sides agree to multiplex it.
	if rc, err := net.ListenUDP(network, &net.UDPAddr{Port: s.stats.LocalPort + 1}); err == nil {
		s.rtcpConn = rc
		go s.rtcpRecvLoop(rc)
	}
	if cfg.UseAudio {
		go s.openAudio()
	} else {
		s.stats.Audio = "disabled"
	}
	go s.recvLoop()
	return s, nil
}

func (s *Session) LocalPort() int { return s.stats.LocalPort }

func (s *Session) setICEState(state string) {
	s.mu.Lock()
	s.stats.ICE = state
	s.mu.Unlock()
}

// Offer builds the SDP offer. With STUN enabled it first asks a STUN server
// for the public mapping of the RTP socket (adds at most ~1.5 s).
func (s *Session) Offer() []byte {
	ip, port := s.cfg.LocalIP, s.LocalPort()
	cands := []localCand{{typ: "host", ip: s.cfg.LocalIP, port: port}}

	if len(s.cfg.STUNServers) > 0 && (s.cfg.PeerPublic || s.cfg.ICE) && !s.v6 {
		pub, via, symmetric, err := s.stun.Discover(s.conn, s.cfg.STUNServers)
		if err != nil {
			s.note("STUN: could not discover the public RTP address (" + err.Error() + "); offering the local address")
		} else {
			s.note(fmt.Sprintf("STUN: RTP port %d is seen from outside as %s (per %s)", port, pub, via))
			if symmetric {
				s.note("STUN: two servers reported different mappings, so this NAT is symmetric — the address above only holds towards the STUN server and the peer will probably not reach it. ICE, or a peer that sends media back to where ours comes from, is needed.")
			}
			s.mu.Lock()
			s.stats.Public = pub.String()
			s.mu.Unlock()
			if !pub.IP.Equal(net.ParseIP(s.cfg.LocalIP)) || pub.Port != port {
				cands = append(cands, localCand{typ: "srflx", ip: pub.IP.String(), port: pub.Port, relIP: s.cfg.LocalIP, relPort: port})
			}
			if s.cfg.PeerPublic {
				ip, port = pub.IP.String(), pub.Port
			}
		}
	}
	if s.cfg.AdvertisedIP != "" {
		ip, port = s.cfg.AdvertisedIP, s.LocalPort()
	}
	if s.cfg.TURNServer != "" && (s.cfg.ICE || s.cfg.TURNForce) && !s.v6 {
		tr, err := allocateTURN(s.cfg.TURNServer, s.cfg.TURNUser, s.cfg.TURNPass, s.cfg.TURNTransport)
		if err != nil {
			s.note("TURN: no relay available from " + s.cfg.TURNServer + " (" + err.Error() + ") — continuing without it")
		} else {
			ra := tr.addr()
			s.mu.Lock()
			s.turn = tr
			s.stats.Relay = ra.String()
			s.mu.Unlock()
			s.note(fmt.Sprintf("TURN: %s allocated relay address %s for this call", s.cfg.TURNServer, ra))
			go s.relayLoop(tr)
			relay := localCand{typ: "relay", ip: ra.IP.String(), port: ra.Port, relIP: ip, relPort: port}
			if s.cfg.TURNForce {
				cands = []localCand{relay}
				ip, port = relay.ip, relay.port
				s.note("TURN: all media for this call is forced through the relay")
			} else {
				cands = append(cands, relay)
			}
		}
	}
	p := sdpParams{ip: ip, port: port, specs: s.specs, sessID: time.Now().Unix()}
	if s.ice != nil {
		p.ufrag, p.pwd, p.cands = s.ice.lufrag, s.ice.lpwd, cands
	}
	if s.dtls != nil {
		p.proto, p.fingerprint, p.setup = "UDP/TLS/RTP/SAVP", s.dtls.fingerprint, "actpass"
	} else if s.cfg.SRTP != SRTPOff {
		for i, su := range srtpSuites {
			p.crypto = append(p.crypto, cryptoLine{tag: i + 1, suite: su.name, key: s.srtpKeys[su.name]})
		}
		if s.cfg.SRTP == SRTPRequired {
			p.proto = "RTP/SAVP"
		}
	}
	s.mu.Lock()
	s.sdp = p
	s.mu.Unlock()
	return buildSDP(p)
}

// Reoffer builds SDP for a re-INVITE we send: the negotiated codec only,
// with the media direction set for hold (sendonly) or normal (sendrecv).
func (s *Session) Reoffer(hold bool) []byte {
	s.held.Store(hold)
	s.mu.Lock()
	s.sdp.version++
	p := s.sdp
	if s.enc != nil {
		p.specs = []CodecSpec{s.spec}
	}
	p.dir = "sendrecv"
	if hold {
		p.dir = "sendonly"
	}
	if s.dtls != nil {
		// Keep the established DTLS association and role.
		s.dtls.mu.Lock()
		if s.dtls.started {
			p.setup = "passive"
			if s.dtls.client {
				p.setup = "active"
			}
		}
		s.dtls.mu.Unlock()
	} else if s.srtpSuite != "" {
		p.crypto = []cryptoLine{{tag: max(s.sdp.answerTag, 1), suite: s.srtpSuite, key: s.srtpKeys[s.srtpSuite]}}
	}
	s.mu.Unlock()
	return buildSDP(p)
}

// Held reports whether we put the call on hold.
func (s *Session) Held() bool { return s.held.Load() }

// Answer builds SDP for answering a re-INVITE: same address, negotiated codec only.
func (s *Session) Answer() []byte {
	s.mu.Lock()
	s.sdp.version++
	p := s.sdp
	switch s.remoteDir {
	case "sendonly":
		p.dir = "recvonly"
	case "recvonly":
		p.dir = "sendonly"
	case "inactive":
		p.dir = "inactive"
	}
	if s.held.Load() && p.dir != "inactive" && p.dir != "recvonly" {
		p.dir = "sendonly"
	}
	if s.enc != nil {
		p.specs = []CodecSpec{s.spec}
	}
	if s.dtls != nil {
		s.dtls.mu.Lock()
		p.crypto, p.setup = nil, "passive"
		if s.dtls.client {
			p.setup = "active"
		}
		s.dtls.mu.Unlock()
	} else if s.srtpSuite != "" {
		// As answerer: echo the offerer's tag and suite with our key.
		p.crypto = []cryptoLine{{tag: s.sdp.answerTag, suite: s.srtpSuite, key: s.srtpKeys[s.srtpSuite]}}
		p.proto = s.sdp.answerProto
	} else {
		p.crypto, p.proto = nil, ""
	}
	s.mu.Unlock()
	return buildSDP(p)
}

// SetRemoteSDP applies the peer's SDP (answer, early media, or re-INVITE).
func (s *Session) SetRemoteSDP(body []byte) error {
	r, err := parseSDP(body)
	if err != nil {
		return err
	}
	spec, pt, dpt, drate, err := r.pick(s.specs)
	if err != nil {
		return err
	}
	if err := s.negotiateSRTP(r); err != nil {
		return err
	}
	s.mu.Lock()
	changed := s.remote == nil || s.remote.String() != r.addr.String() || s.sendPT != pt || s.spec.Name != spec.Name
	if s.enc == nil || s.spec.Name != spec.Name {
		enc, err := spec.New()
		if err != nil {
			s.mu.Unlock()
			return err
		}
		s.enc = enc
	}
	s.remote, s.spec, s.sendPT, s.dtmfPT, s.dtmfRate = r.addr, spec, pt, dpt, drate
	prevDir := s.remoteDir
	s.remoteDir = r.dir
	s.rtcpMux = r.rtcpMux && (s.ice != nil || s.dtls != nil)
	s.stats.Codec = spec.Name
	if s.stats.Remote == "" {
		s.stats.Remote = r.addr.String()
	}
	s.mu.Unlock()

	if prevDir != "" && prevDir != r.dir && !s.held.Load() {
		switch r.dir {
		case "sendonly", "inactive":
			s.note("Media: the far end put the call on hold (a=" + r.dir + ")")
		case "sendrecv":
			s.note("Media: the far end resumed the call (a=sendrecv)")
		}
	}
	if changed {
		dt := "no telephone-event"
		if dpt != 0 {
			dt = fmt.Sprintf("telephone-event PT %d", dpt)
		}
		s.note(fmt.Sprintf("Media: peer expects RTP at %s, codec %s (PT %d), %s", r.addr, spec.Name, pt, dt))
		switch {
		case r.addr.IP.IsUnspecified():
			s.note("Media: the peer's SDP address is 0.0.0.0 (call on hold / no media destination)")
		case s.cfg.PeerPublic && (r.addr.IP.IsPrivate() || r.addr.IP.IsLoopback()):
			s.note(fmt.Sprintf("Media: the server is on a public address but its SDP points at the private address %s — unless it also rewrites media (symmetric RTP), expect one-way or no audio", r.addr.IP))
		}
	}
	if s.ice != nil {
		if r.ufrag != "" && r.pwd != "" && len(r.cands) > 0 {
			s.ice.start(r.ufrag, r.pwd, r.cands)
		} else {
			s.mu.Lock()
			first := !s.noICE
			s.noICE = true
			s.stats.ICE = "not offered by peer"
			s.mu.Unlock()
			if first {
				s.note("ICE: the peer's SDP has no ICE credentials/candidates, so it does not support ICE — using plain RTP to the SDP address")
			}
		}
	}
	return nil
}

// negotiateSRTP applies the peer's a=crypto lines according to our mode.
func (s *Session) negotiateSRTP(r remoteSDP) error {
	if s.dtls != nil {
		return s.negotiateDTLS(r)
	}
	if strings.Contains(r.proto, "UDP/TLS") || (r.fingerprint != "" && len(r.crypto) == 0 && strings.Contains(r.proto, "SAVP")) {
		s.mu.Lock()
		s.srtpBlocked = true
		s.mu.Unlock()
		return fmt.Errorf("the peer wants DTLS-SRTP (%s with a certificate fingerprint), which is not enabled for this user — no audio will be sent", r.proto)
	}
	secureProto := strings.Contains(r.proto, "SAVP")
	var pick *cryptoLine
	for i := range r.crypto {
		if _, ok := srtpProfile(r.crypto[i].suite); ok {
			pick = &r.crypto[i]
			break
		}
	}
	once := func(msg string) {
		s.mu.Lock()
		dup := s.srtpNoted == msg
		s.srtpNoted = msg
		s.mu.Unlock()
		if !dup {
			s.note(msg)
		}
	}
	block := func(msg string) error {
		s.mu.Lock()
		s.srtpBlocked = true
		s.mu.Unlock()
		return fmt.Errorf("%s", msg)
	}

	if s.cfg.SRTP == SRTPOff {
		if secureProto {
			return block("the peer requires SRTP (RTP/SAVP) but media encryption is off for this user — no audio will be sent")
		}
		return nil
	}
	if pick == nil {
		if len(r.crypto) > 0 {
			var suites []string
			for _, c := range r.crypto {
				suites = append(suites, c.suite)
			}
			once("SRTP: the peer offered only suites this tool does not implement (" + strings.Join(suites, ", ") + ")")
		}
		if s.cfg.SRTP == SRTPRequired {
			return block("SRTP is required for this user, but the peer's SDP has no usable a=crypto line (it answered with plain RTP) — no audio will be sent")
		}
		s.mu.Lock()
		s.srtpSuite, s.srtpEnc, s.srtpRemote = "", nil, ""
		s.stats.SRTP = ""
		s.mu.Unlock()
		s.srtpDec.Store(nil)
		once("SRTP: offered, but the peer did not accept it — media is NOT encrypted")
		return nil
	}

	s.mu.Lock()
	same := s.srtpSuite == pick.suite && s.srtpRemote == pick.key && s.srtpEnc != nil
	s.mu.Unlock()
	if same {
		return nil // e.g. 183 followed by 200 with the same keys
	}
	enc, err := srtpContext(pick.suite, s.srtpKeys[pick.suite])
	if err != nil {
		return block("SRTP: " + err.Error())
	}
	dec, err := srtpContext(pick.suite, pick.key)
	if err != nil {
		return block("SRTP: peer's key is unusable: " + err.Error())
	}
	s.mu.Lock()
	s.srtpSuite, s.srtpRemote, s.srtpEnc, s.srtpBlocked = pick.suite, pick.key, enc, false
	s.sdp.answerTag, s.sdp.answerProto = pick.tag, r.proto
	s.stats.SRTP = pick.suite
	s.mu.Unlock()
	s.srtpDec.Store(dec)
	once(fmt.Sprintf("SRTP: media is encrypted with %s (SDES keys from the SDP, crypto tag %d)", pick.suite, pick.tag))
	return nil
}

// dest is where RTP goes right now and whether it travels through the
// TURN relay; nil while ICE is still checking. Callers hold s.mu.
func (s *Session) dest() (*net.UDPAddr, bool) {
	if s.srtpBlocked || s.dtlsHold {
		return nil, false
	}
	return s.route()
}

// route is the current media path regardless of encryption state (the
// DTLS handshake itself travels on it). Callers hold s.mu.
func (s *Session) route() (*net.UDPAddr, bool) {
	forced := s.turn != nil && s.cfg.TURNForce
	if s.ice != nil {
		hold, sel, relay := s.ice.route()
		if hold {
			return nil, false
		}
		if sel != nil {
			return sel, relay
		}
	}
	return s.remote, forced
}

// write sends a datagram directly or through the relay.
func (s *Session) write(b []byte, to *net.UDPAddr, relay bool) error {
	if relay {
		s.mu.Lock()
		tr := s.turn
		s.mu.Unlock()
		if tr == nil {
			return fmt.Errorf("no relay")
		}
		_, err := tr.conn.WriteTo(b, to)
		return err
	}
	_, err := s.conn.WriteToUDP(b, to)
	return err
}

// relayLoop feeds packets arriving through the TURN relay into the session.
func (s *Session) relayLoop(tr *turnRelay) {
	buf := make([]byte, 2048)
	for {
		n, from, err := tr.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if ua, ok := from.(*net.UDPAddr); ok {
			s.handlePacket(buf[:n], ua, true)
		}
	}
}

// Fatal is closed when media becomes impossible after the call was set up
// (for example the DTLS handshake failed).
func (s *Session) Fatal() <-chan struct{} { return s.fatal }

// Blocked reports that media cannot flow because the encryption both
// sides require could not be agreed.
func (s *Session) Blocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srtpBlocked
}

// StartSending begins the 20 ms transmit loop (idempotent).
func (s *Session) StartSending() {
	s.mu.Lock()
	if s.sending {
		s.mu.Unlock()
		return
	}
	s.sending = true
	s.mu.Unlock()
	go s.sendLoop()
	go s.rtcpLoop()
}

func (s *Session) SetMute(m bool) { s.muted.Store(m) }

// SendDTMF queues digits (0-9 * # A-D) as RFC 4733 events.
func (s *Session) SendDTMF(digits string) {
	for _, c := range strings.ToUpper(digits) {
		if strings.ContainsRune("0123456789*#ABCD", c) {
			select {
			case s.dtmf <- byte(c):
			default:
			}
		}
	}
}

// SendTone queues digits as in-band audio tones (for peers without telephone-event).
func (s *Session) SendTone(digits string) {
	for _, c := range strings.ToUpper(digits) {
		if _, ok := dtmfFreqs[byte(c)]; ok && c < 128 {
			select {
			case s.tones <- byte(c):
			default:
			}
		}
	}
}

func (s *Session) Stats() Stats {
	s.mu.Lock()
	st := s.stats
	s.mu.Unlock()
	st.Sent, st.Recv, st.Lost = s.sent.Load(), s.recv.Load(), s.lost.Load()
	st.Quality = s.qualityNow()
	st.Held = s.held.Load()
	return st
}

func (s *Session) Close() {
	s.once.Do(func() {
		close(s.closed)
		_ = s.conn.Close()
		if s.rtcpConn != nil {
			_ = s.rtcpConn.Close()
		}
		s.mu.Lock()
		tr := s.turn
		s.mu.Unlock()
		if tr != nil {
			tr.close()
		}
		if a := s.audio.Swap(nil); a != nil {
			a.Close()
		}
		if s.dtls != nil {
			s.dtls.mu.Lock()
			dc := s.dtls.conn
			s.dtls.mu.Unlock()
			if dc != nil {
				go func() { _ = dc.Close() }() // sends close_notify; must not delay hang-up
			}
		}
		if s.rec != nil {
			if err := s.rec.close(); err != nil {
				s.note("Recording: " + s.rec.path + " could not be completed: " + err.Error())
			} else {
				s.note("Recording saved: " + s.rec.path + " (stereo: left = sent, right = received)")
			}
		}
		st := s.Stats()
		from := st.RecvFrom
		if from == "" {
			from = "nobody"
		}
		s.note(fmt.Sprintf("RTP summary: sent %d packets, received %d (from %s), %d lost in transit", st.Sent, st.Recv, from, st.Lost))
		if st.Recv > 0 {
			s.note("Quality: " + st.Quality.Describe())
		}
		if st.Sent > 50 && st.Recv == 0 {
			s.note("RTP: nothing was received on local port " + fmt.Sprint(st.LocalPort) + " — check NAT/firewall, or try STUN/ICE or an advertised IP in Settings")
		}
	})
}

// audioOpening is set while a sound-device open is in flight. Some audio
// backends block indefinitely when their server is unresponsive; signalling
// must never wait for them, and we must not pile up stuck attempts.
var audioOpening atomic.Bool

func (s *Session) audioFailed(reason string) {
	s.mu.Lock()
	s.stats.Audio = reason
	s.mu.Unlock()
	s.note("Audio: " + reason + " — sending silence instead of microphone audio (signalling and RTP are unaffected)")
}

func (s *Session) openAudio() {
	if !audioOpening.CompareAndSwap(false, true) {
		s.audioFailed("the system audio service is still not responding")
		return
	}
	type result struct {
		a   *Audio
		err error
	}
	ch := make(chan result, 1)
	go func() {
		a, err := OpenAudio(s.cfg.InputDevice, s.cfg.OutputDevice)
		audioOpening.Store(false)
		ch <- result{a, err}
	}()
	attach := func(r result) {
		if r.err != nil {
			s.audioFailed(r.err.Error())
			return
		}
		s.audio.Store(r.a)
		select {
		case <-s.closed: // call ended while the device was opening
			if a := s.audio.Swap(nil); a != nil {
				a.Close()
			}
		default:
		}
	}
	select {
	case r := <-ch:
		attach(r)
	case <-time.After(4 * time.Second):
		s.audioFailed("the system audio service did not respond within 4 s")
		go func() {
			if r := <-ch; r.err == nil { // it eventually came up
				s.mu.Lock()
				s.stats.Audio = ""
				s.mu.Unlock()
				attach(r)
			}
		}()
	}
}

// specForPT maps a received payload type to a codec.
func (s *Session) specForPT(pt uint8) (CodecSpec, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enc != nil && pt == s.sendPT {
		return s.spec, true
	}
	for _, sp := range s.specs {
		if sp.PT == pt {
			return sp, true
		}
	}
	return CodecSpec{}, false
}

// rxState is the receive-side state shared by the direct and relay readers.
type rxState struct {
	decoders map[uint8]Codec
	plain    []byte
	pcm      []int16
	lastSeq  uint16
	have     bool
	warned   bool
	srtpErrs int
}

func (s *Session) recvLoop() {
	buf := make([]byte, 2048)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		s.handlePacket(buf[:n], addr, false)
	}
}

// handlePacket processes one datagram (STUN or RTP) from either path.
func (s *Session) handlePacket(buf []byte, addr *net.UDPAddr, viaRelay bool) {
	s.rxMu.Lock()
	defer s.rxMu.Unlock()
	rx := &s.rx
	if rx.decoders == nil {
		rx.decoders, rx.plain, rx.pcm = map[uint8]Codec{}, make([]byte, 2048), make([]int16, 5760)
	}
	n := len(buf)
	if IsSTUN(buf) {
		if !s.stun.Handle(buf) && s.ice != nil {
			s.ice.handle(buf, addr, viaRelay)
		}
		return
	}
	if isDTLS(buf) {
		if s.dtls != nil {
			select {
			case s.dtls.in <- append([]byte(nil), buf...):
			default:
			}
		}
		return
	}
	if n < 12 || buf[0]>>6 != 2 {
		return
	}
	pt := buf[1] & 0x7F
	if pt >= 72 && pt <= 76 {
		s.handleRTCP(buf) // RTCP multiplexed on the RTP port
		return
	}
	if s.dtls != nil && s.srtpDec.Load() == nil {
		return // encrypted media before the handshake finished: cannot be read yet
	}
	if dec := s.srtpDec.Load(); dec != nil {
		plain, err := dec.DecryptRTP(rx.plain[:0], buf, nil)
		if err != nil {
			if rx.srtpErrs++; rx.srtpErrs == 1 {
				s.note(fmt.Sprintf("SRTP: a packet from %s failed authentication (%v) — the peer is sending plain RTP, or with a different key than its SDP announced", addr, err))
			}
			return
		}
		buf = plain
		n = len(buf)
	}
	hdr := 12 + int(buf[0]&0x0F)*4
	if buf[0]&0x10 != 0 && n >= hdr+4 {
		hdr += 4 + int(binary.BigEndian.Uint16(buf[hdr+2:]))*4
	}
	end := n
	if buf[0]&0x20 != 0 && end > hdr {
		end -= int(buf[end-1])
	}
	if hdr > end {
		return
	}
	seq := binary.BigEndian.Uint16(buf[2:])
	if rx.have {
		if d := seq - rx.lastSeq; d > 1 && d < 3000 {
			s.lost.Add(uint64(d - 1))
		}
	}
	rx.lastSeq, rx.have = seq, true

	if s.recv.Add(1) == 1 {
		how := ""
		if viaRelay {
			how = " through the TURN relay"
		}
		s.mu.Lock()
		s.stats.RecvFrom = addr.String()
		s.mu.Unlock()
		s.note(fmt.Sprintf("RTP: first packet received from %s%s (payload type %d)", addr, how, pt))
	}
	if !rx.warned {
		s.mu.Lock()
		r, _ := s.dest()
		s.mu.Unlock()
		if r != nil && (!r.IP.Equal(addr.IP) || r.Port != addr.Port) {
			rx.warned = true
			s.note(fmt.Sprintf("RTP: packets arrive from %s but we were told to send to %s (NAT or media relay in the path)", addr, r))
		}
	}
	s.rxStats(seq, binary.BigEndian.Uint32(buf[4:]), binary.BigEndian.Uint32(buf[8:]), pt)
	a := s.audio.Load()
	if (a == nil && s.rec == nil) || end == hdr {
		return
	}
	dec := rx.decoders[pt]
	if dec == nil {
		spec, ok := s.specForPT(pt)
		if !ok {
			return // telephone-event, comfort noise, unknown
		}
		var err error
		if dec, err = spec.New(); err != nil {
			return
		}
		rx.decoders[pt] = dec
	}
	if k := dec.Decode(buf[hdr:end], rx.pcm); k > 0 {
		if a != nil && !s.held.Load() {
			a.Play(rx.pcm[:k])
		}
		if s.rec != nil {
			s.tapMu.Lock()
			s.tap = append(s.tap, rx.pcm[:k]...)
			if extra := len(s.tap) - sampleRate; extra > 0 {
				s.tap = s.tap[:copy(s.tap, s.tap[extra:])]
			}
			s.tapMu.Unlock()
		}
	}
}

var dtmfCodes = map[byte]byte{'0': 0, '1': 1, '2': 2, '3': 3, '4': 4, '5': 5, '6': 6, '7': 7,
	'8': 8, '9': 9, '*': 10, '#': 11, 'A': 12, 'B': 13, 'C': 14, 'D': 15}

func (s *Session) sendLoop() {
	ssrc := rand.Uint32()
	seq := uint16(rand.Uint32())
	ts := rand.Uint32()
	pkt := make([]byte, 1500)
	scratch := make([]byte, 1500)
	wire := make([]byte, 1600)
	pcm := make([]int16, frameSize)
	rxFrame := make([]int16, frameSize)
	first := true
	var toneDigit byte
	toneLeft, gapLeft, tonePhase := 0, 0, 0

	// DTMF state: 8 packets of event, 3 end packets, 2 frames of pause.
	var ev byte
	var evTS uint32
	evStep := -1
	warnedDTMF := false

	next := time.Now()
	for {
		next = next.Add(20 * time.Millisecond)
		if d := time.Until(next); d > 0 {
			select {
			case <-s.closed:
				return
			case <-time.After(d):
			}
		} else if d < -200*time.Millisecond {
			next = time.Now()
		}
		select {
		case <-s.closed:
			return
		default:
		}

		s.mu.Lock()
		remote, viaRelay := s.dest()
		pt, dpt, drate, enc, step := s.sendPT, s.dtmfPT, s.dtmfRate, s.enc, s.spec.TSPer20
		crypt := s.srtpEnc
		if remote != nil {
			s.stats.Remote = remote.String()
			s.stats.Path = "direct"
			if viaRelay {
				s.stats.Path = "relay"
			}
		}
		s.mu.Unlock()

		a := s.audio.Load()
		if a != nil {
			a.ReadFrame(pcm) // always drain the microphone queue
		}
		switch {
		case s.muted.Load() || s.held.Load():
			clear(pcm)
		case s.file != nil:
			for i := range pcm {
				pcm[i] = s.file[s.filePos]
				if s.filePos++; s.filePos >= len(s.file) {
					s.filePos = 0
				}
			}
		case a == nil:
			clear(pcm)
		}
		// In-band DTMF: 160 ms of dual tone, then an 80 ms gap.
		if toneLeft == 0 && gapLeft == 0 {
			select {
			case d := <-s.tones:
				toneDigit, toneLeft, tonePhase = d, sampleRate*160/1000, 0
				s.note(fmt.Sprintf("DTMF: sending '%c' as in-band audio tones (%.0f + %.0f Hz)", d, dtmfFreqs[d][0], dtmfFreqs[d][1]))
			default:
			}
		}
		if toneLeft > 0 {
			f := dtmfFreqs[toneDigit]
			for i := range pcm {
				if toneLeft == 0 {
					break
				}
				t := float64(tonePhase) / sampleRate
				pcm[i] = int16(9000*math.Sin(2*math.Pi*f[0]*t) + 9000*math.Sin(2*math.Pi*f[1]*t))
				tonePhase++
				toneLeft--
			}
			if toneLeft == 0 {
				gapLeft = sampleRate * 80 / 1000
			}
		} else if gapLeft > 0 {
			gapLeft = max(0, gapLeft-frameSize)
		}
		if s.rec != nil && s.enc != nil {
			s.tapMu.Lock()
			k := copy(rxFrame, s.tap)
			s.tap = s.tap[:copy(s.tap, s.tap[k:])]
			s.tapMu.Unlock()
			clear(rxFrame[k:])
			s.rec.write(pcm, rxFrame)
		}
		if remote == nil || enc == nil {
			continue
		}

		if evStep < 0 {
			select {
			case d := <-s.dtmf:
				if dpt == 0 {
					if !warnedDTMF {
						warnedDTMF = true
						s.note("DTMF: peer did not negotiate telephone-event, digits not sent")
					}
				} else {
					ev, evTS, evStep = dtmfCodes[d], ts, 0
					s.note(fmt.Sprintf("DTMF: sending '%c' (RFC 4733 event %d)", d, ev))
				}
			default:
			}
		}

		pkt[0] = 0x80
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[8:], ssrc)
		n := 0
		switch {
		case evStep >= 0 && evStep <= 10:
			unit := drate / 50 // event duration units per 20 ms
			if unit <= 0 {
				unit = 160
			}
			pkt[1] = dpt
			if evStep == 0 {
				pkt[1] |= 0x80
			}
			binary.BigEndian.PutUint32(pkt[4:], evTS)
			dur := (evStep + 1) * unit
			pkt[12], pkt[13] = ev, 10
			if evStep >= 8 {
				dur = 8 * unit
				pkt[13] |= 0x80
			}
			binary.BigEndian.PutUint16(pkt[14:], uint16(dur))
			n = 16
			enc.Encode(pcm, scratch) // keep encoder state continuous
		case evStep > 10:
			enc.Encode(pcm, scratch) // inter-digit pause: send nothing
		default:
			pkt[1] = pt
			if first {
				pkt[1] |= 0x80
				first = false
			}
			binary.BigEndian.PutUint32(pkt[4:], ts)
			if k := enc.Encode(pcm, pkt[12:]); k > 0 {
				n = 12 + k
			}
		}
		if evStep >= 0 {
			if evStep++; evStep > 12 {
				evStep = -1
			}
		}
		ts += step
		s.txSSRC.Store(ssrc)
		s.txTS.Store(ts)
		s.txClock.Store(step * 50)
		if n > 0 {
			s.txOctets.Add(uint64(n - 12))
			out := pkt[:n]
			if crypt != nil {
				var err error
				if out, err = crypt.EncryptRTP(wire[:0], pkt[:n], nil); err != nil {
					out = nil
				}
			}
			if out != nil {
				if s.write(out, remote, viaRelay) == nil {
					s.sent.Add(1)
				}
			}
			seq++
		}
	}
}
