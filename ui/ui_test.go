package ui

import (
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"

	"siptester/engine"
)

func sample(rec *engine.Recorder) string {
	rec.Begin("opt1", "options", "Carrier A trunk", "203.0.113.10")
	rec.SIPTraceWrite("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("OPTIONS sip:203.0.113.10 SIP/2.0\r\nCall-ID: opt1\r\nCSeq: 1 OPTIONS\r\n\r\n"))
	rec.SIPTraceRead("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("SIP/2.0 200 OK\r\nCall-ID: opt1\r\nCSeq: 1 OPTIONS\r\n\r\n"))
	rec.SetResult("opt1", "200 OK · 23ms", false)

	rec.Begin("reg1", "register", "Office PBX", "1001@pbx.example.com")
	rec.SetResult("reg1", "Registered · expires 300s", true)

	rec.Begin("c0", "call", "Carrier A trunk", "442071234567")
	rec.SetResult("c0", "403 Forbidden", false)

	id := "c1"
	rec.Begin(id, "call", "Carrier A trunk", "15551234567")
	rec.Note(id, "Calling sip:99#15551234567@203.0.113.10 via 203.0.113.10 (UDP, direct trunk, no registration) · local 192.168.1.20 · RTP port 10042")
	inv := "INVITE sip:99#15551234567@203.0.113.10 SIP/2.0\r\nVia: SIP/2.0/UDP 192.168.1.20:5060;branch=z9hG4bK.abc;rport\r\nFrom: <sip:15550001111@192.168.1.20>;tag=abc\r\nTo: <sip:99#15551234567@203.0.113.10>\r\nCall-ID: c1\r\nCSeq: 1 INVITE\r\nContact: <sip:15550001111@192.168.1.20:5060>\r\nContent-Type: application/sdp\r\nContent-Length: 240\r\n\r\nv=0\r\no=- 1 1 IN IP4 192.168.1.20\r\ns=SIPTester\r\nc=IN IP4 192.168.1.20\r\nt=0 0\r\nm=audio 10042 RTP/AVP 0 8 101\r\na=rtpmap:0 PCMU/8000\r\n"
	rec.SIPTraceWrite("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte(inv))
	for _, r := range []string{"100 Trying", "180 Ringing", "183 Session Progress"} {
		rec.SIPTraceRead("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("SIP/2.0 "+r+"\r\nCall-ID: c1\r\nCSeq: 1 INVITE\r\n\r\n"))
	}
	rec.SIPTraceRead("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("SIP/2.0 200 OK\r\nCall-ID: c1\r\nCSeq: 1 INVITE\r\n\r\n"))
	rec.SIPTraceWrite("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("ACK sip:99#15551234567@203.0.113.10 SIP/2.0\r\nCall-ID: c1\r\nCSeq: 1 ACK\r\n\r\n"))
	rec.Note(id, "RTP: first packet received from 203.0.113.44:18222 (payload type 0)")
	rec.SIPTraceRead("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("BYE sip:15550001111@192.168.1.20:5060 SIP/2.0\r\nCall-ID: c1\r\nCSeq: 2 BYE\r\n\r\n"))
	rec.SIPTraceWrite("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("SIP/2.0 200 OK\r\nCall-ID: c1\r\nCSeq: 2 BYE\r\n\r\n"))
	rec.SIPTraceRead("UDP", "0.0.0.0:5060", "203.0.113.10:5060", []byte("SIP/2.0 503 Service Unavailable\r\nCall-ID: c1\r\nCSeq: 3 INFO\r\n\r\n"))
	rec.SetResult(id, "Answered · 0:42 · remote hangup", false)
	return id
}

func init() { nativeDialogs = false } // never pop OS dialogs from tests

func TestScreenshot(t *testing.T) {
	out := os.Getenv("SHOT_DIR")
	if out == "" {
		t.Skip("set SHOT_DIR to render screenshots")
	}
	fa := test.NewApp()
	defer fa.Quit()
	for _, variant := range []string{"dark", "light"} {
		if variant == "dark" {
			fa.Settings().SetTheme(forced{Theme{}, 0})
		} else {
			fa.Settings().SetTheme(forced{Theme{}, 1})
		}
		rec := engine.NewRecorder("")
		eng := engine.New(rec)
		eng.DisableAudio = true
		s := engine.DefaultSettings()
		s.LocalPort = 0
		if err := eng.Start(s); err != nil {
			t.Fatal(err)
		}
		cfg := &engine.Config{Settings: s, Profiles: []engine.Profile{
			{ID: "a", Name: "Carrier A trunk", Mode: engine.ModeDirect, Server: "203.0.113.10", User: "15550001111", Transport: "UDP"},
			{ID: "b", Name: "Office PBX", Mode: engine.ModeRegister, Server: "pbx.example.com", User: "1001", Transport: "TLS"},
		}}
		id := sample(rec)
		w := test.NewWindow(nil)
		u := New(fa, w, cfg, eng)
		w.SetContent(u.Content())
		w.Resize(fyne.NewSize(1360, 800))
		u.selectSession(id)
		u.number.SetText("15551234567")
		u.trace.rows[1].setOpen(true)
		u.profList.Select(1)
		time.Sleep(200 * time.Millisecond)
		save(t, w, out+"/main-"+variant+".png")

		if variant == "dark" {
			cfg.Profiles[0].Codecs = "G729,PCMA"
			u.editProfile(&cfg.Profiles[0])
			u.userTabs.SelectIndex(2)
			save(t, w, out+"/profile.png")
		} else {
			u.editSettings()
			u.settingsTabs.SelectIndex(3)
			time.Sleep(100 * time.Millisecond)
			save(t, w, out+"/settings.png")
			for _, o := range w.Canvas().Overlays().List() {
				w.Canvas().Overlays().Remove(o)
			}
			u.batchDialog()
			save(t, w, out+"/batch.png")
			for _, o := range w.Canvas().Overlays().List() {
				w.Canvas().Overlays().Remove(o)
			}
			u.showDialpad()
			u.padWin.Resize(fyne.NewSize(280, 400))
			save(t, u.padWin, out+"/dialpad.png")
		}
		w.Close()
		eng.Stop()
	}
}

func save(t *testing.T, w fyne.Window, path string) {
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	_ = png.Encode(f, w.Canvas().Capture())
}

// Duplicate, export and import go through the same code the menu uses.
func TestDuplicateAndImport(t *testing.T) {
	fa := test.NewApp()
	defer fa.Quit()
	rec := engine.NewRecorder("")
	eng := engine.New(rec)
	cfg := &engine.Config{Settings: engine.DefaultSettings(), Profiles: []engine.Profile{
		{ID: "a", Name: "Carrier A", Mode: engine.ModeDirect, Server: "203.0.113.10", User: "1555", Prefix: "9#", Codecs: "G729,PCMA"},
	}}
	w := test.NewWindow(nil)
	u := New(fa, w, cfg, eng)
	w.SetContent(u.Content())
	w.Resize(fyne.NewSize(1360, 800))

	u.duplicateProfile()
	if out := os.Getenv("SHOT_DIR"); out != "" {
		save(t, w, out+"/duplicate.png")
	}
	if len(cfg.Profiles) != 1 {
		t.Fatal("duplicate must not add a user until saved")
	}

	data, _ := engine.ExportProfiles(cfg.Profiles, false)
	u.importData(data)
	if out := os.Getenv("SHOT_DIR"); out != "" {
		for _, o := range w.Canvas().Overlays().List() {
			w.Canvas().Overlays().Remove(o)
		}
		cfg.Profiles = append(cfg.Profiles, engine.Profile{ID: "c", Name: "Office PBX", Mode: engine.ModeRegister, Server: "pbx.example.com", User: "1001"})
		u.refreshUsers()
		u.exportUsers()
		save(t, w, out+"/export.png")
		cfg.Profiles = cfg.Profiles[:2]
	}
	if len(cfg.Profiles) != 2 || cfg.Profiles[1].Name != "Carrier A (2)" || cfg.Profiles[1].Prefix != "9#" ||
		cfg.Profiles[1].Codecs != "G729,PCMA" || cfg.Profiles[1].ID == "a" || u.selected != 1 {
		t.Fatalf("%+v", cfg.Profiles)
	}
}

// Dragging a codec row reorders the list; ticks stay with their codec.
func TestCodecDragReorder(t *testing.T) {
	fa := test.NewApp()
	defer fa.Quit()
	c := newCodecPicker("PCMU,PCMA")
	w := test.NewWindow(c.box)
	defer w.Close()
	w.Resize(fyne.NewSize(400, 220))
	if got := strings.Join(c.order, ","); got != "PCMU,PCMA,G729,opus" || c.value() != "PCMU,PCMA" {
		t.Fatalf("start order %s / %s", got, c.value())
	}
	row := c.rows["PCMU"]
	h := row.Size().Height + 4
	drag := func(r *codecRow, dy float32) {
		for moved := float32(0); moved < dy || moved < -dy; moved += 5 {
			step := float32(5)
			if dy < 0 {
				step = -5
			}
			r.Dragged(&fyne.DragEvent{Dragged: fyne.Delta{DY: step}})
		}
		r.DragEnd()
	}
	drag(row, 2*h) // PCMU down two places
	if got := strings.Join(c.order, ","); got != "PCMA,G729,PCMU,opus" {
		t.Fatalf("after dragging down: %s", got)
	}
	if c.box.Objects[2] != fyne.CanvasObject(row) || c.value() != "PCMA,PCMU" {
		t.Fatalf("widgets or ticks out of step: %s", c.value())
	}
	drag(c.rows["opus"], -10*h) // far past the top: stops at first place
	if got := strings.Join(c.order, ","); got != "opus,PCMA,G729,PCMU" {
		t.Fatalf("after dragging up: %s", got)
	}
	if !c.rows["opus"].up.Disabled() || c.rows["opus"].down.Disabled() || !c.rows["PCMU"].down.Disabled() {
		t.Error("arrow buttons not updated after the move")
	}
	// The real driver must route a drag anywhere on the row to it.
	test.Drag(w.Canvas(), c.rows["PCMA"].Position().Add(fyne.NewPos(120, 8)), 0, h)
	if got := strings.Join(c.order, ","); got != "opus,G729,PCMA,PCMU" {
		t.Fatalf("after a canvas drag: %s", got)
	}
}
