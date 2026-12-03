package ui

import (
	"fmt"
	"image/color"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"siptester/engine"
)

var (
	colOut  = color.NRGBA{0x3b, 0x82, 0xf6, 0xff} // sent by us
	colIn   = color.NRGBA{0x10, 0xb9, 0x81, 0xff} // received
	colNote = color.NRGBA{0x9c, 0xa3, 0xaf, 0xff}
)

// tapRow is a clickable, hover-highlighted container.
type tapRow struct {
	widget.BaseWidget
	content fyne.CanvasObject
	bg      *canvas.Rectangle
	onTap   func()
}

func newTapRow(content fyne.CanvasObject, onTap func()) *tapRow {
	r := &tapRow{content: content, onTap: onTap, bg: canvas.NewRectangle(color.Transparent)}
	r.ExtendBaseWidget(r)
	return r
}

func (r *tapRow) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(container.NewStack(r.bg, r.content))
}
func (r *tapRow) Tapped(*fyne.PointEvent) { r.onTap() }
func (r *tapRow) Cursor() desktop.Cursor  { return desktop.PointerCursor }
func (r *tapRow) MouseIn(*desktop.MouseEvent) {
	r.bg.FillColor = theme.Color(theme.ColorNameHover)
	r.bg.Refresh()
}
func (r *tapRow) MouseMoved(*desktop.MouseEvent) {}
func (r *tapRow) MouseOut() {
	r.bg.FillColor = color.Transparent
	r.bg.Refresh()
}

// traceRow is one message (expandable) or note in the trace column.
type traceRow struct {
	entry    engine.Entry
	root     *fyne.Container
	chevron  *widget.Icon
	detail   fyne.CanvasObject
	open     bool
	relayout func()
}

func bar(c color.Color) *canvas.Rectangle {
	r := canvas.NewRectangle(c)
	r.SetMinSize(fyne.NewSize(4, 0))
	return r
}

func newTraceRow(e engine.Entry) *traceRow {
	r := &traceRow{entry: e}
	ts := widget.NewLabelWithStyle(e.Time.Format("15:04:05.000"), fyne.TextAlignLeading, fyne.TextStyle{Monospace: true})
	ts.Importance = widget.LowImportance

	if e.Note {
		txt := widget.NewLabelWithStyle(e.Summary, fyne.TextAlignLeading, fyne.TextStyle{Italic: true})
		txt.Wrapping = fyne.TextWrapWord
		txt.Selectable = true
		icon := widget.NewIcon(theme.InfoIcon())
		r.root = container.NewVBox(container.NewBorder(nil, nil,
			container.NewHBox(bar(colNote), icon, ts), nil, txt))
		return r
	}

	arrow, c := "← ", colIn
	if e.Out {
		arrow, c = "→ ", colOut
	}
	sum := widget.NewLabelWithStyle(arrow+e.Summary, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	sum.Truncation = fyne.TextTruncateEllipsis
	switch code := e.StatusCode(); {
	case code >= 400:
		sum.Importance = widget.DangerImportance
	case code >= 200 && code < 300:
		sum.Importance = widget.SuccessImportance
	case code >= 100 && code < 200:
		sum.TextStyle.Bold = false
	}
	peer := widget.NewLabel(e.Remote)
	peer.Importance = widget.LowImportance

	r.chevron = widget.NewIcon(theme.MenuExpandIcon())
	header := newTapRow(container.NewBorder(nil, nil,
		container.NewHBox(bar(c), r.chevron, ts), peer, sum), r.toggle)
	r.root = container.NewVBox(header)
	return r
}

func (r *traceRow) toggle() { r.setOpen(!r.open) }

func (r *traceRow) setOpen(open bool) {
	if r.entry.Note || r.open == open {
		return
	}
	r.open = open
	if open {
		if r.detail == nil {
			r.detail = r.buildDetail()
		}
		r.chevron.SetResource(theme.MenuDropDownIcon())
		r.root.Add(r.detail)
	} else {
		r.chevron.SetResource(theme.MenuExpandIcon())
		r.root.Remove(r.detail)
	}
	r.root.Refresh()
	if r.relayout != nil {
		r.relayout()
	}
}

func (r *traceRow) buildDetail() fyne.CanvasObject {
	e := r.entry
	dir := fmt.Sprintf("%s   %s  ←  %s", e.Transport, e.Local, e.Remote)
	if e.Out {
		dir = fmt.Sprintf("%s   %s  →  %s", e.Transport, e.Local, e.Remote)
	}
	meta := widget.NewLabel(dir)
	meta.Importance = widget.LowImportance
	meta.SizeName = theme.SizeNameCaptionText

	raw := strings.TrimRight(strings.ReplaceAll(e.Raw, "\r\n", "\n"), "\n")
	body := widget.NewLabelWithStyle(raw, fyne.TextAlignLeading, fyne.TextStyle{Monospace: true})
	body.Wrapping = fyne.TextWrapBreak
	body.Selectable = true

	bg := canvas.NewRectangle(theme.Color(theme.ColorNameInputBackground))
	bg.CornerRadius = 4
	return container.NewBorder(nil, nil, bar(color.Transparent), nil,
		container.NewStack(bg, container.NewVBox(meta, body)))
}

// tracePane is the third column.
type tracePane struct {
	app    *App
	title  *widget.Label
	sub    *widget.Label
	box    *fyne.Container
	scroll *container.Scroll
	empty  *widget.Label
	rows   []*traceRow
	id     string
	count  int
	root   fyne.CanvasObject
	btns   []*widget.Button
}

func newTracePane(a *App) *tracePane {
	t := &tracePane{app: a}
	t.title = widget.NewLabelWithStyle("SIP trace", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	t.title.Truncation = fyne.TextTruncateEllipsis
	t.sub = widget.NewLabel("")
	t.sub.Importance = widget.LowImportance
	t.sub.Truncation = fyne.TextTruncateEllipsis
	t.box = container.NewVBox()
	t.scroll = container.NewVScroll(t.box)
	t.empty = widget.NewLabel("Place a call, send an OPTIONS ping, or pick an entry under Recent\nto see every SIP message exchanged.")
	t.empty.Alignment = fyne.TextAlignCenter
	t.empty.Importance = widget.LowImportance

	expand := widget.NewButtonWithIcon("Expand all", theme.MenuDropDownIcon(), func() { t.setAll(true) })
	collapse := widget.NewButtonWithIcon("Collapse all", theme.MenuDropUpIcon(), func() { t.setAll(false) })
	cp := widget.NewButtonWithIcon("Copy", theme.ContentCopyIcon(), t.copy)
	txt := widget.NewButtonWithIcon("Save .txt", theme.DocumentSaveIcon(), func() { t.save(false) })
	pcap := widget.NewButtonWithIcon("Save .pcap", theme.DocumentSaveIcon(), func() { t.save(true) })
	t.btns = []*widget.Button{expand, collapse, cp, txt, pcap}
	for _, b := range t.btns {
		b.Disable()
	}

	head := container.NewVBox(
		container.NewBorder(nil, nil, nil, container.NewHBox(expand, collapse, cp, txt, pcap), t.title),
		t.sub,
		widget.NewSeparator(),
	)
	t.root = container.NewBorder(head, nil, nil, nil, container.NewStack(t.scroll, container.NewCenter(t.empty)))
	return t
}

// show switches the pane to another session.
func (t *tracePane) show(id string) {
	if id == t.id {
		return
	}
	t.id, t.count, t.rows = id, 0, nil
	t.box.RemoveAll()
	t.update()
	t.scroll.ScrollToTop()
}

// update appends entries recorded since the last call and refreshes the header.
func (t *tracePane) update() {
	info, entries, ok := t.app.rec.Get(t.id, t.count)
	if !ok {
		t.id, t.count, t.rows = "", 0, nil
		t.box.RemoveAll()
		t.title.SetText("SIP trace")
		t.sub.SetText("")
		t.empty.Show()
		for _, b := range t.btns {
			b.Disable()
		}
		return
	}
	t.empty.Hide()
	for _, b := range t.btns {
		b.Enable()
	}
	t.title.SetText(kindTitle(info.Kind) + "  " + info.Target)
	msgs := info.Count
	t.sub.SetText(fmt.Sprintf("%s · %s · %s · %d entries",
		info.Start.Format("2006-01-02 15:04:05"), info.Profile, info.Result, msgs))

	if len(entries) == 0 {
		return
	}
	atBottom := t.scroll.Offset.Y >= t.box.Size().Height-t.scroll.Size().Height-40
	for _, e := range entries {
		r := newTraceRow(e)
		r.relayout = t.box.Refresh
		t.rows = append(t.rows, r)
		t.box.Add(r.root)
	}
	t.count += len(entries)
	if atBottom && info.Active {
		t.scroll.ScrollToBottom()
	}
}

func (t *tracePane) setAll(open bool) {
	for _, r := range t.rows {
		relayout := r.relayout
		r.relayout = nil // lay out once at the end, not per row
		r.setOpen(open)
		r.relayout = relayout
	}
	t.box.Refresh()
}

func (t *tracePane) copy() {
	info, entries, ok := t.app.rec.Get(t.id, 0)
	if !ok {
		return
	}
	t.app.fa.Clipboard().SetContent(string(engine.ExportText(info, entries)))
}

func (t *tracePane) save(pcap bool) {
	info, entries, ok := t.app.rec.Get(t.id, 0)
	if !ok {
		return
	}
	data, ext := engine.ExportText(info, entries), ".txt"
	if pcap {
		data, ext = engine.ExportPCAP(entries), ".pcap"
	}
	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>| @`, r) {
			return '_'
		}
		return r
	}, info.Target)
	desc := "Text trace"
	if pcap {
		desc = "Packet capture"
	}
	t.app.saveFile("Save SIP trace", fmt.Sprintf("sip-%s-%s-%s%s", info.Kind, name, info.Start.Format("20060102-150405"), ext), desc, ext, data)
}

func kindTitle(kind string) string {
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
