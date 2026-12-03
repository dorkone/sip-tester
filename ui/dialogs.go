package ui

import (
	"fmt"
	"image/color"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/google/uuid"

	"siptester/engine"
	"siptester/media"
)

const (
	modeAccount = "Registered account (digest auth)"
	modeTrunk   = "Direct trunk (no registration, IP / prefix auth)"
)

func entry(text, placeholder string) *widget.Entry {
	e := widget.NewEntry()
	e.SetText(text)
	e.SetPlaceHolder(placeholder)
	return e
}

func hint(text string) *widget.Label {
	l := widget.NewLabel(text)
	l.Importance = widget.LowImportance
	l.Wrapping = fyne.TextWrapWord
	return l
}

// editProfile opens the add/edit dialog. nil means "new user".
func (a *App) editProfile(existing *engine.Profile) {
	p := engine.Profile{Mode: engine.ModeRegister, Transport: "UDP", Expires: 300}
	title := "Add user"
	if existing != nil {
		p, title = *existing, "Edit user"
	}
	a.profileDialog(p, existing == nil, title)
}

// duplicateProfile opens the "new user" dialog pre-filled from the selected user.
func (a *App) duplicateProfile() {
	p, ok := a.currentProfile()
	if !ok {
		return
	}
	p.ID = ""
	p.Name += " (copy)"
	a.profileDialog(p, true, "Duplicate user")
}

func (a *App) profileDialog(p engine.Profile, isNew bool, title string) {

	name := entry(p.Name, "Label shown in the list")
	server := entry(p.Server, "sip.example.com or 203.0.113.10:5060")
	transport := widget.NewSelect([]string{"UDP", "TCP", "TLS", "WS", "WSS"}, nil)
	wsPath := entry(p.WSPath, "/ws — only for WS and WSS")
	dtmfModes := []string{"RFC 4733 — RTP telephone-event (default)", "SIP INFO — application/dtmf-relay", "In-band — audio tones"}
	dtmfValues := []string{engine.DTMFRFC4733, engine.DTMFInfo, engine.DTMFInband}
	dtmfSel := widget.NewSelect(dtmfModes, nil)
	dtmfSel.SetSelectedIndex(0)
	for i, v := range dtmfValues {
		if v == p.DTMF {
			dtmfSel.SetSelectedIndex(i)
		}
	}
	seTimer := entry(strconv.Itoa(p.SessionTimer), "0 = off, e.g. 1800")
	transport.SetSelected(strings.ToUpper(orDefault(p.Transport, "UDP")))
	proxy := entry(p.Proxy, "optional — host:port to send packets to")
	user := entry(p.User, "")
	authUser := entry(p.AuthUser, "optional — defaults to the user")
	password := widget.NewPasswordEntry()
	password.SetText(p.Password)
	display := entry(p.DisplayName, "optional")
	domain := entry(p.FromDomain, "optional")
	prefix := entry(p.Prefix, "optional — e.g. 1234#")
	pai := entry(p.PAI, "optional — number or full URI")
	expires := entry(strconv.Itoa(p.Expires), "300")
	extra := widget.NewMultiLineEntry()
	extra.SetText(p.ExtraHeaders)
	extra.SetPlaceHolder("One per line, e.g.\nX-Account-ID: 42")
	extra.SetMinRowsVisible(3)
	codecs := newCodecPicker(orDefault(p.Codecs, a.cfg.Settings.Codecs))
	srtpModes := []string{"Off — plain RTP", "SRTP (SDES) optional — offer keys, accept plain RTP", "SRTP (SDES) required — RTP/SAVP only", "DTLS-SRTP — keys from a DTLS handshake"}
	srtpValues := []string{media.SRTPOff, media.SRTPOptional, media.SRTPRequired, media.SRTPDTLS}
	srtpSel := widget.NewSelect(srtpModes, nil)
	switch p.SRTP {
	case media.SRTPOptional:
		srtpSel.SetSelectedIndex(1)
	case media.SRTPRequired:
		srtpSel.SetSelectedIndex(2)
	case media.SRTPDTLS:
		srtpSel.SetSelectedIndex(3)
	default:
		srtpSel.SetSelectedIndex(0)
	}

	relModes := []string{"Supported — PRACK when the server asks (default)", "Off — do not advertise 100rel", "Required — demand reliable provisionals"}
	relSel := widget.NewSelect(relModes, nil)
	switch p.Rel100 {
	case engine.Rel100Off:
		relSel.SetSelectedIndex(1)
	case engine.Rel100Required:
		relSel.SetSelectedIndex(2)
	default:
		relSel.SetSelectedIndex(0)
	}

	userItem := widget.NewFormItem("User", user)
	authItem := widget.NewFormItem("Auth user", authUser)
	passItem := widget.NewFormItem("Password", password)
	domItem := widget.NewFormItem("From domain", domain)
	expItem := widget.NewFormItem("Register expiry (s)", expires)
	modeHint := hint("")

	mode := widget.NewSelect([]string{modeAccount, modeTrunk}, nil)
	apply := func(sel string) {
		if sel == modeTrunk {
			userItem.Text = "Caller ID"
			user.SetPlaceHolder("number sent in From, e.g. 15551234567")
			domain.SetPlaceHolder("optional — defaults to this machine's IP")
			password.SetPlaceHolder("optional — only used if the server challenges")
			expires.Disable()
			modeHint.SetText("Calls are sent straight to the server as INVITEs with no REGISTER first, the way one switch talks to another. The far end must recognise you by source IP or by the tech prefix.")
		} else {
			userItem.Text = "User"
			user.SetPlaceHolder("SIP username / extension")
			domain.SetPlaceHolder("optional — defaults to the server host")
			password.SetPlaceHolder("")
			expires.Enable()
			modeHint.SetText("Registers with the server and answers digest challenges on REGISTER and INVITE.")
		}
	}
	if p.Mode == engine.ModeDirect {
		mode.SetSelected(modeTrunk)
	} else {
		mode.SetSelected(modeAccount)
	}

	form := widget.NewForm(
		widget.NewFormItem("Name", name),
		widget.NewFormItem("Type", mode),
		widget.NewFormItem("", modeHint),
		widget.NewFormItem("Server", server),
		widget.NewFormItem("Transport", transport),
		widget.NewFormItem("WebSocket path", wsPath),
		userItem, authItem, passItem, expItem,
	)
	identity := widget.NewForm(
		widget.NewFormItem("Display name", display),
		domItem,
		widget.NewFormItem("Tech prefix", prefix),
		widget.NewFormItem("P-Asserted-Identity", pai),
		widget.NewFormItem("Outbound proxy", proxy),
		widget.NewFormItem("100rel / PRACK", relSel),
		widget.NewFormItem("DTMF method", dtmfSel),
		widget.NewFormItem("Session timer (s)", seTimer),
		widget.NewFormItem("Extra headers", extra),
	)
	codecForm := widget.NewForm(
		widget.NewFormItem("Codecs", codecs.box),
		widget.NewFormItem("", hint("Ticked codecs are offered on calls from this user, top first. Drag a row up or down to change its priority.")),
		widget.NewFormItem("Encryption", srtpSel),
		widget.NewFormItem("", hint("SDES puts the keys in the SDP (a=crypto), as SIP trunks and PBXes do; they are only private if the transport is TLS. DTLS-SRTP agrees keys on the media path and checks certificate fingerprints, as WebRTC gateways do. With Required or DTLS, a call the far end answers without it is hung up.")),
	)
	apply(mode.Selected)
	mode.OnChanged = func(s string) { apply(s); form.Refresh(); identity.Refresh() }
	tabs := container.NewAppTabs(
		container.NewTabItem("Connection", container.NewPadded(form)),
		container.NewTabItem("Signalling", container.NewPadded(identity)),
		container.NewTabItem("Media", container.NewPadded(codecForm)),
	)

	a.userTabs = tabs
	d := dialog.NewCustomConfirm(title, "Save", "Cancel", tabs, func(ok bool) {
		if !ok {
			return
		}
		p.Name = strings.TrimSpace(name.Text)
		p.Server = strings.TrimSpace(server.Text)
		p.Transport = transport.Selected
		p.Proxy = strings.TrimSpace(proxy.Text)
		p.User = strings.TrimSpace(user.Text)
		p.AuthUser = strings.TrimSpace(authUser.Text)
		p.Password = password.Text
		p.DisplayName = strings.TrimSpace(display.Text)
		p.FromDomain = strings.TrimSpace(domain.Text)
		p.Prefix = strings.TrimSpace(prefix.Text)
		p.PAI = strings.TrimSpace(pai.Text)
		p.ExtraHeaders = strings.TrimSpace(extra.Text)
		p.Expires, _ = strconv.Atoi(strings.TrimSpace(expires.Text))
		p.Mode = engine.ModeRegister
		if mode.Selected == modeTrunk {
			p.Mode = engine.ModeDirect
		}
		p.SRTP = srtpValues[max(srtpSel.SelectedIndex(), 0)]
		p.DTMF = dtmfValues[max(dtmfSel.SelectedIndex(), 0)]
		p.WSPath = strings.TrimSpace(wsPath.Text)
		p.SessionTimer, _ = strconv.Atoi(strings.TrimSpace(seTimer.Text))
		if p.SessionTimer != 0 && p.SessionTimer < 90 {
			dialog.ShowError(fmt.Errorf("the session timer must be 0 (off) or at least 90 seconds"), a.win)
			return
		}
		p.Rel100 = []string{engine.Rel100Supported, engine.Rel100Off, engine.Rel100Required}[max(relSel.SelectedIndex(), 0)]
		p.Codecs = codecs.value()
		if p.Codecs == "" {
			dialog.ShowError(fmt.Errorf("enable at least one codec"), a.win)
			return
		}
		if p.Server == "" {
			dialog.ShowError(fmt.Errorf("a server host or IP is required"), a.win)
			return
		}
		if p.Name == "" {
			p.Name = p.Server
			if p.User != "" {
				p.Name = p.User + "@" + p.Server
			}
		}
		if isNew {
			p.ID = uuid.NewString()
			a.cfg.Profiles = append(a.cfg.Profiles, p)
			a.selected = len(a.cfg.Profiles) - 1
		} else {
			for i := range a.cfg.Profiles {
				if a.cfg.Profiles[i].ID == p.ID {
					a.cfg.Profiles[i] = p
				}
			}
		}
		a.cfg.Selected = p.ID
		if err := a.cfg.Save(); err != nil {
			dialog.ShowError(err, a.win)
		}
		a.refreshUsers()
		a.profList.Select(a.selected)
	}, a.win)
	d.Resize(fyne.NewSize(660, 560))
	d.Show()
}

func (a *App) editSettings() {
	s := a.cfg.Settings
	port := entry(strconv.Itoa(s.LocalPort), "5060 (0 = any free port)")
	adv := entry(s.AdvertisedIP, "auto-detect")
	rtpMin := entry(strconv.Itoa(s.RTPPortMin), "10000")
	rtpMax := entry(strconv.Itoa(s.RTPPortMax), "10100")
	agent := entry(s.UserAgent, "SIPTester/1.0")
	ring := entry(strconv.Itoa(s.RingTimeout), "120")
	verify := widget.NewCheck("Verify TLS server certificates", nil)
	verify.SetChecked(s.TLSVerify)
	ignore := widget.NewCheck("Send ACK/BYE to the packet source instead of the Contact address", nil)
	ignore.SetChecked(s.IgnoreContact)
	codecs := newCodecPicker(s.Codecs)
	stun := widget.NewCheck("Discover this machine's public address via STUN", nil)
	stun.SetChecked(s.STUN)
	stunServers := entry(s.STUNServers, media.DefaultSTUNServers)
	ice := widget.NewCheck("Offer ICE candidates and run connectivity checks", nil)
	ice.SetChecked(s.ICE)
	turnServer := entry(s.TURNServer, "turn.example.com:3478 — empty = no TURN")
	turnUser := entry(s.TURNUser, "username")
	turnPass := widget.NewPasswordEntry()
	turnPass.SetText(s.TURNPass)
	turnPass.SetPlaceHolder("password")
	turnForce := widget.NewCheck("Force all media through the TURN relay", nil)
	turnForce.SetChecked(s.TURNForce)
	turnTransport := widget.NewSelect([]string{"UDP", "TCP", "TLS"}, nil)
	turnTransport.SetSelected(strings.ToUpper(orDefault(s.TURNTransport, "UDP")))

	const sysDefault = "System default"
	inDev := widget.NewSelect([]string{sysDefault}, nil)
	outDev := widget.NewSelect([]string{sysDefault}, nil)
	inDev.SetSelected(orDefault(s.InputDevice, sysDefault))
	outDev.SetSelected(orDefault(s.OutputDevice, sysDefault))
	if s.InputDevice != "" {
		inDev.Options = append(inDev.Options, s.InputDevice)
	}
	if s.OutputDevice != "" {
		outDev.Options = append(outDev.Options, s.OutputDevice)
	}
	devNote := hint("Looking for sound devices…")
	go func() {
		type devs struct{ in, out []string }
		ch := make(chan devs, 1)
		go func() {
			in, out, _ := media.ListDevices()
			ch <- devs{in, out}
		}()
		select {
		case d := <-ch:
			fyne.Do(func() {
				inDev.Options = append([]string{sysDefault}, d.in...)
				outDev.Options = append([]string{sysDefault}, d.out...)
				inDev.Refresh()
				outDev.Refresh()
				devNote.SetText(fmt.Sprintf("%d input and %d output devices found. A device that is unplugged later falls back to the system default.", len(d.in), len(d.out)))
			})
		case <-time.After(4 * time.Second):
			fyne.Do(func() {
				devNote.SetText("The system audio service did not answer, so devices cannot be listed right now.")
			})
		}
	}()
	useFile := widget.NewCheck("Send an audio file instead of the microphone", nil)
	useFile.SetChecked(s.UseFile)
	playFile := entry(s.PlayFile, "WAV, MP3, FLAC, OGG, AAC or M4A — looped")
	browse := widget.NewButtonWithIcon("", theme.FolderOpenIcon(), func() {
		exts := append(append([]string{}, media.AudioFileTypes...), ".opus", ".wma", ".amr")
		a.pickOpen("Choose an audio file", "Audio files", exts, func(path string) {
			playFile.SetText(path)
			useFile.SetChecked(true)
		})
	})
	record := widget.NewCheck("Record every call to a WAV file", nil)
	record.SetChecked(s.Record)
	defaultRecDir := filepath.Join(engine.DataDir(), "recordings")
	recordDir := entry(s.RecordDir, defaultRecDir)
	browseDir := widget.NewButtonWithIcon("", theme.FolderOpenIcon(), func() {
		a.pickFolder("Choose the recordings folder", orDefault(strings.TrimSpace(recordDir.Text), defaultRecDir), func(path string) {
			recordDir.SetText(path)
		})
	})

	sipForm := widget.NewForm(
		widget.NewFormItem("Local SIP port (UDP)", port),
		widget.NewFormItem("", hint("The socket SIP is sent from and replies come back to. Inbound calls are not answered.")),
		widget.NewFormItem("Advertised IP", adv),
		widget.NewFormItem("", hint("Address written into Via, Contact and SDP. Leave empty to use the local interface (or STUN, if enabled). Set it to your public IP when you are behind NAT and the far end authenticates or routes by address.")),
		widget.NewFormItem("User-Agent", agent),
		widget.NewFormItem("Ring timeout (s)", ring),
		widget.NewFormItem("", verify),
		widget.NewFormItem("", ignore),
	)
	natForm := widget.NewForm(
		widget.NewFormItem("STUN", stun),
		widget.NewFormItem("STUN servers", stunServers),
		widget.NewFormItem("", hint("With STUN on, calls to public servers put the discovered public IP and port into Via, Contact and SDP. Two servers are compared to detect symmetric NAT, which the trace then warns about. A manual Advertised IP takes precedence.")),
		widget.NewFormItem("ICE", ice),
		widget.NewFormItem("", hint("ICE adds candidates to the SDP and probes them before sending audio. Most SIP trunks ignore it (the trace says so and plain RTP is used); WebRTC gateways and some PBXes use it.")),
		widget.NewFormItem("TURN server", turnServer),
		widget.NewFormItem("TURN login", container.NewGridWithColumns(2, turnUser, turnPass)),
		widget.NewFormItem("TURN transport", turnTransport),
		widget.NewFormItem("", turnForce),
		widget.NewFormItem("", hint("A TURN relay is used as an extra ICE candidate when no direct path works (needs ICE on), or for every call when forced. There are no public TURN servers: use your own (e.g. coturn) or a provider's.")),
	)
	mediaForm := widget.NewForm(
		widget.NewFormItem("Default codecs", codecs.box),
		widget.NewFormItem("", hint("Ticked codecs are offered, top first; drag a row to reorder. This is the default for new users; each user has its own list, and its SRTP setting, under Edit user → Media.")),
		widget.NewFormItem("RTP ports", container.NewGridWithColumns(2, rtpMin, rtpMax)),
	)
	audioForm := widget.NewForm(
		widget.NewFormItem("Microphone", inDev),
		widget.NewFormItem("Speaker", outDev),
		widget.NewFormItem("", devNote),
		widget.NewFormItem("Audio source", useFile),
		widget.NewFormItem("File", container.NewBorder(nil, nil, nil, browse, playFile)),
		widget.NewFormItem("", hint("The file is looped for the length of the call, which makes audio tests repeatable. WAV, MP3, FLAC, Ogg Vorbis, AAC and M4A are decoded by the app; other formats work if ffmpeg is installed.")),
		widget.NewFormItem("Recording", record),
		widget.NewFormItem("Folder", container.NewBorder(nil, nil, nil, browseDir, recordDir)),
		widget.NewFormItem("", hint("Recordings are stereo: left channel is what was sent, right channel what was received.")),
	)
	a.settingsTabs = container.NewAppTabs(
		container.NewTabItem("SIP", container.NewPadded(sipForm)),
		container.NewTabItem("NAT traversal", container.NewPadded(natForm)),
		container.NewTabItem("Media", container.NewPadded(mediaForm)),
		container.NewTabItem("Audio", container.NewPadded(audioForm)),
	)
	form := container.NewBorder(nil, hint("Saving restarts the SIP stack: active calls end and accounts are unregistered."), nil, nil, a.settingsTabs)
	d := dialog.NewCustomConfirm("Settings", "Save", "Cancel", form, func(ok bool) {
		if !ok {
			return
		}
		atoi := func(e *widget.Entry, def int) int {
			n, err := strconv.Atoi(strings.TrimSpace(e.Text))
			if err != nil || n < 0 || n > 65535 {
				return def
			}
			return n
		}
		ip := strings.TrimSpace(adv.Text)
		if ip != "" && net.ParseIP(ip) == nil {
			dialog.ShowError(fmt.Errorf("advertised IP %q is not a valid IP address", ip), a.win)
			return
		}
		s.LocalPort = atoi(port, 5060)
		s.AdvertisedIP = ip
		s.RTPPortMin, s.RTPPortMax = atoi(rtpMin, 10000), atoi(rtpMax, 10100)
		if s.RTPPortMax < s.RTPPortMin {
			s.RTPPortMin, s.RTPPortMax = s.RTPPortMax, s.RTPPortMin
		}
		s.UserAgent = orDefault(strings.TrimSpace(agent.Text), "SIPTester/1.0")
		s.RingTimeout = atoi(ring, 120)
		s.TLSVerify, s.IgnoreContact = verify.Checked, ignore.Checked
		s.STUN, s.ICE = stun.Checked, ice.Checked
		s.TURNServer, s.TURNUser, s.TURNPass, s.TURNForce = strings.TrimSpace(turnServer.Text), strings.TrimSpace(turnUser.Text), turnPass.Text, turnForce.Checked
		s.TURNTransport = turnTransport.Selected
		s.InputDevice, s.OutputDevice = "", ""
		if inDev.Selected != sysDefault {
			s.InputDevice = inDev.Selected
		}
		if outDev.Selected != sysDefault {
			s.OutputDevice = outDev.Selected
		}
		s.PlayFile, s.UseFile = strings.TrimSpace(playFile.Text), useFile.Checked
		s.Record, s.RecordDir = record.Checked, strings.TrimSpace(recordDir.Text)
		if s.UseFile {
			if s.PlayFile == "" {
				dialog.ShowError(fmt.Errorf("choose an audio file, or untick \"Send an audio file\""), a.win)
				return
			}
			if _, err := media.LoadAudio(s.PlayFile); err != nil {
				dialog.ShowError(err, a.win)
				return
			}
		}
		s.STUNServers = orDefault(strings.TrimSpace(stunServers.Text), media.DefaultSTUNServers)
		if codecs.value() == "" {
			dialog.ShowError(fmt.Errorf("enable at least one codec"), a.win)
			return
		}
		s.Codecs = codecs.value()
		a.cfg.Settings = s
		if err := a.cfg.Save(); err != nil {
			dialog.ShowError(err, a.win)
		}
		a.local.SetText("Restarting SIP stack…")
		go func() {
			err := a.eng.Start(s)
			fyne.Do(func() {
				if err != nil {
					dialog.ShowError(err, a.win)
				}
				a.refreshUsers()
			})
		}()
	}, a.win)
	d.Resize(fyne.NewSize(720, 640))
	d.Show()
}

// codecPicker lets the user enable codecs and order them by priority:
// drag a row up or down (or use its arrows), tick it to enable it.
type codecPicker struct {
	box     *fyne.Container
	order   []string
	enabled map[string]bool
	rows    map[string]*codecRow
}

// newCodecPicker starts from a comma separated list of enabled codecs in
// priority order; codecs not in the list are shown unticked below them.
func newCodecPicker(current string) *codecPicker {
	c := &codecPicker{box: container.NewVBox(), enabled: map[string]bool{}, rows: map[string]*codecRow{}}
	avail := media.CodecNames()
	sort.Strings(avail)
	for _, name := range media.SplitServers(current) {
		for _, n := range avail {
			if strings.EqualFold(n, name) && !c.enabled[n] {
				c.order = append(c.order, n)
				c.enabled[n] = true
			}
		}
	}
	for _, n := range avail {
		if !c.enabled[n] {
			c.order = append(c.order, n)
		}
	}
	for _, name := range c.order {
		r := newCodecRow(c, name)
		c.rows[name] = r
		c.box.Add(r)
	}
	c.sync()
	return c
}

func codecLabel(name string) string {
	switch strings.ToUpper(name) {
	case "PCMU":
		return "PCMU  (G.711 µ-law)"
	case "PCMA":
		return "PCMA  (G.711 A-law)"
	case "OPUS":
		return "Opus  (wideband)"
	case "G729":
		return "G.729"
	}
	return name
}

func (c *codecPicker) index(name string) int {
	for i, n := range c.order {
		if n == name {
			return i
		}
	}
	return -1
}

// shift moves a codec one place up (-1) or down (+1); false at the ends.
func (c *codecPicker) shift(name string, d int) bool {
	i := c.index(name)
	j := i + d
	if i < 0 || j < 0 || j >= len(c.order) {
		return false
	}
	c.order[i], c.order[j] = c.order[j], c.order[i]
	c.sync()
	return true
}

// sync puts the row widgets in the current order and updates their arrows.
func (c *codecPicker) sync() {
	objs := make([]fyne.CanvasObject, len(c.order))
	for i, name := range c.order {
		r := c.rows[name]
		objs[i] = r
		setEnabled(r.up, i > 0)
		setEnabled(r.down, i < len(c.order)-1)
	}
	c.box.Objects = objs
	c.box.Refresh()
}

// codecRow is one draggable line of the picker.
type codecRow struct {
	widget.BaseWidget
	p        *codecPicker
	name     string
	bg       *canvas.Rectangle
	content  fyne.CanvasObject
	up, down *widget.Button
	acc      float32 // vertical drag distance not yet turned into a move
}

func newCodecRow(p *codecPicker, name string) *codecRow {
	r := &codecRow{p: p, name: name, bg: canvas.NewRectangle(color.Transparent)}
	r.bg.CornerRadius = 4
	check := widget.NewCheck(codecLabel(name), func(on bool) { p.enabled[name] = on })
	check.SetChecked(p.enabled[name])
	r.up = widget.NewButtonWithIcon("", theme.MoveUpIcon(), func() { p.shift(name, -1) })
	r.down = widget.NewButtonWithIcon("", theme.MoveDownIcon(), func() { p.shift(name, 1) })
	r.up.Importance, r.down.Importance = widget.LowImportance, widget.LowImportance
	grip := widget.NewIcon(theme.MenuIcon())
	r.content = container.NewBorder(nil, nil, grip, container.NewHBox(r.up, r.down), check)
	r.ExtendBaseWidget(r)
	return r
}

func (r *codecRow) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(container.NewStack(r.bg, r.content))
}

func (r *codecRow) Cursor() desktop.Cursor { return desktop.VResizeCursor }

// Dragged reorders live: once the pointer has travelled more than half a
// row, the row swaps places with its neighbour.
func (r *codecRow) Dragged(ev *fyne.DragEvent) {
	if r.bg.FillColor == color.Transparent {
		r.bg.FillColor = theme.Color(theme.ColorNameHover)
		r.bg.Refresh()
	}
	h := r.Size().Height + theme.Padding()
	if h <= 0 {
		return
	}
	r.acc += ev.Dragged.DY
	for r.acc > h/2 {
		if !r.p.shift(r.name, 1) {
			r.acc = 0
			break
		}
		r.acc -= h
	}
	for r.acc < -h/2 {
		if !r.p.shift(r.name, -1) {
			r.acc = 0
			break
		}
		r.acc += h
	}
}

func (r *codecRow) DragEnd() {
	r.acc = 0
	r.bg.FillColor = color.Transparent
	r.bg.Refresh()
}

// value returns the enabled codecs in priority order, comma separated.
func (c *codecPicker) value() string {
	var out []string
	for _, n := range c.order {
		if c.enabled[n] {
			out = append(out, n)
		}
	}
	return strings.Join(out, ",")
}

// exportUsers shows a picker for which users to export, then saves them
// to a JSON file. The currently selected user starts ticked.
func (a *App) exportUsers() {
	profiles := append([]engine.Profile(nil), a.cfg.Profiles...)
	if len(profiles) == 0 {
		return
	}
	current, _ := a.currentProfile()
	picked := make([]bool, len(profiles))
	checks := make([]*widget.Check, len(profiles))
	count := widget.NewLabel("")
	count.Importance = widget.LowImportance
	var all *widget.Check
	var d *dialog.ConfirmDialog
	syncing := false

	update := func() {
		n := 0
		for _, on := range picked {
			if on {
				n++
			}
		}
		count.SetText(fmt.Sprintf("%d of %d selected", n, len(profiles)))
		syncing = true
		all.SetChecked(n == len(profiles))
		syncing = false
		if d != nil {
			d.SetConfirmText(fmt.Sprintf("Export %d…", n))
		}
	}
	list := container.NewVBox()
	for i, p := range profiles {
		kind := "account"
		if p.Mode == engine.ModeDirect {
			kind = "direct trunk"
		}
		label := fmt.Sprintf("%s   —   %s, %s", p.Name, p.Server, kind)
		checks[i] = widget.NewCheck(label, func(on bool) {
			picked[i] = on
			if !syncing {
				update()
			}
		})
		list.Add(checks[i])
	}
	all = widget.NewCheck("Select all", func(on bool) {
		if syncing {
			return
		}
		syncing = true
		for i, c := range checks {
			picked[i] = on
			c.SetChecked(on)
		}
		syncing = false
		update()
	})
	withPw := widget.NewCheck("Include passwords (stored as plain text in the file)", nil)

	scroll := container.NewVScroll(list)
	scroll.SetMinSize(fyne.NewSize(460, min(float32(len(profiles)), 9)*40+8))
	content := container.NewBorder(
		container.NewVBox(container.NewBorder(nil, nil, all, count), widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), withPw,
			hint("Writes server, identity, headers and codec settings to a JSON file that can be imported on another machine.")),
		nil, nil, scroll)

	d = dialog.NewCustomConfirm("Export users", "Export…", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		var chosen []engine.Profile
		for i, on := range picked {
			if on {
				chosen = append(chosen, profiles[i])
			}
		}
		if len(chosen) == 0 {
			dialog.ShowInformation("Export users", "No users were selected, so nothing was exported.", a.win)
			return
		}
		a.saveProfiles(chosen, withPw.Checked)
	}, a.win)

	syncing = true
	for i, p := range profiles {
		if p.ID == current.ID || len(profiles) == 1 {
			picked[i] = true
			checks[i].SetChecked(true)
		}
	}
	syncing = false
	update()
	d.Show()
}

// saveProfiles asks for a file name and writes the export.
func (a *App) saveProfiles(profiles []engine.Profile, withPasswords bool) {
	data, err := engine.ExportProfiles(profiles, withPasswords)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	name := "accounts.siptester.json"
	if len(profiles) == 1 {
		name = fileSafe(profiles[0].Name) + ".siptester.json"
	}
	a.saveFile("Export users", name, "SIP Tester accounts", ".json", data)
}

// importProfiles adds users from a file written by exportProfiles.
func (a *App) importProfiles() {
	a.pickOpen("Import users", "SIP Tester accounts", []string{".json"}, func(path string) {
		if st, err := os.Stat(path); err == nil && st.Size() > 4<<20 {
			dialog.ShowError(fmt.Errorf("%s is too large to be an accounts file", filepath.Base(path)), a.win)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			dialog.ShowError(err, a.win)
			return
		}
		a.importData(data)
	})
}

func (a *App) importData(data []byte) {
	added, err := engine.ImportProfiles(data, a.cfg.Profiles)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	a.cfg.Profiles = append(a.cfg.Profiles, added...)
	a.selected = len(a.cfg.Profiles) - len(added)
	a.cfg.Selected = a.cfg.Profiles[a.selected].ID
	if err := a.cfg.Save(); err != nil {
		dialog.ShowError(err, a.win)
	}
	a.refreshUsers()
	a.profList.Select(a.selected)
	missing := 0
	for _, p := range added {
		if p.Password == "" && p.Mode != engine.ModeDirect {
			missing++
		}
	}
	msg := fmt.Sprintf("Imported %d user(s).", len(added))
	if missing > 0 {
		msg += fmt.Sprintf("\n%d registered account(s) came without a password — edit them to add it.", missing)
	}
	dialog.ShowInformation("Import", msg, a.win)
}
