package media

import (
	"context"
	"crypto"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	_ "crypto/sha1"
	_ "crypto/sha256"
	_ "crypto/sha512"

	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/srtp/v3"
)

// SRTPDTLS selects DTLS-SRTP (RFC 5763/5764): keys are agreed by a DTLS
// handshake on the media path and authenticated by certificate
// fingerprints exchanged in the SDP.
const SRTPDTLS = "dtls"

type dtlsState struct {
	cert        tls.Certificate
	fingerprint string // "sha-256 AB:CD:..."
	in          chan []byte

	mu       sync.Mutex
	remoteFP string
	client   bool
	started  bool
	keys     srtp.SessionKeys // kept for diagnostics/tests
	conn     *dtls.Conn       // closed with the session
	deadline time.Time
}

func newDTLS() (*dtlsState, error) {
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		return nil, err
	}
	return &dtlsState{cert: cert, fingerprint: "sha-256 " + fingerprintOf(crypto.SHA256, cert.Certificate[0]),
		in: make(chan []byte, 64)}, nil
}

func fingerprintOf(h crypto.Hash, der []byte) string {
	hh := h.New()
	_, _ = hh.Write(der)
	sum := hh.Sum(nil)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// checkFingerprint compares a certificate with an SDP a=fingerprint value.
func checkFingerprint(sdpValue string, der []byte) error {
	f := strings.Fields(sdpValue)
	if len(f) != 2 {
		return fmt.Errorf("malformed a=fingerprint %q", sdpValue)
	}
	var h crypto.Hash
	switch strings.ToLower(f[0]) {
	case "sha-1":
		h = crypto.SHA1
	case "sha-256":
		h = crypto.SHA256
	case "sha-384":
		h = crypto.SHA384
	case "sha-512":
		h = crypto.SHA512
	default:
		return fmt.Errorf("unsupported fingerprint hash %q", f[0])
	}
	if got := fingerprintOf(h, der); !strings.EqualFold(got, f[1]) {
		return fmt.Errorf("the certificate presented in the DTLS handshake does not match the fingerprint in the SDP (possible interception, or the SDP was rewritten in transit)")
	}
	return nil
}

// isDTLS reports whether a datagram on the media port is a DTLS record (RFC 7983).
func isDTLS(b []byte) bool { return len(b) >= 13 && b[0] >= 20 && b[0] <= 63 }

// dtlsPipe lets the DTLS stack use the session's media path (direct socket,
// ICE-selected pair or TURN relay) as its transport.
type dtlsPipe struct{ s *Session }

func (p dtlsPipe) ReadFrom(b []byte) (int, net.Addr, error) {
	d := p.s.dtls
	for {
		d.mu.Lock()
		dl := d.deadline
		d.mu.Unlock()
		if !dl.IsZero() && time.Now().After(dl) {
			return 0, nil, os.ErrDeadlineExceeded
		}
		select {
		case pkt := <-d.in:
			return copy(b, pkt), dtlsPeer, nil
		case <-p.s.closed:
			return 0, nil, net.ErrClosed
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (p dtlsPipe) WriteTo(b []byte, _ net.Addr) (int, error) {
	p.s.mu.Lock()
	to, relay := p.s.route()
	p.s.mu.Unlock()
	if to != nil {
		_ = p.s.write(b, to, relay)
	}
	return len(b), nil // lost flights are retransmitted by DTLS itself
}

func (p dtlsPipe) Close() error                     { return nil }
func (p dtlsPipe) LocalAddr() net.Addr              { return p.s.conn.LocalAddr() }
func (p dtlsPipe) SetDeadline(t time.Time) error    { return p.SetReadDeadline(t) }
func (p dtlsPipe) SetWriteDeadline(time.Time) error { return nil }
func (p dtlsPipe) SetReadDeadline(t time.Time) error {
	p.s.dtls.mu.Lock()
	p.s.dtls.deadline = t
	p.s.dtls.mu.Unlock()
	return nil
}

// dtlsPeer is a placeholder address: the real destination is whatever the
// session currently routes media to.
var dtlsPeer net.Addr = &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9}

var dtlsProfiles = map[dtls.SRTPProtectionProfile]struct {
	p    srtp.ProtectionProfile
	name string
}{
	dtls.SRTP_AES128_CM_HMAC_SHA1_80: {srtp.ProtectionProfileAes128CmHmacSha1_80, "AES_CM_128_HMAC_SHA1_80"},
	dtls.SRTP_AEAD_AES_128_GCM:       {srtp.ProtectionProfileAeadAes128Gcm, "AEAD_AES_128_GCM"},
}

// negotiateDTLS reads the peer's fingerprint/setup and starts the handshake.
func (s *Session) negotiateDTLS(r remoteSDP) error {
	fail := func(msg string) error {
		s.mu.Lock()
		s.srtpBlocked = true
		s.mu.Unlock()
		return fmt.Errorf("%s", msg)
	}
	if r.fingerprint == "" {
		return fail("DTLS-SRTP is on for this user, but the peer's SDP has no a=fingerprint (it does not do DTLS-SRTP) — no audio will be sent")
	}
	d := s.dtls
	d.mu.Lock()
	if d.started && d.remoteFP == r.fingerprint {
		d.mu.Unlock()
		return nil // same DTLS association (183 then 200, or a re-INVITE)
	}
	if d.started {
		d.mu.Unlock()
		return fail("the peer changed its DTLS fingerprint mid-call; renegotiation is not supported")
	}
	// RFC 5763: the answerer picks. "active" means the peer sends the ClientHello.
	d.client = !strings.EqualFold(r.setup, "active")
	d.remoteFP, d.started = r.fingerprint, true
	client := d.client
	d.mu.Unlock()

	s.mu.Lock()
	s.dtlsHold = true
	s.stats.SRTP = "DTLS handshake…"
	s.mu.Unlock()
	role := "server (waiting for the peer's ClientHello)"
	if client {
		role = "client"
	}
	s.note(fmt.Sprintf("DTLS-SRTP: peer offered setup:%s, starting the DTLS handshake on the media path as %s", orDash(r.setup), role))
	go s.dtlsHandshake(client)
	return nil
}

func orDash(v string) string {
	if v == "" {
		return "(none)"
	}
	return v
}

func (s *Session) dtlsHandshake(client bool) {
	d := s.dtls
	fail := func(msg string) {
		s.mu.Lock()
		s.srtpBlocked = true
		s.stats.SRTP = "DTLS failed"
		s.mu.Unlock()
		s.note("DTLS-SRTP: " + msg + " — no audio is possible")
		s.fatalOnce.Do(func() { close(s.fatal) })
	}
	certs := dtls.WithCertificates(d.cert)
	profiles := dtls.WithSRTPProtectionProfiles(dtls.SRTP_AES128_CM_HMAC_SHA1_80, dtls.SRTP_AEAD_AES_128_GCM)
	// The peer's identity is its SDP fingerprint, checked after the handshake,
	// so the certificate chain itself is not verified.
	noChain := dtls.WithInsecureSkipVerify(true)
	var conn *dtls.Conn
	var err error
	if client {
		conn, err = dtls.ClientWithOptions(dtlsPipe{s}, dtlsPeer, certs, profiles, noChain)
	} else {
		conn, err = dtls.ServerWithOptions(dtlsPipe{s}, dtlsPeer, certs, profiles, noChain,
			dtls.WithClientAuth(dtls.RequireAnyClientCert))
	}
	if err != nil {
		fail("could not start: " + err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	began := time.Now()
	if err := conn.HandshakeContext(ctx); err != nil {
		select {
		case <-s.closed:
			return
		default:
		}
		msg := err.Error()
		if ctx.Err() != nil {
			msg = "no DTLS answer from the peer within 12 s (it is not listening for DTLS on its media port, or the packets are being dropped)"
		}
		fail("handshake failed: " + msg)
		return
	}
	state, ok := conn.ConnectionState()
	if !ok || len(state.PeerCertificates) == 0 {
		fail("the peer presented no certificate")
		return
	}
	if err := checkFingerprint(d.remoteFP, state.PeerCertificates[0]); err != nil {
		fail(err.Error())
		return
	}
	sel, _ := conn.SelectedSRTPProtectionProfile()
	prof, known := dtlsProfiles[sel]
	if !known {
		fail("the peer selected an SRTP profile this tool does not implement")
		return
	}
	sc := &srtp.Config{Profile: prof.p}
	if err := sc.ExtractSessionKeysFromDTLS(&state, client); err != nil {
		fail("could not derive SRTP keys: " + err.Error())
		return
	}
	enc, err1 := srtp.CreateContext(sc.Keys.LocalMasterKey, sc.Keys.LocalMasterSalt, prof.p)
	dec, err2 := srtp.CreateContext(sc.Keys.RemoteMasterKey, sc.Keys.RemoteMasterSalt, prof.p)
	if err1 != nil || err2 != nil {
		fail("could not set up SRTP with the derived keys")
		return
	}
	d.mu.Lock()
	d.keys, d.conn = sc.Keys, conn
	d.mu.Unlock()
	s.srtpDec.Store(dec)
	s.mu.Lock()
	s.srtpEnc, s.dtlsHold = enc, false
	s.stats.SRTP = "DTLS-SRTP " + prof.name
	s.mu.Unlock()
	s.note(fmt.Sprintf("DTLS-SRTP: handshake completed in %s, peer certificate matches the SDP fingerprint, media is encrypted with %s",
		time.Since(began).Round(time.Millisecond), prof.name))
}
