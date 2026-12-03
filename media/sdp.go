package media

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' || r == '\n' })
}

const (
	dtmfPT8k  = 101
	dtmfPT48k = 110
)

type localCand struct {
	typ     string // host | srflx | relay
	ip      string
	port    int
	relIP   string
	relPort int
}

type sdpParams struct {
	ip     string
	port   int
	specs  []CodecSpec
	ufrag  string // empty: no ICE
	pwd    string
	cands  []localCand
	sessID int64
	proto  string       // "RTP/AVP" (default) or "RTP/SAVP"
	crypto []cryptoLine // SDES-SRTP keys

	dir         string // a=sendrecv (default) | sendonly | recvonly | inactive
	version     int64  // o= session version, bumped for every new offer
	fingerprint string // DTLS-SRTP certificate fingerprint ("sha-256 AB:..")
	setup       string // DTLS role attribute: actpass | active | passive

	answerTag   int    // crypto tag chosen from the peer's SDP
	answerProto string // transport profile the peer used
}

func buildSDP(p sdpParams) []byte {
	fam := "IP4"
	if strings.Contains(p.ip, ":") {
		fam = "IP6"
	}
	if p.sessID == 0 {
		p.sessID = time.Now().Unix()
	}
	var pts []string
	need48 := false
	for _, s := range p.specs {
		pts = append(pts, strconv.Itoa(int(s.PT)))
		need48 = need48 || s.DTMFRate == 48000
	}
	if need48 {
		pts = append(pts, strconv.Itoa(dtmfPT48k))
	}
	pts = append(pts, strconv.Itoa(dtmfPT8k))

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "v=0\r\no=- %d %d IN %s %s\r\ns=SIPTester\r\nc=IN %s %s\r\nt=0 0\r\n", p.sessID, p.sessID+p.version, fam, p.ip, fam, p.ip)
	proto := p.proto
	if proto == "" {
		proto = "RTP/AVP"
	}
	_, _ = fmt.Fprintf(&b, "m=audio %d %s %s\r\n", p.port, proto, strings.Join(pts, " "))
	for _, c := range p.crypto {
		_, _ = fmt.Fprintf(&b, "a=crypto:%d %s inline:%s\r\n", c.tag, c.suite, c.key)
	}
	for _, s := range p.specs {
		_, _ = fmt.Fprintf(&b, "a=rtpmap:%d %s\r\n", s.PT, s.RTPMap)
		if s.FMTP != "" {
			_, _ = fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", s.PT, s.FMTP)
		}
	}
	if need48 {
		_, _ = fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/48000\r\na=fmtp:%d 0-16\r\n", dtmfPT48k, dtmfPT48k)
	}
	_, _ = fmt.Fprintf(&b, "a=rtpmap:%d telephone-event/8000\r\na=fmtp:%d 0-16\r\n", dtmfPT8k, dtmfPT8k)
	dir := p.dir
	if dir == "" {
		dir = "sendrecv"
	}
	_, _ = b.WriteString("a=ptime:20\r\na=" + dir + "\r\n")
	if p.fingerprint != "" {
		_, _ = fmt.Fprintf(&b, "a=fingerprint:%s\r\na=setup:%s\r\n", p.fingerprint, p.setup)
	}
	if p.ufrag != "" || p.fingerprint != "" {
		_, _ = b.WriteString("a=rtcp-mux\r\n")
	}
	if p.ufrag != "" {
		_, _ = fmt.Fprintf(&b, "a=ice-ufrag:%s\r\na=ice-pwd:%s\r\n", p.ufrag, p.pwd)
		for i, c := range p.cands {
			prio := 2130706431 // host
			extra := ""
			switch c.typ {
			case "srflx":
				prio = 1694498815
				extra = fmt.Sprintf(" raddr %s rport %d", c.relIP, c.relPort)
			case "relay":
				prio = 16777215
				extra = fmt.Sprintf(" raddr %s rport %d", c.relIP, c.relPort)
			}
			_, _ = fmt.Fprintf(&b, "a=candidate:%d 1 UDP %d %s %d typ %s%s\r\n", i+1, prio, c.ip, c.port, c.typ, extra)
		}
	}
	return []byte(b.String())
}

// remoteSDP is what we need from the peer's offer/answer.
type remoteSDP struct {
	addr   *net.UDPAddr
	pts    []int
	rtpmap map[int]string // lower-cased encoding, e.g. "opus/48000/2"
	ufrag  string
	pwd    string
	cands  []*net.UDPAddr
	proto  string
	crypto []cryptoLine

	fingerprint string
	setup       string
	dir         string // sendrecv when absent
	rtcpMux     bool
}

func parseSDP(body []byte) (remoteSDP, error) {
	r := remoteSDP{rtpmap: map[int]string{0: "pcmu/8000", 8: "pcma/8000", 18: "g729/8000"}}
	var sessIP, mediaIP string
	port := -1
	inAudio, seenMedia := false, false
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r", ""), "\n") {
		switch {
		case strings.HasPrefix(line, "c="):
			f := strings.Fields(line[2:])
			if len(f) >= 3 {
				ip := strings.Split(f[2], "/")[0]
				if !seenMedia {
					sessIP = ip
				} else if inAudio {
					mediaIP = ip
				}
			}
		case strings.HasPrefix(line, "m="):
			seenMedia = true
			f := strings.Fields(line[2:])
			inAudio = len(f) >= 4 && f[0] == "audio" && port < 0
			if inAudio {
				r.proto = strings.ToUpper(f[2])
				port, _ = strconv.Atoi(strings.Split(f[1], "/")[0])
				for _, p := range f[3:] {
					if n, err := strconv.Atoi(p); err == nil {
						r.pts = append(r.pts, n)
					}
				}
			}
		case strings.HasPrefix(line, "a=ice-ufrag:") && (inAudio || !seenMedia):
			r.ufrag = strings.TrimSpace(line[12:])
		case strings.HasPrefix(line, "a=ice-pwd:") && (inAudio || !seenMedia):
			r.pwd = strings.TrimSpace(line[10:])
		case inAudio && strings.HasPrefix(line, "a=rtpmap:"):
			f := strings.Fields(line[9:])
			if len(f) >= 2 {
				if n, err := strconv.Atoi(f[0]); err == nil {
					r.rtpmap[n] = strings.ToLower(f[1])
				}
			}
		case line == "a=sendonly" || line == "a=recvonly" || line == "a=inactive" || line == "a=sendrecv":
			if inAudio || !seenMedia {
				r.dir = line[2:]
			}
		case inAudio && line == "a=rtcp-mux":
			r.rtcpMux = true
		case strings.HasPrefix(line, "a=fingerprint:") && (inAudio || !seenMedia):
			r.fingerprint = strings.TrimSpace(line[14:])
		case strings.HasPrefix(line, "a=setup:") && (inAudio || !seenMedia):
			r.setup = strings.ToLower(strings.TrimSpace(line[8:]))
		case inAudio && strings.HasPrefix(line, "a=crypto:"):
			if c, ok := parseCrypto(line[9:]); ok {
				r.crypto = append(r.crypto, c)
			}
		case inAudio && strings.HasPrefix(line, "a=candidate:"):
			// foundation component transport priority ip port typ ...
			f := strings.Fields(line[12:])
			if len(f) >= 6 && f[1] == "1" && strings.EqualFold(f[2], "udp") {
				ip := net.ParseIP(f[4])
				p, _ := strconv.Atoi(f[5])
				if ip != nil && p > 0 {
					r.cands = append(r.cands, &net.UDPAddr{IP: ip, Port: p})
				}
			}
		}
	}
	if port < 0 {
		return r, fmt.Errorf("no audio stream in SDP")
	}
	ipStr := mediaIP
	if ipStr == "" {
		ipStr = sessIP
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return r, fmt.Errorf("no usable connection address in SDP (%q)", ipStr)
	}
	r.addr = &net.UDPAddr{IP: ip, Port: port}
	if r.dir == "" {
		r.dir = "sendrecv"
	}
	return r, nil
}

// pick selects the first payload type in the peer's list that we offered,
// and the telephone-event type that best matches its clock.
func (r remoteSDP) pick(offered []CodecSpec) (spec CodecSpec, pt uint8, dtmfPT uint8, dtmfRate int, err error) {
	found := false
	for _, n := range r.pts {
		name := strings.Split(r.rtpmap[n], "/")[0]
		for _, s := range offered {
			if strings.EqualFold(s.Name, name) && strings.EqualFold(strings.Split(s.RTPMap, "/")[1], strings.Split(r.rtpmap[n]+"/", "/")[1]) {
				spec, pt, found = s, uint8(n), true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		var names []string
		for _, n := range r.pts {
			if m := r.rtpmap[n]; m != "" {
				names = append(names, m)
			} else {
				names = append(names, strconv.Itoa(n))
			}
		}
		return spec, 0, 0, 0, fmt.Errorf("peer selected no codec we offered (it listed: %s)", strings.Join(names, ", "))
	}
	for _, n := range r.pts {
		m := r.rtpmap[n]
		if !strings.HasPrefix(m, "telephone-event/") {
			continue
		}
		rate, _ := strconv.Atoi(strings.Split(m, "/")[1])
		if dtmfPT == 0 || rate == spec.DTMFRate {
			dtmfPT, dtmfRate = uint8(n), rate
		}
	}
	return spec, pt, dtmfPT, dtmfRate, nil
}
