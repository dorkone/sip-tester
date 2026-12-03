// Package engine drives SIP signalling (via sipgo) and records every
// message on the wire so the UI can show a per-call trace.
package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"

	"siptester/media"
)

type Engine struct {
	Rec *Recorder

	mu       sync.Mutex
	settings Settings
	ua       *sipgo.UserAgent
	srv      *sipgo.Server
	udpAddr  string
	udp6Addr string            // "" when IPv6 is unavailable
	wsPaths  map[string]string // "ip:port" -> URL path for WS/WSS dials
	udpConn  *net.UDPConn
	sockets  []*net.UDPConn // SIP sockets we opened; the SIP stack does not close them
	port     int
	bindNote string

	stun     media.STUN
	stunMu   sync.Mutex
	public   *net.UDPAddr // STUN mapping of the SIP socket
	publicAt time.Time
	natNote  string
	calls    map[string]*Call
	regs     map[string]*registration

	// OnRegChange fires when a profile's registration state changes.
	OnRegChange func(profileID string)
	// DisableAudio makes calls send silence instead of opening the sound card.
	DisableAudio bool
}

// The SIP library's message tracing is a process-wide switch. It is turned
// on once, and forwards to whichever recorder is current, so that creating
// an engine never modifies globals that live sockets are reading.
var (
	traceOnce   sync.Once
	traceTarget atomic.Pointer[Recorder]
)

type traceForwarder struct{}

func (traceForwarder) SIPTraceRead(transport, laddr, raddr string, msg []byte) {
	if r := traceTarget.Load(); r != nil {
		r.SIPTraceRead(transport, laddr, raddr, msg)
	}
}

func (traceForwarder) SIPTraceWrite(transport, laddr, raddr string, msg []byte) {
	if r := traceTarget.Load(); r != nil {
		r.SIPTraceWrite(transport, laddr, raddr, msg)
	}
}

func New(rec *Recorder) *Engine {
	traceTarget.Store(rec)
	traceOnce.Do(func() {
		sip.SIPDebugTracer(traceForwarder{})
		sip.SetDefaultLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		sip.SIPDebug = true
	})
	return &Engine{Rec: rec, calls: map[string]*Call{}, regs: map[string]*registration{}}
}

// Start (re)creates the SIP stack and binds the local UDP port.
func (e *Engine) Start(s Settings) error {
	e.Stop()

	wsURI := func(scheme string) func(string) string {
		return func(addr string) string {
			e.mu.Lock()
			path := e.wsPaths[addr]
			e.mu.Unlock()
			if path == "" {
				path = "/"
			}
			return scheme + "://" + addr + path
		}
	}
	ua, err := sipgo.NewUA(
		sipgo.WithUserAgent(s.UserAgent),
		// STUN replies arrive on the SIP socket; keep them away from the SIP parser.
		sipgo.WithUserAgentTransportLayerOptions(sip.WithTransportLayerTransports(sip.TransportsConfig{
			WS:  &sip.TransportWS{DialURI: wsURI("ws")},
			WSS: &sip.TransportWSS{TransportWS: &sip.TransportWS{DialURI: wsURI("wss")}},
		}), sip.WithTransportLayerReadFilter(
			func(_ sip.TransportReadProps, data []byte) ([]byte, error) {
				if media.IsSTUN(data) {
					e.stun.Handle(data)
					return nil, nil
				}
				return data, nil
			})),
		sipgo.WithUserAgenTLSConfig(&tls.Config{InsecureSkipVerify: !s.TLSVerify}),
	)
	if err != nil {
		return err
	}
	// Until the engine has taken ownership, a failure below must release
	// what was opened so far.
	started := false
	var srv *sipgo.Server
	var sockets []*net.UDPConn
	defer func() {
		if started {
			return
		}
		if srv != nil {
			_ = srv.Close()
		}
		for _, c := range sockets {
			_ = c.Close()
		}
		_ = ua.Close()
	}()
	srv, err = sipgo.NewServer(ua)
	if err != nil {
		return err
	}

	note := ""
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: s.LocalPort})
	if err != nil {
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{})
		if err != nil {
			return fmt.Errorf("cannot bind any UDP port: %w", err)
		}
		note = fmt.Sprintf("port %d busy", s.LocalPort)
	}
	go func() { _ = srv.ServeUDP(conn) }()
	// IPv6 gets its own socket on the same port number, when the machine has IPv6.
	udp6Addr := ""
	sockets = append(sockets, conn)
	if c6, err := net.ListenUDP("udp6", &net.UDPAddr{Port: conn.LocalAddr().(*net.UDPAddr).Port}); err == nil {
		sockets = append(sockets, c6)
		udp6Addr = c6.LocalAddr().String()
		go func() { _ = srv.ServeUDP(c6) }()
		for i := 0; i < 200; i++ {
			if c, _ := ua.TransportLayer().GetConnection("udp", udp6Addr); c != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	// ServeUDP registers the socket asynchronously; requests sent before
	// that would try to bind the port a second time.
	for i := 0; i < 200; i++ {
		if c, _ := ua.TransportLayer().GetConnection("udp", conn.LocalAddr().String()); c != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	e.mu.Lock()
	started = true
	e.settings, e.ua, e.srv = s, ua, srv
	e.udpAddr = conn.LocalAddr().String()
	e.udp6Addr = udp6Addr
	e.sockets = sockets
	e.wsPaths = map[string]string{}
	e.udpConn = conn
	e.port = conn.LocalAddr().(*net.UDPAddr).Port
	e.bindNote = note
	e.mu.Unlock()
	e.stunMu.Lock()
	e.public, e.natNote = nil, ""
	e.stunMu.Unlock()

	e.installHandlers(srv)
	if s.STUN {
		go func() {
			e.publicSIP(true)
			e.regChanged("")
		}()
	}
	return nil
}

// publicSIP returns the STUN-discovered public address of the SIP socket,
// refreshing it when stale. nil when STUN is off or failed.
func (e *Engine) publicSIP(force bool) *net.UDPAddr {
	s, ua, _, _ := e.snapshot()
	if !s.STUN || ua == nil {
		return nil
	}
	e.stunMu.Lock()
	defer e.stunMu.Unlock()
	if !force && e.public != nil && time.Since(e.publicAt) < 20*time.Second {
		return e.public
	}
	e.mu.Lock()
	conn := e.udpConn
	e.mu.Unlock()
	addr, via, symmetric, err := e.stun.Discover(conn, media.SplitServers(s.STUNServers))
	if err != nil {
		e.public, e.natNote = nil, "STUN failed: "+err.Error()
		return nil
	}
	e.public, e.publicAt = addr, time.Now()
	e.natNote = fmt.Sprintf("public address %s (STUN via %s)", addr, via)
	if symmetric {
		e.natNote += " · symmetric NAT: this mapping differs per destination"
	}
	return addr
}

// Stop hangs up calls, drops registrations and closes sockets.
func (e *Engine) Stop() {
	e.mu.Lock()
	calls := make([]*Call, 0, len(e.calls))
	for _, c := range e.calls {
		calls = append(calls, c)
	}
	regs := make([]string, 0, len(e.regs))
	for id := range e.regs {
		regs = append(regs, id)
	}
	e.mu.Unlock()

	var wg sync.WaitGroup
	for _, c := range calls {
		c.Hangup()
		wg.Add(1)
		go func() { defer wg.Done(); c.Wait(3 * time.Second) }()
	}
	for _, id := range regs {
		wg.Add(1)
		go func() { defer wg.Done(); e.unregister(id, 2*time.Second) }()
	}
	wg.Wait()

	e.mu.Lock()
	ua, srv, sockets := e.ua, e.srv, e.sockets
	e.ua, e.srv, e.sockets, e.udpConn = nil, nil, nil, nil
	e.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if ua != nil {
		_ = ua.Close()
	}
	// Free the ports, so that a restart can bind the same ones again.
	for _, c := range sockets {
		_ = c.Close()
	}
}

// LocalInfo describes the bound signalling socket for the status line.
func (e *Engine) LocalInfo() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ua == nil {
		return "SIP stack not running"
	}
	s := fmt.Sprintf("Local SIP port: UDP %d", e.port)
	if e.bindNote != "" {
		s += " (" + e.bindNote + ")"
	}
	if e.settings.AdvertisedIP != "" {
		s += " · advertising " + e.settings.AdvertisedIP
	}
	e.stunMu.Lock()
	if e.settings.STUN && e.natNote != "" {
		s += " · " + e.natNote
	}
	e.stunMu.Unlock()
	return s
}

func (e *Engine) snapshot() (Settings, *sipgo.UserAgent, string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings, e.ua, e.udpAddr, e.port
}

// resolveHost returns the first address of host and whether it is IPv6.
func resolveHost(host string) (net.IP, bool) {
	if ip := net.ParseIP(host); ip != nil {
		return ip, ip.To4() == nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, false
	}
	for _, a := range addrs { // prefer IPv4, as the SIP stack does
		if a.IP.To4() != nil {
			return a.IP, false
		}
	}
	return addrs[0].IP, true
}

// ifaceIP is the local interface address used to reach a destination.
func ifaceIP(dest net.IP, v6 bool) string {
	network, fallback := "udp4", "127.0.0.1"
	if v6 {
		network, fallback = "udp6", "::1"
	}
	if dest == nil {
		return fallback
	}
	c, err := net.DialTimeout(network, net.JoinHostPort(dest.String(), "5060"), 3*time.Second)
	if err == nil {
		defer func() { _ = c.Close() }()
		return c.LocalAddr().(*net.UDPAddr).IP.String()
	}
	return fallback
}

// dnsNotes describes how a host name resolves, for the trace.
func dnsNotes(host, transport string) []string {
	if net.ParseIP(host) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out []string
	service, proto := "sip", "udp"
	switch transport {
	case "TCP", "WS":
		proto = "tcp"
	case "TLS", "WSS":
		service, proto = "sips", "tcp"
	}
	if _, srvs, err := net.DefaultResolver.LookupSRV(ctx, service, proto, host); err == nil && len(srvs) > 0 {
		var l []string
		for _, r := range srvs {
			l = append(l, fmt.Sprintf("%s:%d (priority %d, weight %d)", strings.TrimSuffix(r.Target, "."), r.Port, r.Priority, r.Weight))
		}
		out = append(out, fmt.Sprintf("DNS: SRV _%s._%s.%s → %s", service, proto, host, strings.Join(l, ", ")))
	} else {
		out = append(out, fmt.Sprintf("DNS: no SRV record _%s._%s.%s — the host's address records and the default port are used", service, proto, host))
	}
	if addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil && len(addrs) > 0 {
		var l []string
		for _, a := range addrs {
			l = append(l, a.IP.String())
		}
		out = append(out, fmt.Sprintf("DNS: %s → %s", host, strings.Join(l, ", ")))
	} else if err != nil {
		out = append(out, fmt.Sprintf("DNS: %s does not resolve: %v", host, err))
	}
	return out
}

// isPublicHost reports whether host resolves to a publicly routable address.
// (A variable so tests can pretend a loopback peer is on the internet.)
var isPublicHost = func(host string) bool {
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	ip := ips[0]
	return !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified()
}

// endpoint bundles what is needed to send requests on behalf of a profile.
type endpoint struct {
	v6         bool
	p          Profile
	client     *sipgo.Client
	transport  string
	localIP    string // address written into Via/Contact (may be public)
	ifaceIP    string // real local interface address
	peerPublic bool
	stunNote   string
	host       string // server host
	port       int    // server port, 0 = default
	domain     string // domain used in From
	contact    sip.ContactHeader
	userAgent  string
}

func (e *Engine) endpoint(p Profile) (*endpoint, error) {
	s, ua, udpAddr, port := e.snapshot()
	if ua == nil {
		return nil, fmt.Errorf("SIP stack is not running")
	}
	host, hport := p.ServerHostPort()
	if host == "" {
		return nil, fmt.Errorf("profile %q has no server", p.Name)
	}
	tr := p.transport()
	routeHost := host
	if p.Proxy != "" {
		routeHost, _ = splitHostPort(p.Proxy)
	}
	destIP, v6 := resolveHost(routeHost)
	iface := ifaceIP(destIP, v6)
	peerPublic := isPublicHost(routeHost)
	if v6 {
		e.mu.Lock()
		udpAddr = e.udp6Addr
		e.mu.Unlock()
		if udpAddr == "" && tr == "UDP" {
			return nil, fmt.Errorf("%s is an IPv6 address but this machine has no usable IPv6 socket", routeHost)
		}
	}
	if (tr == "WS" || tr == "WSS") && destIP != nil {
		wsPort := hport
		if p.Proxy != "" {
			_, wsPort = splitHostPort(p.Proxy)
		}
		if wsPort == 0 {
			wsPort = sip.DefaultPort(tr)
		}
		path := strings.TrimSpace(p.WSPath)
		if path != "" && !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		e.mu.Lock()
		e.wsPaths[net.JoinHostPort(destIP.String(), fmt.Sprint(wsPort))] = path
		e.mu.Unlock()
	}
	ip, sipPort, stunNote := iface, port, ""
	switch {
	case s.AdvertisedIP != "":
		ip = s.AdvertisedIP
	case s.STUN && peerPublic && !v6:
		// Only meaningful towards the internet; a LAN server must see the LAN address.
		if pub := e.publicSIP(false); pub != nil {
			ip, sipPort = pub.IP.String(), pub.Port
			stunNote = fmt.Sprintf("STUN: SIP socket %s:%d is seen from outside as %s — using that in Via and Contact", iface, port, pub)
		} else {
			e.stunMu.Lock()
			stunNote = "STUN: " + e.natNote + " — using the local address in Via and Contact"
			e.stunMu.Unlock()
		}
	}

	opts := []sipgo.ClientOption{sipgo.WithClientHostname(ip), sipgo.WithClientNAT()}
	if tr == "UDP" {
		opts = append(opts, sipgo.WithClientConnectionAddr(udpAddr), sipgo.WithClientPort(sipPort))
	}
	client, err := sipgo.NewClient(ua, opts...)
	if err != nil {
		return nil, err
	}

	ep := &endpoint{p: p, client: client, transport: tr, localIP: ip, ifaceIP: iface, peerPublic: peerPublic,
		stunNote: stunNote, host: host, port: hport, userAgent: s.UserAgent, v6: v6}
	ep.domain = strings.TrimSpace(p.FromDomain)
	if ep.domain == "" {
		if p.Mode == ModeDirect {
			ep.domain = ip
		} else {
			ep.domain = host
		}
	}
	user := p.User
	if user == "" {
		user = "anonymous"
	}
	ep.contact = sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: user, Host: ip}}
	if tr == "UDP" {
		ep.contact.Address.Port = sipPort
	} else {
		ep.contact.Address.UriParams = sip.NewParams()
		ep.contact.Address.UriParams.Add("transport", strings.ToLower(tr))
	}
	return ep, nil
}

// serverURI is the Request-URI for the profile's server with an optional user part.
func (ep *endpoint) serverURI(user string) sip.Uri {
	u := sip.Uri{Scheme: "sip", User: user, Host: ep.host, Port: ep.port}
	if ep.transport != "UDP" {
		u.UriParams = sip.NewParams()
		u.UriParams.Add("transport", strings.ToLower(ep.transport))
	}
	return u
}

func (ep *endpoint) from() *sip.FromHeader {
	user := ep.p.User
	if user == "" {
		user = "anonymous"
	}
	f := &sip.FromHeader{DisplayName: ep.p.DisplayName,
		Address: sip.Uri{Scheme: "sip", User: user, Host: ep.domain},
		Params:  sip.NewParams()}
	f.Params.Add("tag", sip.GenerateTagN(16))
	return f
}

// prepare applies transport, routing and the common headers to a request.
func (ep *endpoint) prepare(req *sip.Request, callID string) {
	req.SetTransport(ep.transport)
	if ep.p.Proxy != "" {
		h, pt := splitHostPort(ep.p.Proxy)
		if pt == 0 {
			pt = int(sip.DefaultPort(ep.transport))
		}
		req.SetDestination(net.JoinHostPort(h, fmt.Sprint(pt)))
	} else if ep.v6 {
		// The SIP library formats IPv6 destinations without brackets; give it one it can parse.
		pt := ep.port
		if pt == 0 {
			pt = sip.DefaultPort(ep.transport)
		}
		req.SetDestination(net.JoinHostPort(ep.host, fmt.Sprint(pt)))
	}
	cid := sip.CallIDHeader(callID)
	req.AppendHeader(&cid)
	req.AppendHeader(sip.NewHeader("User-Agent", ep.userAgent))
}

// extraHeaders adds PAI and free-form headers from the profile.
func (ep *endpoint) extraHeaders(req *sip.Request) {
	if pai := strings.TrimSpace(ep.p.PAI); pai != "" {
		if !strings.Contains(pai, "sip:") && !strings.Contains(pai, "tel:") {
			pai = fmt.Sprintf("<sip:%s@%s>", pai, ep.domain)
		}
		req.AppendHeader(sip.NewHeader("P-Asserted-Identity", pai))
	}
	for _, line := range strings.Split(ep.p.ExtraHeaders, "\n") {
		name, val, ok := strings.Cut(line, ":")
		name, val = strings.TrimSpace(name), strings.TrimSpace(val)
		if ok && name != "" {
			req.AppendHeader(sip.NewHeader(name, val))
		}
	}
}

func newCallID() string { return uuid.NewString() }

// describeErr turns stack errors into something a human can act on.
func describeErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "transaction timed out"), strings.Contains(msg, "deadline exceeded"):
		return "No response (timeout)"
	case strings.Contains(msg, "no such host"):
		return "DNS lookup failed"
	case strings.Contains(msg, "connection refused"):
		return "Connection refused"
	}
	return msg
}

// doWithAuth sends a non-INVITE request and answers one digest challenge.
func (ep *endpoint) doWithAuth(ctx context.Context, req *sip.Request) (*sip.Response, error) {
	res, err := ep.client.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	if (res.StatusCode == 401 || res.StatusCode == 407) && ep.p.Password != "" {
		return ep.client.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{
			Username: ep.p.authUser(), Password: ep.p.Password})
	}
	return res, nil
}

// Options sends a SIP OPTIONS ping and returns the session ID of its trace.
func (e *Engine) Options(p Profile) string {
	id := newCallID()
	e.Rec.Begin(id, "options", p.Name, p.Server)
	go func() {
		ep, err := e.endpoint(p)
		if err != nil {
			e.Rec.Note(id, err.Error())
			e.Rec.SetResult(id, "Failed: "+err.Error(), false)
			return
		}
		req := sip.NewRequest(sip.OPTIONS, ep.serverURI(""))
		ep.prepare(req, id)
		req.AppendHeader(ep.from())
		req.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", Host: ep.host, Port: ep.port}})
		c := ep.contact
		req.AppendHeader(&c)
		req.AppendHeader(sip.NewHeader("Accept", "application/sdp"))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		res, err := ep.doWithAuth(ctx, req)
		rtt := time.Since(start).Round(time.Millisecond)
		if err != nil {
			d := describeErr(err)
			e.Rec.Note(id, fmt.Sprintf("OPTIONS failed after %s: %s", rtt, d))
			e.Rec.SetResult(id, d, false)
			return
		}
		e.Rec.Note(id, fmt.Sprintf("Server answered in %s", rtt))
		e.Rec.SetResult(id, fmt.Sprintf("%d %s · %s", res.StatusCode, res.Reason, rtt), false)
	}()
	return id
}

func (e *Engine) installHandlers(srv *sipgo.Server) {
	ok := func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	}
	srv.OnOptions(ok)
	srv.OnInfo(ok)
	srv.OnMessage(ok)
	srv.OnNotify(func(req *sip.Request, tx sip.ServerTransaction) {
		ok(req, tx)
		if c := e.findCall(req); c != nil {
			c.onNotify(req)
		}
	})
	srv.OnUpdate(func(req *sip.Request, tx sip.ServerTransaction) {
		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		if c := e.findCall(req); c != nil {
			c.sessionRefreshed(req, res)
		}
		_ = tx.Respond(res)
	})
	srv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) {})

	srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		if c := e.findCall(req); c != nil && c.remoteBye(req, tx) {
			return
		}
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
	})

	srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		if c := e.findCall(req); c != nil {
			c.reInvite(req, tx)
			return
		}
		// Inbound calls are traced but not answered.
		_ = tx.Respond(sip.NewResponseFromRequest(req, 486, "Busy Here", nil))
	})
}

func (e *Engine) findCall(req *sip.Request) *Call {
	cid := req.CallID()
	if cid == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[cid.Value()]
}
