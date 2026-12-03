package engine

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Entry is one line in a trace: either a raw SIP message or a note
// produced by the tool itself (timeouts, RTP events, errors).
type Entry struct {
	Time      time.Time `json:"time"`
	Note      bool      `json:"note,omitempty"`
	Out       bool      `json:"out,omitempty"`
	Transport string    `json:"transport,omitempty"`
	Local     string    `json:"local,omitempty"`
	Remote    string    `json:"remote,omitempty"`
	Summary   string    `json:"summary"`
	Raw       string    `json:"raw,omitempty"`
}

// StatusCode returns the SIP status code if the entry is a response, else 0.
func (e Entry) StatusCode() int {
	if e.Note || !strings.HasPrefix(e.Summary, "SIP/2.0 ") || len(e.Summary) < 11 {
		return 0
	}
	n := 0
	for _, c := range e.Summary[8:11] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// Session groups every message that shares a Call-ID.
type Session struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // call | register | options | inbound
	Profile string    `json:"profile"`
	Target  string    `json:"target"`
	Start   time.Time `json:"start"`
	Result  string    `json:"result"`
	Active  bool      `json:"-"`
	Entries []Entry   `json:"entries"`
}

// SessionInfo is a Session without its entries, for list display.
type SessionInfo struct {
	ID      string
	Kind    string
	Profile string
	Target  string
	Start   time.Time
	Result  string
	Active  bool
	Count   int
}

const (
	maxSessions = 300
	maxEntries  = 3000
)

// Recorder stores sessions and receives raw messages from the SIP stack.
type Recorder struct {
	stop      chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex
	sessions  []*Session // newest first
	byID      map[string]*Session
	path      string
	dirty     bool

	// OnChange is called (from arbitrary goroutines) with the ID of the
	// session that changed, or "" when the list itself changed.
	OnChange func(id string)
}

func NewRecorder(path string) *Recorder {
	r := &Recorder{byID: map[string]*Session{}, path: path, stop: make(chan struct{})}
	r.load()
	go r.saver()
	return r
}

func (r *Recorder) load() {
	if r.path == "" {
		return
	}
	b, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	var ss []*Session
	if json.Unmarshal(b, &ss) != nil {
		return
	}
	for _, s := range ss {
		if s == nil || s.ID == "" {
			continue
		}
		if s.Result == "" {
			s.Result = "Interrupted"
		}
		r.sessions = append(r.sessions, s)
		r.byID[s.ID] = s
	}
}

func (r *Recorder) saver() {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			r.Flush()
		}
	}
}

// Flush writes history to disk if it changed.
func (r *Recorder) Flush() {
	r.mu.Lock()
	if !r.dirty || r.path == "" {
		r.mu.Unlock()
		return
	}
	r.dirty = false
	b, err := json.Marshal(r.sessions)
	r.mu.Unlock()
	if err != nil {
		return
	}
	tmp := r.path + ".tmp"
	err = os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, r.path)
	}
	if err != nil {
		// Could not save (disk full, folder gone): try again on the next tick.
		r.mu.Lock()
		r.dirty = true
		r.mu.Unlock()
	}
}

// Close saves pending history and stops the background saver.
func (r *Recorder) Close() {
	r.closeOnce.Do(func() { close(r.stop) })
	r.Flush()
}

func (r *Recorder) notify(id string) {
	if f := r.OnChange; f != nil {
		f(id)
	}
}

func (r *Recorder) add(s *Session) {
	r.sessions = append([]*Session{s}, r.sessions...)
	r.byID[s.ID] = s
	for len(r.sessions) > maxSessions {
		// drop the oldest inactive session
		idx := -1
		for i := len(r.sessions) - 1; i >= 0; i-- {
			if !r.sessions[i].Active {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		delete(r.byID, r.sessions[idx].ID)
		r.sessions = append(r.sessions[:idx], r.sessions[idx+1:]...)
	}
	r.dirty = true
}

// Begin creates a session before its first message is sent.
func (r *Recorder) Begin(id, kind, profile, target string) {
	r.mu.Lock()
	r.add(&Session{ID: id, Kind: kind, Profile: profile, Target: target,
		Start: time.Now(), Result: "In progress", Active: true})
	r.mu.Unlock()
	r.notify("")
}

// SetResult updates the outcome shown in history.
func (r *Recorder) SetResult(id, result string, active bool) {
	r.mu.Lock()
	if s := r.byID[id]; s != nil {
		s.Result = result
		s.Active = active
		r.dirty = true
	}
	r.mu.Unlock()
	r.notify(id)
}

// Note appends a tool-generated remark to a session.
func (r *Recorder) Note(id, text string) {
	r.mu.Lock()
	if s := r.byID[id]; s != nil && len(s.Entries) < maxEntries {
		s.Entries = append(s.Entries, Entry{Time: time.Now(), Note: true, Summary: text})
		r.dirty = true
	}
	r.mu.Unlock()
	r.notify(id)
}

func (r *Recorder) List() []SessionInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SessionInfo, len(r.sessions))
	for i, s := range r.sessions {
		out[i] = SessionInfo{s.ID, s.Kind, s.Profile, s.Target, s.Start, s.Result, s.Active, len(s.Entries)}
	}
	return out
}

// Get returns a copy of the session including entries from index `from`.
func (r *Recorder) Get(id string, from int) (SessionInfo, []Entry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.byID[id]
	if s == nil {
		return SessionInfo{}, nil, false
	}
	info := SessionInfo{s.ID, s.Kind, s.Profile, s.Target, s.Start, s.Result, s.Active, len(s.Entries)}
	if from > len(s.Entries) {
		from = len(s.Entries)
	}
	return info, append([]Entry(nil), s.Entries[from:]...), true
}

// Clear removes all finished sessions.
func (r *Recorder) Clear() {
	r.mu.Lock()
	var keep []*Session
	for _, s := range r.sessions {
		if s.Active {
			keep = append(keep, s)
		} else {
			delete(r.byID, s.ID)
		}
	}
	r.sessions = keep
	r.dirty = true
	r.mu.Unlock()
	r.notify("")
}

var (
	reCallID = regexp.MustCompile(`(?im)^(?:call-id|i)[ \t]*:[ \t]*(\S+)`)
	reCSeq   = regexp.MustCompile(`(?im)^cseq[ \t]*:[ \t]*\d+[ \t]+(\S+)`)
	reFrom   = regexp.MustCompile(`(?im)^(?:from|f)[ \t]*:[ \t]*(.+?)\s*$`)
)

// SIPTraceRead implements sip.SIPTracer.
func (r *Recorder) SIPTraceRead(transport, laddr, raddr string, msg []byte) {
	r.record(false, transport, laddr, raddr, msg)
}

// SIPTraceWrite implements sip.SIPTracer.
func (r *Recorder) SIPTraceWrite(transport, laddr, raddr string, msg []byte) {
	r.record(true, transport, laddr, raddr, msg)
}

func (r *Recorder) record(out bool, transport, laddr, raddr string, msg []byte) {
	if len(bytes.TrimSpace(msg)) == 0 {
		return // keep-alive
	}
	raw := string(msg)
	first, _, _ := strings.Cut(raw, "\n")
	first = strings.TrimSpace(first)
	summary := first
	if strings.HasPrefix(first, "SIP/2.0") {
		if m := reCSeq.FindStringSubmatch(raw); m != nil {
			summary += "  (" + m[1] + ")"
		}
	}
	id := ""
	if m := reCallID.FindStringSubmatch(raw); m != nil {
		id = m[1]
	}
	e := Entry{Time: time.Now(), Out: out, Transport: transport, Local: laddr,
		Remote: raddr, Summary: summary, Raw: raw}

	created := false
	r.mu.Lock()
	s := r.byID[id]
	if s == nil {
		if id == "" {
			id = "unparsed-" + time.Now().Format("150405.000000")
		}
		method, _, _ := strings.Cut(first, " ")
		from := ""
		if m := reFrom.FindStringSubmatch(raw); m != nil {
			from = m[1]
			if i := strings.Index(from, ";tag="); i > 0 {
				from = from[:i]
			}
		}
		s = &Session{ID: id, Kind: "inbound", Target: method + " from " + raddr,
			Profile: from, Start: time.Now(), Result: "Unsolicited"}
		r.add(s)
		created = true
	}
	if len(s.Entries) < maxEntries {
		s.Entries = append(s.Entries, e)
	}
	r.dirty = true
	r.mu.Unlock()
	if created {
		r.notify("")
	}
	r.notify(id)
}
