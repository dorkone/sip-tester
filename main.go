// SIP Tester: a desktop tool for testing and debugging outbound SIP calling.
package main

import (
	"path/filepath"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/dialog"

	"siptester/assets"
	"siptester/engine"
	"siptester/ui"
)

// version is shown in the title bar. The Makefile replaces it at build time
// with the git tag (-ldflags "-X main.version=..."); a plain "go build"
// leaves it as "dev".
var version = "dev"

func main() {
	dir := engine.DataDir()
	cfg := engine.LoadConfig(filepath.Join(dir, "config.json"))
	rec := engine.NewRecorder(filepath.Join(dir, "history.json"))
	eng := engine.New(rec)

	fa := app.NewWithID("io.siptester.app")
	fa.SetIcon(fyne.NewStaticResource("siptester.png", assets.IconPNG))
	fa.Settings().SetTheme(ui.Theme{})
	win := fa.NewWindow("SIP Tester " + version)
	win.Resize(fyne.NewSize(1360, 800))

	startErr := eng.Start(cfg.Settings)
	u := ui.New(fa, win, cfg, eng)
	win.SetContent(u.Content())
	stopTicker := u.StartTicker()
	if startErr != nil {
		dialog.ShowError(startErr, win)
	}
	if cfg.LoadError != "" {
		dialog.ShowInformation("Settings", cfg.LoadError, win)
	}

	win.SetMaster()
	win.ShowAndRun()

	stopTicker()
	eng.Stop()
	rec.Close()
}
