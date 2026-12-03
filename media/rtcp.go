package media

import (
	"fmt"
	"math"
	"net"
	"time"

	"github.com/pion/rtcp"
)

// quality holds receive statistics (RFC 3550) and what the far end tells
// us about our own stream through RTCP.
type quality struct {
	// receive side — guarded by Session.rxMu
	clock       float64 // RTP clock rate of the stream being received
	ssrc        uint32
	baseSeq     uint16
	maxSeq      uint16
	cycles      uint32
	received    uint32
	prevExpect  uint32
	prevRecv    uint32
	lastTS      uint32
	lastArrival time.Time
	jitter      float64 // in RTP timestamp units
	started     bool

	// last sender report from the peer (for our reception reports)
	lastSR     uint32
	lastSRTime time.Time

	// far-end view of our stream, and round trip time
	rttMs        float64
	remoteLoss   float64
	remoteJitter float64
	haveRemote   bool
	haveRTT      bool
	rtcpSeen     bool
}

// rxStats updates loss and jitter estimates. Called with rxMu held.
func (s *Session) rxStats(seq uint16, ts uint32, ssrc uint32, pt uint8) {
	spec, ok := s.specForPT(pt)
	if !ok {
		return // DTMF events etc. do not follow the audio clock
	}
	q := &s.q
	now := time.Now()
	clock := float64(spec.TSPer20) * 50
	if !q.started || q.ssrc != ssrc || q.clock != clock {
		*q = quality{clock: clock, ssrc: ssrc, baseSeq: seq, maxSeq: seq, received: 1,
			lastTS: ts, lastArrival: now, started: true,
			rttMs: q.rttMs, remoteLoss: q.remoteLoss, remoteJitter: q.remoteJitter,
			haveRemote: q.haveRemote, haveRTT: q.haveRTT, rtcpSeen: q.rtcpSeen,
			lastSR: q.lastSR, lastSRTime: q.lastSRTime}
		return
	}
	q.received++
	if d := seq - q.maxSeq; d != 0 && d < 0x8000 {
		if seq < q.maxSeq {
			q.cycles++
		}
		q.maxSeq = seq
	}
	if ts != q.lastTS { // several packets can share a timestamp
		transit := now.Sub(q.lastArrival).Seconds()*q.clock - float64(int32(ts-q.lastTS))
		q.jitter += (math.Abs(transit) - q.jitter) / 16
		q.lastTS, q.lastArrival = ts, now
	}
}

// extSeq and expected are RFC 3550 A.3 helpers.
func (q *quality) extMax() uint32   { return q.cycles<<16 | uint32(q.maxSeq) }
func (q *quality) expected() uint32 { return q.extMax() - uint32(q.baseSeq) + 1 }

func ntpNow() uint64 {
	now := time.Now()
	sec := uint64(now.Unix()) + 2208988800
	frac := uint64(now.Nanosecond()) << 32 / 1e9
	return sec<<32 | frac
}

// rtcpInterval is how often reports are sent (RFC 3550 suggests ~5 s).
var rtcpInterval = 5 * time.Second

// rtcpLoop sends a sender report with a reception report periodically.
func (s *Session) rtcpLoop() {
	t := time.NewTicker(rtcpInterval)
	defer t.Stop()
	first := time.After(rtcpInterval / 5)
	for {
		select {
		case <-s.closed:
			return
		case <-first:
		case <-t.C:
		}
		s.sendRTCP()
	}
}

func (s *Session) sendRTCP() {
	ssrc := s.txSSRC.Load()
	if ssrc == 0 {
		return
	}
	now := ntpNow()
	sr := &rtcp.SenderReport{SSRC: ssrc, NTPTime: now, RTPTime: s.txTS.Load(),
		PacketCount: uint32(s.sent.Load()), OctetCount: uint32(s.txOctets.Load())}

	s.rxMu.Lock()
	q := &s.q
	if q.started {
		exp := q.expected()
		lost := int64(exp) - int64(q.received)
		expInt, recvInt := exp-q.prevExpect, q.received-q.prevRecv
		q.prevExpect, q.prevRecv = exp, q.received
		var frac uint8
		if expInt > 0 && expInt > recvInt {
			frac = uint8((uint64(expInt-recvInt) << 8) / uint64(expInt))
		}
		rr := rtcp.ReceptionReport{SSRC: q.ssrc, FractionLost: frac, TotalLost: uint32(max(lost, 0)) & 0xFFFFFF,
			LastSequenceNumber: q.extMax(), Jitter: uint32(q.jitter), LastSenderReport: q.lastSR}
		if q.lastSR != 0 {
			rr.Delay = uint32(time.Since(q.lastSRTime).Seconds() * 65536)
		}
		sr.Reports = []rtcp.ReceptionReport{rr}
	}
	s.rxMu.Unlock()

	raw, err := rtcp.Marshal([]rtcp.Packet{sr, rtcp.NewCNAMESourceDescription(ssrc, "siptester")})
	if err != nil {
		return
	}
	s.mu.Lock()
	to, relay := s.dest()
	mux, enc, conn := s.rtcpMux, s.srtpEnc, s.rtcpConn
	s.mu.Unlock()
	if to == nil {
		return
	}
	if enc != nil {
		if raw, err = enc.EncryptRTCP(nil, raw, nil); err != nil {
			return
		}
	}
	switch {
	case mux:
		_ = s.write(raw, to, relay)
	case conn != nil && !relay && s.ice == nil:
		_, _ = conn.WriteToUDP(raw, &net.UDPAddr{IP: to.IP, Port: to.Port + 1, Zone: to.Zone})
	}
}

// rtcpRecvLoop reads the separate RTCP socket (RTP port + 1).
func (s *Session) rtcpRecvLoop(conn *net.UDPConn) {
	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		s.rxMu.Lock()
		s.handleRTCP(buf[:n])
		s.rxMu.Unlock()
	}
}

// handleRTCP digests reports from the far end. Called with rxMu held.
func (s *Session) handleRTCP(b []byte) {
	if dec := s.srtpDec.Load(); dec != nil {
		plain, err := dec.DecryptRTCP(nil, b, nil)
		if err != nil {
			return
		}
		b = plain
	}
	pkts, err := rtcp.Unmarshal(b)
	if err != nil {
		return
	}
	q := &s.q
	ours := s.txSSRC.Load()
	clock := float64(s.txClock.Load())
	if !q.rtcpSeen {
		q.rtcpSeen = true
		go s.note("RTCP: the far end is sending quality reports")
	}
	use := func(reports []rtcp.ReceptionReport) {
		for _, r := range reports {
			if r.SSRC != ours {
				continue
			}
			q.haveRemote = true
			q.remoteLoss = float64(r.FractionLost) / 256 * 100
			if clock > 0 {
				q.remoteJitter = float64(r.Jitter) / clock * 1000
			}
			if r.LastSenderReport != 0 {
				nowMid := uint32(ntpNow() >> 16)
				rtt := float64(int32(nowMid-r.LastSenderReport-r.Delay)) / 65536 * 1000
				if rtt >= 0 && rtt < 10000 {
					q.rttMs, q.haveRTT = rtt, true
				}
			}
		}
	}
	for _, p := range pkts {
		switch v := p.(type) {
		case *rtcp.SenderReport:
			q.lastSR, q.lastSRTime = uint32(v.NTPTime>>16), time.Now()
			use(v.Reports)
		case *rtcp.ReceiverReport:
			use(v.Reports)
		}
	}
}

// Quality is the call-quality part of Stats.
type Quality struct {
	JitterMs       float64 // interarrival jitter of what we receive
	LossPct        float64 // loss of what we receive
	RTTMs          float64 // round trip time from RTCP; -1 when unknown
	RemoteLossPct  float64 // loss the far end reports for our stream; -1 when unknown
	RemoteJitterMs float64 // jitter the far end reports for our stream; -1 when unknown
	MOS            float64 // estimated mean opinion score (1.0–4.5); 0 before any audio
}

func (s *Session) qualityNow() Quality {
	s.rxMu.Lock()
	q := s.q
	s.rxMu.Unlock()
	out := Quality{RTTMs: -1, RemoteLossPct: -1, RemoteJitterMs: -1}
	if !q.started {
		return out
	}
	if q.clock > 0 {
		out.JitterMs = q.jitter / q.clock * 1000
	}
	if exp := q.expected(); exp > 0 && exp > q.received {
		out.LossPct = float64(exp-q.received) / float64(exp) * 100
	}
	if q.haveRTT {
		out.RTTMs = q.rttMs
	}
	if q.haveRemote {
		out.RemoteLossPct, out.RemoteJitterMs = q.remoteLoss, q.remoteJitter
	}
	out.MOS = estimateMOS(max(out.RTTMs, 0), out.JitterMs, out.LossPct)
	return out
}

// estimateMOS is the usual simplified E-model: delay and loss reduce an R
// factor of 93.2, which maps to a mean opinion score. It ignores the codec,
// so treat it as a network-quality indicator, not an absolute score.
func estimateMOS(rttMs, jitterMs, lossPct float64) float64 {
	latency := rttMs/2 + jitterMs*2 + 10
	r := 93.2
	if latency < 160 {
		r -= latency / 40
	} else {
		r -= (latency - 120) / 10
	}
	r -= lossPct * 2.5
	r = max(0, min(100, r))
	mos := 1 + 0.035*r + 0.000007*r*(r-60)*(100-r)
	return math.Round(max(1, min(4.5, mos))*10) / 10
}

func (q Quality) Describe() string {
	if q.MOS == 0 {
		return "no audio received"
	}
	s := fmt.Sprintf("MOS %.1f (estimate) · loss %.1f%% · jitter %.0f ms", q.MOS, q.LossPct, q.JitterMs)
	if q.RTTMs >= 0 {
		s += fmt.Sprintf(" · round trip %.0f ms", q.RTTMs)
	}
	if q.RemoteLossPct >= 0 {
		s += fmt.Sprintf(" · far end sees loss %.1f%%, jitter %.0f ms", q.RemoteLossPct, q.RemoteJitterMs)
	}
	return s
}
