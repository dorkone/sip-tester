// Package ui is the three-column Fyne front end.
package ui

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"siptester/engine"
)

type App struct {
	fa  fyne.App
	win fyne.Window
	cfg *engine.Config
	eng *engine.Engine
	rec *engine.Recorder

	// column 1
	profList  *widget.List
	profEmpty *widget.Label
	selected  int
	regBtn    *widget.Button
	pingBtn   *widget.Button
	editBtn   *widget.Button
	delBtn    *widget.Button
	local     *widget.Label

	// column 2
	asLabel      *widget.Label
	number       *widget.Entry
	callBtn      *widget.Button
	hangBtn      *widget.Button
	status       *widget.Label
	rtp          *widget.Label
	mute         *widget.Check
	holdBtn      *widget.Button
	xferBtn      *widget.Button
	padMode      string             // DTMF method chosen in the dialpad for this call ("" = account default)
	userTabs     *container.AppTabs // tabs of the open user dialog
	settingsTabs *container.AppTabs
	padWin       fyne.Window
	padHint      *widget.Label
	padShown     *widget.Label
	history      []engine.SessionInfo
	histList     *widget.List
	histSel      string
	syncing      bool
	call         *engine.Call

	// column 3
	trace *tracePane

	mu      sync.Mutex
	pending bool
	dirty   map[string]bool
}

// New builds the UI. Call Content() for the root object.
func New(fa fyne.App, win fyne.Window, cfg *engine.Config, eng *engine.Engine) *App {
	a := &App{fa: fa, win: win, cfg: cfg, eng: eng, rec: eng.Rec, selected: -1, dirty: map[string]bool{}}
	for i, p := range cfg.Profiles {
		if p.ID == cfg.Selected {
			a.selected = i
		}
	}
	if a.selected < 0 && len(cfg.Profiles) > 0 {
		a.selected = 0
	}
	return a
}

// Content assembles the three columns and hooks engine callbacks.
func (a *App) Content() fyne.CanvasObject {
	a.trace = newTracePane(a)
	col1 := a.buildUsers()
	col2 := a.buildDialer()

	inner := container.NewHSplit(col2, container.NewPadded(a.trace.root))
	inner.SetOffset(0.31)
	outer := container.NewHSplit(col1, inner)
	outer.SetOffset(0.19)

	a.rec.OnChange = a.onRecorderChange
	a.eng.OnRegChange = func(string) { fyne.Do(a.refreshUsers) }

	a.history = a.rec.List()
	a.refreshUsers()
	a.refreshCall()
	if a.selected >= 0 {
		a.profList.Select(a.selected)
	}
	return outer
}

// StartTicker refreshes the live call status twice a second.
// The returned function stops it.
func (a *App) StartTicker() (stop func()) {
	t := time.NewTicker(500 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				fyne.Do(func() {
					if a.call != nil && a.call.Info().State != engine.StateEnded {
						a.refreshCall()
					}
				})
			}
		}
	}()
	return func() { close(done) }
}

// saveConfig writes the settings file and tells the user if that fails.
func (a *App) saveConfig() {
	if err := a.cfg.Save(); err != nil {
		dialog.ShowError(fmt.Errorf("could not save settings: %w", err), a.win)
	}
}

// onRecorderChange coalesces bursts of trace events into one UI update.
func (a *App) onRecorderChange(id string) {
	a.mu.Lock()
	a.dirty[id] = true
	if a.pending {
		a.mu.Unlock()
		return
	}
	a.pending = true
	a.mu.Unlock()
	time.AfterFunc(60*time.Millisecond, func() { fyne.Do(a.flush) })
}

func (a *App) flush() {
	a.mu.Lock()
	dirty := a.dirty
	a.dirty = map[string]bool{}
	a.pending = false
	a.mu.Unlock()

	a.history = a.rec.List()
	a.histList.Refresh()
	a.syncHistorySelection()
	if a.trace.id != "" && (dirty[a.trace.id] || dirty[""]) {
		a.trace.update()
	}
}

func (a *App) syncHistorySelection() {
	a.syncing = true
	defer func() { a.syncing = false }()
	for i, h := range a.history {
		if h.ID == a.histSel {
			a.histList.Select(i)
			return
		}
	}
	a.histList.UnselectAll()
}

func (a *App) selectSession(id string) {
	a.histSel = id
	a.history = a.rec.List()
	a.histList.Refresh()
	a.syncHistorySelection()
	a.trace.show(id)
}

func header(text string, right ...fyne.CanvasObject) fyne.CanvasObject {
	l := widget.NewLabelWithStyle(text, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	return container.NewBorder(nil, nil, nil, container.NewHBox(right...), l)
}

// ---------------------------------------------------------------- column 1

func (a *App) currentProfile() (engine.Profile, bool) {
	if a.selected < 0 || a.selected >= len(a.cfg.Profiles) {
		return engine.Profile{}, false
	}
	return a.cfg.Profiles[a.selected], true
}

func (a *App) buildUsers() fyne.CanvasObject {
	a.profList = widget.NewList(
		func() int { return len(a.cfg.Profiles) },
		func() fyne.CanvasObject {
			name := widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
			name.Truncation = fyne.TextTruncateEllipsis
			sub := widget.NewLabel("")
			sub.SizeName = theme.SizeNameCaptionText
			sub.Truncation = fyne.TextTruncateEllipsis
			st := widget.NewLabel("")
			st.SizeName = theme.SizeNameCaptionText
			st.Truncation = fyne.TextTruncateEllipsis
			return container.New(&tightVBox{}, name, sub, st)
		},
		func(i widget.ListItemID, o fyne.CanvasObject) {
			if i >= len(a.cfg.Profiles) {
				return
			}
			p := a.cfg.Profiles[i]
			c := o.(*fyne.Container)
			name, sub, st := c.Objects[0].(*widget.Label), c.Objects[1].(*widget.Label), c.Objects[2].(*widget.Label)
			name.SetText(p.Name)
			who := p.User
			if who != "" {
				who += "@"
			}
			sub.Importance = widget.LowImportance
			sub.SetText(fmt.Sprintf("%s%s · %s", who, p.Server, strings.ToUpper(orDefault(p.Transport, "UDP"))))
			if p.Mode == engine.ModeDirect {
				st.Importance = widget.LowImportance
				st.SetText("Direct trunk · no registration")
				return
			}
			state, ok := a.eng.RegState(p.ID)
			switch {
			case ok:
				st.Importance = widget.SuccessImportance
			case strings.HasPrefix(state, "Failed"):
				st.Importance = widget.DangerImportance
			case state != "":
				st.Importance = widget.WarningImportance
			default:
				st.Importance = widget.LowImportance
				state = "Account · not registered"
			}
			st.SetText(state)
		},
	)
	a.profList.OnSelected = func(i widget.ListItemID) {
		a.selected = i
		if p, ok := a.currentProfile(); ok && a.cfg.Selected != p.ID {
			a.cfg.Selected = p.ID
			a.saveConfig()
		}
		a.refreshUsers()
	}

	a.profEmpty = widget.NewLabel("No users yet.\n\nAdd a registered account,\nor a direct trunk to test\nIP-authenticated calling\nwithout registration.")
	a.profEmpty.Alignment = fyne.TextAlignCenter
	a.profEmpty.Importance = widget.LowImportance

	add := widget.NewButtonWithIcon("", theme.ContentAddIcon(), func() { a.editProfile(nil) })
	a.editBtn = widget.NewButtonWithIcon("", theme.DocumentCreateIcon(), func() {
		if p, ok := a.currentProfile(); ok {
			a.editProfile(&p)
		}
	})
	a.delBtn = widget.NewButtonWithIcon("", theme.DeleteIcon(), a.deleteProfile)
	var more *widget.Button
	more = widget.NewButtonWithIcon("", theme.MoreVerticalIcon(), func() {
		_, has := a.currentProfile()
		dup := fyne.NewMenuItem("Duplicate selected user…", a.duplicateProfile)
		exp := fyne.NewMenuItem("Export users…", a.exportUsers)
		imp := fyne.NewMenuItem("Import users…", a.importProfiles)
		dup.Disabled = !has
		exp.Disabled = len(a.cfg.Profiles) == 0
		menu := fyne.NewMenu("", dup, fyne.NewMenuItemSeparator(), exp, imp)
		pos := a.fa.Driver().AbsolutePositionForObject(more).Add(fyne.NewPos(0, more.Size().Height))
		widget.ShowPopUpMenuAtPosition(menu, a.win.Canvas(), pos)
	})

	a.regBtn = widget.NewButton("Register", a.toggleRegister)
	a.pingBtn = widget.NewButton("OPTIONS ping", func() {
		if p, ok := a.currentProfile(); ok {
			a.selectSession(a.eng.Options(p))
		}
	})
	a.local = widget.NewLabel("")
	a.local.SizeName = theme.SizeNameCaptionText
	a.local.Importance = widget.LowImportance
	a.local.Wrapping = fyne.TextWrapWord
	settings := widget.NewButtonWithIcon("Settings", theme.SettingsIcon(), a.editSettings)

	bottom := container.NewVBox(
		container.NewGridWithColumns(2, a.regBtn, a.pingBtn),
		widget.NewSeparator(),
		a.local,
		settings,
	)
	return container.NewPadded(container.NewBorder(
		container.NewVBox(header("Users", add, a.editBtn, a.delBtn, more), widget.NewSeparator()),
		bottom, nil, nil,
		container.NewStack(a.profList, container.NewCenter(a.profEmpty)),
	))
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}

func (a *App) refreshUsers() {
	a.profList.Refresh()
	a.local.SetText(a.eng.LocalInfo())
	if len(a.cfg.Profiles) == 0 {
		a.profEmpty.Show()
	} else {
		a.profEmpty.Hide()
	}
	p, ok := a.currentProfile()
	for _, b := range []*widget.Button{a.editBtn, a.delBtn, a.pingBtn, a.regBtn} {
		if ok {
			b.Enable()
		} else {
			b.Disable()
		}
	}
	a.regBtn.SetText("Register")
	if ok {
		if p.Mode == engine.ModeDirect {
			a.regBtn.Disable()
		} else if state, _ := a.eng.RegState(p.ID); state != "" && !strings.HasPrefix(state, "Failed") {
			a.regBtn.SetText("Unregister")
		}
		mode := "registered account"
		if p.Mode == engine.ModeDirect {
			mode = "direct trunk"
		}
		a.asLabel.SetText(fmt.Sprintf("Calling as %s (%s)", p.Name, mode))
	} else if a.asLabel != nil {
		a.asLabel.SetText("Select a user in the left column")
	}
}

func (a *App) toggleRegister() {
	p, ok := a.currentProfile()
	if !ok || p.Mode == engine.ModeDirect {
		return
	}
	if state, _ := a.eng.RegState(p.ID); state != "" && !strings.HasPrefix(state, "Failed") {
		a.eng.Unregister(p.ID)
		return
	}
	a.selectSession(a.eng.Register(p))
}

func (a *App) deleteProfile() {
	p, ok := a.currentProfile()
	if !ok {
		return
	}
	dialog.ShowConfirm("Delete user", fmt.Sprintf("Delete %q?", p.Name), func(yes bool) {
		if !yes {
			return
		}
		a.eng.Unregister(p.ID)
		a.cfg.Profiles = append(a.cfg.Profiles[:a.selected], a.cfg.Profiles[a.selected+1:]...)
		if a.selected >= len(a.cfg.Profiles) {
			a.selected = len(a.cfg.Profiles) - 1
		}
		a.saveConfig()
		a.profList.UnselectAll()
		if a.selected >= 0 {
			a.profList.Select(a.selected)
		}
		a.refreshUsers()
	}, a.win)
}

// ---------------------------------------------------------------- column 2

func (a *App) buildDialer() fyne.CanvasObject {
	a.asLabel = widget.NewLabel("")
	a.asLabel.Importance = widget.LowImportance
	a.asLabel.Truncation = fyne.TextTruncateEllipsis

	a.number = widget.NewEntry()
	a.number.SetPlaceHolder("Number or sip:user@host")
	a.number.OnSubmitted = func(string) { a.startCall() }

	a.callBtn = widget.NewButtonWithIcon("Call", theme.MediaPlayIcon(), a.startCall)
	a.callBtn.Importance = widget.SuccessImportance
	a.hangBtn = widget.NewButtonWithIcon("Hang up", theme.MediaStopIcon(), func() {
		if a.call != nil {
			a.call.Hangup()
		}
	})
	a.hangBtn.Importance = widget.DangerImportance

	a.status = widget.NewLabelWithStyle("Idle", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.status.Truncation = fyne.TextTruncateEllipsis
	a.rtp = widget.NewLabel("")
	a.rtp.SizeName = theme.SizeNameCaptionText
	a.rtp.Importance = widget.LowImportance
	a.rtp.Wrapping = fyne.TextWrapWord

	a.mute = widget.NewCheck("Mute mic", func(m bool) {
		if a.call != nil {
			a.call.SetMute(m)
		}
	})
	dialpad := widget.NewButtonWithIcon("Dialpad", theme.GridIcon(), a.showDialpad)
	a.holdBtn = widget.NewButtonWithIcon("Hold", theme.MediaPauseIcon(), a.toggleHold)
	a.xferBtn = widget.NewButtonWithIcon("Transfer", theme.MailForwardIcon(), a.transferDialog)
	batch := widget.NewButtonWithIcon("Batch test…", theme.ViewRefreshIcon(), a.batchDialog)
	batch.Importance = widget.LowImportance

	a.histList = widget.NewList(
		func() int { return len(a.history) },
		func() fyne.CanvasObject {
			l1 := widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
			l1.Truncation = fyne.TextTruncateEllipsis
			l2 := widget.NewLabel("")
			l2.SizeName = theme.SizeNameCaptionText
			l2.Truncation = fyne.TextTruncateEllipsis
			l3 := widget.NewLabel("")
			l3.SizeName = theme.SizeNameCaptionText
			l3.Importance = widget.LowImportance
			l3.Truncation = fyne.TextTruncateEllipsis
			return container.New(&tightVBox{}, l1, l2, l3)
		},
		func(i widget.ListItemID, o fyne.CanvasObject) {
			if i >= len(a.history) {
				return
			}
			h := a.history[i]
			box := o.(*fyne.Container)
			l1, l2, l3 := box.Objects[0].(*widget.Label), box.Objects[1].(*widget.Label), box.Objects[2].(*widget.Label)
			l1.SetText(h.Target)
			l2.Importance = resultImportance(h)
			l2.SetText(h.Result)
			l3.SetText(kindTag(h.Kind) + " · " + when(h.Start) + " · " + h.Profile)
		},
	)
	a.histList.OnSelected = func(i widget.ListItemID) {
		if a.syncing || i >= len(a.history) {
			return
		}
		h := a.history[i]
		a.histSel = h.ID
		a.trace.show(h.ID)
		if h.Kind == "call" {
			a.number.SetText(h.Target)
		}
	}
	clearBtn := widget.NewButtonWithIcon("Clear", theme.ContentClearIcon(), func() {
		dialog.ShowConfirm("Clear history", "Remove all finished entries and their traces?", func(yes bool) {
			if yes {
				a.rec.Clear()
			}
		}, a.win)
	})

	top := container.NewVBox(
		header("Call"),
		widget.NewSeparator(),
		a.asLabel,
		a.number,
		container.NewGridWithColumns(2, a.callBtn, a.hangBtn),
		a.status,
		a.rtp,
		container.NewGridWithColumns(3, a.holdBtn, a.xferBtn, dialpad),
		container.NewBorder(nil, nil, a.mute, batch),
		widget.NewSeparator(),
		header("Recent", clearBtn),
	)
	return container.NewPadded(container.NewBorder(top, nil, nil, nil, a.histList))
}

func kindTag(kind string) string {
	switch kind {
	case "call":
		return "CALL"
	case "options":
		return "OPTIONS"
	case "register":
		return "REGISTER"
	}
	return "INBOUND"
}

func when(t time.Time) string {
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04:05")
	}
	return t.Format("Jan 2 15:04")
}

func resultImportance(h engine.SessionInfo) widget.Importance {
	r := h.Result
	switch {
	case h.Active:
		return widget.WarningImportance
	case strings.HasPrefix(r, "Answered"), strings.HasPrefix(r, "2"), strings.HasPrefix(r, "Registered"), r == "Unregistered":
		return widget.SuccessImportance
	case r == "Cancelled", r == "Unsolicited", r == "Interrupted":
		return widget.LowImportance
	}
	return widget.DangerImportance
}

func (a *App) startCall() {
	if a.call != nil && a.call.Info().State != engine.StateEnded {
		return
	}
	p, ok := a.currentProfile()
	if !ok {
		dialog.ShowInformation("No user selected", "Add or select a user in the left column first.", a.win)
		return
	}
	c, err := a.eng.Call(p, a.number.Text, func() { fyne.Do(a.refreshCall) })
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	a.call = c
	a.padMode = ""
	a.mute.SetChecked(false)
	a.selectSession(c.ID)
	a.refreshCall()
}

func (a *App) refreshCall() {
	if a.call == nil {
		a.status.Importance = widget.LowImportance
		a.status.SetText("Idle")
		a.rtp.SetText("")
		a.hangBtn.Disable()
		a.mute.Disable()
		a.holdBtn.Disable()
		a.xferBtn.Disable()
		a.refreshDialpad()
		return
	}
	info := a.call.Info()
	text := info.Status
	switch info.State {
	case engine.StateInCall:
		d := time.Since(info.Answered)
		text = fmt.Sprintf("In call  %d:%02d", int(d.Minutes()), int(d.Seconds())%60)
		a.status.Importance = widget.SuccessImportance
	case engine.StateEnded:
		a.status.Importance = widget.MediumImportance
		if resultImportance(engine.SessionInfo{Result: info.Status}) == widget.DangerImportance {
			a.status.Importance = widget.DangerImportance
		}
		text = "Ended: " + info.Status
	default:
		a.status.Importance = widget.WarningImportance
	}
	a.status.SetText(text)

	live := info.State != engine.StateEnded
	setEnabled(a.hangBtn, live)
	setEnabled(a.callBtn, !live)
	setEnabled(a.mute, info.State == engine.StateInCall)
	setEnabled(a.holdBtn, info.State == engine.StateInCall)
	setEnabled(a.xferBtn, info.State == engine.StateInCall)
	if a.call.Held() {
		a.holdBtn.SetText("Resume")
		a.holdBtn.SetIcon(theme.MediaPlayIcon())
		if info.State == engine.StateInCall {
			a.status.SetText(text + "  (on hold)")
		}
	} else {
		a.holdBtn.SetText("Hold")
		a.holdBtn.SetIcon(theme.MediaPauseIcon())
	}
	a.refreshDialpad()

	if st, ok := a.call.MediaStats(); ok {
		s := fmt.Sprintf("RTP sent %d · received %d · lost %d", st.Sent, st.Recv, st.Lost)
		if st.MOS > 0 {
			s = st.Quality.Describe() + "\n" + s
		}
		if st.Codec != "" {
			s += " · " + st.Codec
		}
		if st.Path == "relay" {
			s += " · via TURN"
		}
		if st.SRTP != "" {
			s += "\nencryption: " + st.SRTP
		}
		if st.RecvFrom != "" {
			s += "\nmedia from " + st.RecvFrom
		} else if st.Remote != "" {
			s += "\nmedia to " + st.Remote
		}
		if st.ICE != "" {
			s += "\nICE: " + st.ICE
		}
		if st.Public != "" {
			s += "\npublic RTP address " + st.Public
		}
		if st.Audio != "" && st.Audio != "disabled" {
			s += "\nno working sound device: sending silence"
		}
		a.rtp.SetText(s)
	}
}

func setEnabled(w fyne.Disableable, on bool) {
	if on {
		w.Enable()
	} else {
		w.Disable()
	}
}

// tightVBox stacks labels with their inner padding overlapped so that
// multi-line list items stay compact.
type tightVBox struct{}

func (tightVBox) overlap() float32 { return theme.Padding() * 2.5 }

func (l tightVBox) MinSize(objs []fyne.CanvasObject) fyne.Size {
	var w, h float32
	for i, o := range objs {
		m := o.MinSize()
		w = max(w, m.Width)
		h += m.Height
		if i > 0 {
			h -= l.overlap()
		}
	}
	return fyne.NewSize(w, h)
}

func (l tightVBox) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	var y float32
	for _, o := range objs {
		h := o.MinSize().Height
		o.Move(fyne.NewPos(0, y))
		o.Resize(fyne.NewSize(size.Width, h))
		y += h - l.overlap()
	}
}

// inCall reports whether DTMF can be sent right now.
func (a *App) inCall() bool {
	return a.call != nil && a.call.Info().State == engine.StateInCall
}

func (a *App) refreshDialpad() {
	if a.padWin == nil {
		return
	}
	if a.inCall() {
		a.padHint.SetText("In call: keys are sent as DTMF")
	} else {
		a.padHint.SetText("No call: keys type into the number box")
	}
}

// showDialpad opens (or focuses) a separate keypad window. During a call
// its keys send DTMF; otherwise they dial into the number field. The
// computer keyboard works too while the window has focus.
func (a *App) showDialpad() {
	if a.padWin != nil {
		a.padWin.RequestFocus()
		return
	}
	w := a.fa.NewWindow("Dialpad")
	a.padWin = w
	a.padShown = widget.NewLabelWithStyle("", fyne.TextAlignCenter, fyne.TextStyle{Monospace: true, Bold: true})
	a.padShown.Truncation = fyne.TextTruncateClip
	a.padShown.SizeName = theme.SizeNameSubHeadingText
	a.padHint = widget.NewLabel("")
	a.padHint.Alignment = fyne.TextAlignCenter
	a.padHint.Importance = widget.LowImportance
	a.padHint.SizeName = theme.SizeNameCaptionText

	press := func(d string) {
		if a.inCall() {
			a.call.SendDTMF(d, a.padMode)
			t := a.padShown.Text + d
			if len(t) > 18 {
				t = t[len(t)-18:]
			}
			a.padShown.SetText(t)
		} else {
			a.number.SetText(a.number.Text + d)
			a.padShown.SetText(a.number.Text)
		}
	}
	grid := container.NewGridWithColumns(3)
	for _, d := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"} {
		grid.Add(widget.NewButton(d, func() { press(d) }))
	}
	w.Canvas().SetOnTypedRune(func(r rune) {
		if strings.ContainsRune("0123456789*#", r) {
			press(string(r))
		}
	})
	w.SetOnClosed(func() { a.padWin = nil })
	// DTMF method: starts on the user's default, can be changed per call.
	methods := []string{"Account default", "RFC 4733 (RTP events)", "SIP INFO", "In-band tones"}
	values := []string{"", "rfc4733", engine.DTMFInfo, engine.DTMFInband}
	sel := widget.NewSelect(methods, func(v string) {
		for i, m := range methods {
			if m == v {
				a.padMode = values[i]
			}
		}
	})
	sel.SetSelectedIndex(0)
	for i, v := range values {
		if v == a.padMode {
			sel.SetSelectedIndex(i)
		}
	}
	method := widget.NewLabel("DTMF as")
	method.Importance = widget.LowImportance
	w.SetContent(container.NewPadded(container.NewBorder(
		container.NewVBox(a.padShown, widget.NewSeparator()),
		container.NewVBox(container.NewBorder(nil, nil, method, nil, sel), a.padHint), nil, nil, grid)))
	w.Resize(fyne.NewSize(280, 400))
	a.refreshDialpad()
	w.Show()
}

// fileSafe makes a name usable as a file name.
func fileSafe(name string) string {
	out := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>| @`, r) {
			return '_'
		}
		return r
	}, name)
	if out == "" {
		return "account"
	}
	return out
}

func (a *App) toggleHold() {
	c := a.call
	if c == nil {
		return
	}
	want := !c.Held()
	a.holdBtn.Disable()
	go func() {
		err := c.Hold(want)
		fyne.Do(func() {
			if err != nil {
				dialog.ShowError(err, a.win)
			}
			a.refreshCall()
		})
	}()
}

// transferDialog asks where to send the far end (blind transfer).
func (a *App) transferDialog() {
	c := a.call
	if c == nil {
		return
	}
	target := widget.NewEntry()
	target.SetPlaceHolder("Number or sip:user@host")
	content := container.NewVBox(target, hint("Blind transfer: the far end is told (REFER) to call this destination. This call ends once it reports the new call was answered; if the transfer fails, this call stays up. Progress appears in the trace."))
	d := dialog.NewCustomConfirm("Transfer call", "Transfer", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		go func() {
			if err := c.Transfer(target.Text); err != nil {
				fyne.Do(func() { dialog.ShowError(err, a.win) })
			}
		}()
	}, a.win)
	d.Resize(fyne.NewSize(460, 220))
	d.Show()
	a.win.Canvas().Focus(target)
}

// batchDialog runs repeat/concurrency tests without using the sound card.
func (a *App) batchDialog() {
	p, ok := a.currentProfile()
	if !ok {
		dialog.ShowInformation("No user selected", "Add or select a user in the left column first.", a.win)
		return
	}
	number := entry(a.number.Text, "Number or sip:user@host")
	total := entry("10", "")
	conc := entry("2", "")
	hold := entry("5", "")
	out := widget.NewLabelWithStyle("Each call is placed without the microphone or speaker (the audio file from Settings is sent if one is set), held for the given time, then hung up. Every call also appears under Recent with its full trace.", fyne.TextAlignLeading, fyne.TextStyle{})
	out.Wrapping = fyne.TextWrapWord
	bar := widget.NewProgressBar()
	var stop func()
	var start *widget.Button
	start = widget.NewButtonWithIcon("Start", theme.MediaPlayIcon(), func() {
		if stop != nil { // running: this is the Stop button
			stop()
			return
		}
		n := func(e *widget.Entry, def, lo, hi int) int {
			v, err := strconv.Atoi(strings.TrimSpace(e.Text))
			if err != nil {
				v = def
			}
			return max(lo, min(hi, v))
		}
		opt := engine.BatchOptions{Number: number.Text, Total: n(total, 10, 1, 10000), Concurrent: n(conc, 1, 1, 200), HoldSecs: n(hold, 5, 1, 3600)}
		if engine.CleanNumber(opt.Number) == "" {
			dialog.ShowError(fmt.Errorf("enter a number or SIP URI to call"), a.win)
			return
		}
		out.TextStyle = fyne.TextStyle{Monospace: true}
		start.SetText("Stop")
		start.SetIcon(theme.MediaStopIcon())
		stop = a.eng.RunBatch(p, opt, func(bp engine.BatchProgress) {
			fyne.Do(func() {
				bar.SetValue(float64(bp.Finished) / float64(max(bp.Total, 1)))
				out.SetText(bp.Summary())
				if !bp.Running {
					stop = nil
					start.SetText("Start")
					start.SetIcon(theme.MediaPlayIcon())
				}
			})
		})
	})
	start.Importance = widget.SuccessImportance
	form := widget.NewForm(
		widget.NewFormItem("Call", number),
		widget.NewFormItem("Total calls", total),
		widget.NewFormItem("At the same time", conc),
		widget.NewFormItem("Hold each for (s)", hold),
	)
	content := container.NewBorder(container.NewVBox(form, start, bar), nil, nil, nil, container.NewVScroll(out))
	d := dialog.NewCustom("Batch test as "+p.Name, "Close", content, a.win)
	d.SetOnClosed(func() {
		if stop != nil {
			stop()
		}
	})
	d.Resize(fyne.NewSize(560, 560))
	d.Show()
}
