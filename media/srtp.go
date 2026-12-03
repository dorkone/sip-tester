package media

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/pion/srtp/v3"
)

// SRTP modes for Config.SRTP.
const (
	SRTPOff      = ""
	SRTPOptional = "optional" // offer keys on RTP/AVP; accept a plain answer
	SRTPRequired = "required" // offer RTP/SAVP; refuse plain media
)

// cryptoLine is one SDES a=crypto attribute (RFC 4568).
type cryptoLine struct {
	tag   int
	suite string
	key   string // base64 of master key (16 bytes) + salt (14 bytes)
}

// Suites we implement, in offer order.
var srtpSuites = []struct {
	name    string
	profile srtp.ProtectionProfile
}{
	{"AES_CM_128_HMAC_SHA1_80", srtp.ProtectionProfileAes128CmHmacSha1_80},
	{"AES_CM_128_HMAC_SHA1_32", srtp.ProtectionProfileAes128CmHmacSha1_32},
}

func srtpProfile(suite string) (srtp.ProtectionProfile, bool) {
	for _, s := range srtpSuites {
		if strings.EqualFold(s.name, suite) {
			return s.profile, true
		}
	}
	return 0, false
}

func newSRTPKey() string {
	b := make([]byte, 30)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func srtpContext(suite, key string) (*srtp.Context, error) {
	profile, ok := srtpProfile(suite)
	if !ok {
		return nil, fmt.Errorf("unsupported SRTP suite %s", suite)
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(key, "=")); err != nil {
			return nil, fmt.Errorf("SRTP key is not valid base64")
		}
	}
	if len(raw) != 30 {
		return nil, fmt.Errorf("SRTP key is %d bytes, expected 30 (16 key + 14 salt)", len(raw))
	}
	return srtp.CreateContext(raw[:16], raw[16:], profile)
}

// parseCrypto reads "1 AES_CM_128_HMAC_SHA1_80 inline:KEY|2^31|1:1 [params]".
func parseCrypto(v string) (cryptoLine, bool) {
	f := strings.Fields(v)
	if len(f) < 3 || !strings.HasPrefix(f[2], "inline:") {
		return cryptoLine{}, false
	}
	var c cryptoLine
	if _, err := fmt.Sscanf(f[0], "%d", &c.tag); err != nil {
		return c, false
	}
	c.suite = strings.ToUpper(f[1])
	c.key = strings.Split(strings.Split(f[2][7:], ";")[0], "|")[0]
	return c, true
}
