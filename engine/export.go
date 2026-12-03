package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// ExportText renders a session as a plain-text trace.
func ExportText(info SessionInfo, entries []Entry) []byte {
	var b bytes.Buffer
	_, _ = fmt.Fprintf(&b, "%s %s\nProfile: %s\nStarted: %s\nResult:  %s\nCall-ID: %s\n\n",
		strings.ToUpper(info.Kind), info.Target, info.Profile,
		info.Start.Format("2006-01-02 15:04:05.000 -0700"), info.Result, info.ID)
	for _, e := range entries {
		ts := e.Time.Format("15:04:05.000")
		if e.Note {
			_, _ = fmt.Fprintf(&b, "---- %s  NOTE: %s\n\n", ts, e.Summary)
			continue
		}
		arrow := "<<<<"
		dir := e.Local + " <- " + e.Remote
		if e.Out {
			arrow = ">>>>"
			dir = e.Local + " -> " + e.Remote
		}
		_, _ = fmt.Fprintf(&b, "%s %s  %s  %s\n%s\n\n", arrow, ts, e.Transport, dir,
			strings.TrimRight(strings.ReplaceAll(e.Raw, "\r\n", "\n"), "\n"))
	}
	return b.Bytes()
}

// ExportPCAP writes the SIP messages as a pcap file Wireshark can open.
// Packets are synthesised as UDP datagrams (also for TCP/TLS traffic, which
// was captured after decryption) using the real addresses and timestamps.
func ExportPCAP(entries []Entry) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	hdr := make([]byte, 24)
	le.PutUint32(hdr[0:], 0xa1b2c3d4)
	le.PutUint16(hdr[4:], 2)
	le.PutUint16(hdr[6:], 4)
	le.PutUint32(hdr[16:], 262144)
	le.PutUint32(hdr[20:], 101) // LINKTYPE_RAW
	_, _ = b.Write(hdr)

	for _, e := range entries {
		if e.Note || e.Raw == "" {
			continue
		}
		src, dst := e.Remote, e.Local
		if e.Out {
			src, dst = e.Local, e.Remote
		}
		sip, sport := parseAddr(src)
		dip, dport := parseAddr(dst)
		payload := []byte(e.Raw)
		if len(payload) > 65000 {
			payload = payload[:65000]
		}
		pkt := buildIPUDP(sip, dip, sport, dport, payload)
		rec := make([]byte, 16)
		le.PutUint32(rec[0:], uint32(e.Time.Unix()))
		le.PutUint32(rec[4:], uint32(e.Time.Nanosecond()/1000))
		le.PutUint32(rec[8:], uint32(len(pkt)))
		le.PutUint32(rec[12:], uint32(len(pkt)))
		_, _ = b.Write(rec)
		_, _ = b.Write(pkt)
	}
	return b.Bytes()
}

func parseAddr(s string) (net.IP, uint16) {
	h, ps, err := net.SplitHostPort(s)
	if err != nil {
		return net.IPv4zero, 0
	}
	ip := net.ParseIP(h)
	if ip == nil || ip.IsUnspecified() {
		ip = net.IPv4(127, 0, 0, 1)
	}
	p, _ := strconv.Atoi(ps)
	return ip, uint16(p)
}

func buildIPUDP(src, dst net.IP, sport, dport uint16, payload []byte) []byte {
	be := binary.BigEndian
	udp := make([]byte, 8+len(payload))
	be.PutUint16(udp[0:], sport)
	be.PutUint16(udp[2:], dport)
	be.PutUint16(udp[4:], uint16(len(udp)))
	copy(udp[8:], payload)

	s4, d4 := src.To4(), dst.To4()
	if s4 != nil && d4 != nil {
		ip := make([]byte, 20)
		ip[0] = 0x45
		be.PutUint16(ip[2:], uint16(20+len(udp)))
		ip[8] = 64
		ip[9] = 17
		copy(ip[12:], s4)
		copy(ip[16:], d4)
		var sum uint32
		for i := 0; i < 20; i += 2 {
			sum += uint32(be.Uint16(ip[i:]))
		}
		for sum>>16 != 0 {
			sum = sum&0xffff + sum>>16
		}
		be.PutUint16(ip[10:], ^uint16(sum))
		return append(ip, udp...)
	}
	ip := make([]byte, 40)
	ip[0] = 0x60
	be.PutUint16(ip[4:], uint16(len(udp)))
	ip[6] = 17
	ip[7] = 64
	copy(ip[8:], src.To16())
	copy(ip[24:], dst.To16())
	// IPv6 requires a UDP checksum
	var sum uint32
	add := func(p []byte) {
		for i := 0; i+1 < len(p); i += 2 {
			sum += uint32(be.Uint16(p[i:]))
		}
		if len(p)%2 == 1 {
			sum += uint32(p[len(p)-1]) << 8
		}
	}
	add(ip[8:40])
	sum += uint32(len(udp)) + 17
	add(udp)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	ck := ^uint16(sum)
	if ck == 0 {
		ck = 0xffff
	}
	be.PutUint16(udp[6:], ck)
	return append(ip, udp...)
}
