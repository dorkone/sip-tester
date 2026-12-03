package engine

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"siptester/media"
)

const (
	ModeRegister = "register" // account that registers and answers digest challenges
	ModeDirect   = "direct"   // server-to-server style trunk: no REGISTER, IP/prefix auth
)

// Profile is one selectable "user" in the left column.
type Profile struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Mode         string `json:"mode"`
	Server       string `json:"server"`    // host or host:port
	Transport    string `json:"transport"` // UDP | TCP | TLS
	Proxy        string `json:"proxy"`     // optional outbound proxy host:port
	User         string `json:"user"`      // SIP user / caller ID number
	AuthUser     string `json:"authUser"`
	Password     string `json:"password"`
	DisplayName  string `json:"displayName"`
	FromDomain   string `json:"fromDomain"`
	Prefix       string `json:"prefix"` // tech prefix prepended to dialled numbers
	PAI          string `json:"pai"`    // P-Asserted-Identity
	ExtraHeaders string `json:"extraHeaders"`
	Expires      int    `json:"expires"`
	Codecs       string `json:"codecs"`       // enabled codecs in priority order; empty = Settings default
	SRTP         string `json:"srtp"`         // "", "optional", "required" (SDES keys in SDP) or "dtls"
	Rel100       string `json:"rel100"`       // reliable provisional responses: "" (supported), "off", "required"
	DTMF         string `json:"dtmf"`         // default DTMF method: "" (RFC 4733), "info", "inband"
	SessionTimer int    `json:"sessionTimer"` // RFC 4028 Session-Expires in seconds; 0 = off
	WSPath       string `json:"wsPath"`       // URL path for WS/WSS transports, e.g. /ws
}

// DTMF methods.
const (
	DTMFRFC4733 = ""       // telephone-event RTP packets
	DTMFInfo    = "info"   // SIP INFO, application/dtmf-relay
	DTMFInband  = "inband" // audio tones in the voice stream
)

// Values for Profile.Rel100.
const (
	Rel100Supported = ""
	Rel100Off       = "off"
	Rel100Required  = "required"
)

// ServerHostPort splits Server into host and port (0 when not given).
func (p Profile) ServerHostPort() (string, int) { return splitHostPort(p.Server) }

func splitHostPort(s string) (string, int) {
	s = strings.TrimSpace(s)
	if h, ps, err := net.SplitHostPort(s); err == nil {
		port, _ := strconv.Atoi(ps)
		return h, port
	}
	return strings.Trim(s, "[]"), 0
}

func (p Profile) transport() string {
	t := strings.ToUpper(strings.TrimSpace(p.Transport))
	if t == "" {
		return "UDP"
	}
	return t
}

func (p Profile) authUser() string {
	if p.AuthUser != "" {
		return p.AuthUser
	}
	return p.User
}

// Settings are global, not per profile.
type Settings struct {
	LocalPort     int    `json:"localPort"`
	AdvertisedIP  string `json:"advertisedIP"`
	RTPPortMin    int    `json:"rtpPortMin"`
	RTPPortMax    int    `json:"rtpPortMax"`
	UserAgent     string `json:"userAgent"`
	TLSVerify     bool   `json:"tlsVerify"`
	IgnoreContact bool   `json:"ignoreContact"`
	RingTimeout   int    `json:"ringTimeout"`
	Codecs        string `json:"codecs"`      // preference order, e.g. "opus,PCMU,PCMA,G729"
	STUN          bool   `json:"stun"`        // discover public addresses via STUN
	STUNServers   string `json:"stunServers"` // comma separated host:port list
	ICE           bool   `json:"ice"`         // offer ICE candidates and run connectivity checks
	TURNServer    string `json:"turnServer"`  // host[:port]; empty = no TURN
	TURNUser      string `json:"turnUser"`
	TURNPass      string `json:"turnPass"`
	TURNForce     bool   `json:"turnForce"`     // relay all media, even when a direct path exists
	TURNTransport string `json:"turnTransport"` // UDP (default), TCP or TLS to the TURN server
	InputDevice   string `json:"inputDevice"`   // microphone; "" = system default
	OutputDevice  string `json:"outputDevice"`  // speaker; "" = system default
	PlayFile      string `json:"playFile"`      // audio file sent instead of the microphone
	UseFile       bool   `json:"useFile"`       // send PlayFile rather than the microphone
	Record        bool   `json:"record"`        // save every call as a WAV
	RecordDir     string `json:"recordDir"`     // "" = <data dir>/recordings
}

// DefaultCodecs is the offer order used when none is configured.
const DefaultCodecs = "PCMU,PCMA,opus,G729"

type Config struct {
	Settings Settings  `json:"settings"`
	Profiles []Profile `json:"profiles"`
	Selected string    `json:"selected"`
	path     string

	// LoadError is set when the saved settings existed but were unusable.
	LoadError string `json:"-"`
}

func DefaultSettings() Settings {
	return Settings{LocalPort: 5060, RTPPortMin: 10000, RTPPortMax: 10100,
		UserAgent: "SIPTester/1.0", RingTimeout: 120,
		Codecs: DefaultCodecs, STUNServers: media.DefaultSTUNServers}
}

// DataDir returns (and creates) the per-user directory for config and history.
func DataDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	dir := filepath.Join(base, "siptester")
	// If this fails, saving the config fails too and that error is shown.
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

func LoadConfig(path string) *Config {
	c := &Config{Settings: DefaultSettings(), path: path}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, c); err != nil {
			// Do not silently overwrite a file the user may want to repair:
			// keep it aside and start from defaults.
			bad := path + ".unreadable"
			*c = Config{Settings: DefaultSettings(), path: path}
			if os.Rename(path, bad) == nil {
				c.LoadError = fmt.Sprintf("The settings file could not be read (%v).\nIt was kept as %s and the app started with default settings.", err, bad)
			} else {
				c.LoadError = fmt.Sprintf("The settings file %s could not be read (%v). The app started with default settings.", path, err)
			}
		}
	}
	d := DefaultSettings()
	if c.Settings.UserAgent == "" {
		c.Settings.UserAgent = d.UserAgent
	}
	if strings.TrimSpace(c.Settings.Codecs) == "" {
		c.Settings.Codecs = d.Codecs
	}
	if strings.TrimSpace(c.Settings.STUNServers) == "" {
		c.Settings.STUNServers = d.STUNServers
	}
	if c.Settings.RTPPortMin <= 0 || c.Settings.RTPPortMax < c.Settings.RTPPortMin {
		c.Settings.RTPPortMin, c.Settings.RTPPortMax = d.RTPPortMin, d.RTPPortMax
	}
	return c
}

func (c *Config) Save() error {
	if c.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, b, 0o600)
}

func (c *Config) Find(id string) (Profile, bool) {
	for _, p := range c.Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}
