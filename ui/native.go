package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/storage"
	"github.com/ncruces/zenity"
)

// File pickers use the operating system's own dialog (Explorer on Windows,
// Finder on macOS, zenity/kdialog on Linux). When that is not available —
// typically a Linux machine without zenity — the built-in picker is shown.

// nativeDialogs can be switched off (tests, or if the OS dialog misbehaves).
var nativeDialogs = true

func patterns(exts []string) []string {
	out := make([]string, len(exts))
	for i, e := range exts {
		out[i] = "*" + e
	}
	return out
}

// native runs an OS dialog off the UI thread. It returns false when the OS
// has no usable dialog, in which case the caller shows the built-in one.
func (a *App) native(run func() (string, error), onPick func(string), fallback func()) {
	if !nativeDialogs || !zenity.IsAvailable() {
		fallback()
		return
	}
	go func() {
		path, err := run()
		fyne.Do(func() {
			switch {
			case err == nil && path != "":
				onPick(path)
			case err == nil || errors.Is(err, zenity.ErrCanceled):
				// cancelled: nothing to do
			default:
				fallback() // the OS dialog failed to start
			}
		})
	}()
}

// pickOpen asks for an existing file.
func (a *App) pickOpen(title, desc string, exts []string, onPick func(path string)) {
	a.native(func() (string, error) {
		return zenity.SelectFile(zenity.Title(title),
			zenity.FileFilters{{Name: desc, Patterns: patterns(exts), CaseFold: true}, {Name: "All files", Patterns: []string{"*"}}})
	}, onPick, func() {
		fd := dialog.NewFileOpen(func(r fyne.URIReadCloser, err error) {
			if err != nil {
				dialog.ShowError(err, a.win)
				return
			}
			if r == nil {
				return
			}
			_ = r.Close()
			onPick(r.URI().Path())
		}, a.win)
		if len(exts) > 0 {
			fd.SetFilter(storage.NewExtensionFileFilter(exts))
		}
		fd.Show()
	})
}

// pickFolder asks for a directory, starting in start when it exists.
func (a *App) pickFolder(title, start string, onPick func(path string)) {
	a.native(func() (string, error) {
		opts := []zenity.Option{zenity.Title(title), zenity.Directory()}
		if st, err := os.Stat(start); err == nil && st.IsDir() {
			opts = append(opts, zenity.Filename(start+string(filepath.Separator)))
		}
		return zenity.SelectFile(opts...)
	}, onPick, func() {
		fd := dialog.NewFolderOpen(func(u fyne.ListableURI, err error) {
			if err != nil {
				dialog.ShowError(err, a.win)
				return
			}
			if u != nil {
				onPick(u.Path())
			}
		}, a.win)
		if st, err := os.Stat(start); err == nil && st.IsDir() {
			if l, err := storage.ListerForURI(storage.NewFileURI(start)); err == nil {
				fd.SetLocation(l)
			}
		}
		fd.Show()
	})
}

// saveFile asks where to save and writes data there.
func (a *App) saveFile(title, name, desc string, ext string, data []byte) {
	a.native(func() (string, error) {
		return zenity.SelectFileSave(zenity.Title(title), zenity.Filename(name), zenity.ConfirmOverwrite(),
			zenity.FileFilters{{Name: desc, Patterns: []string{"*" + ext}, CaseFold: true}})
	}, func(path string) {
		if ext != "" && !strings.EqualFold(filepath.Ext(path), ext) {
			path += ext
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			dialog.ShowError(err, a.win)
		}
	}, func() {
		fd := dialog.NewFileSave(func(w fyne.URIWriteCloser, err error) {
			if err != nil {
				dialog.ShowError(err, a.win)
				return
			}
			if w == nil {
				return
			}
			defer func() { _ = w.Close() }()
			if _, err := w.Write(data); err != nil {
				dialog.ShowError(err, a.win)
			}
		}, a.win)
		fd.SetFileName(name)
		if ext != "" {
			fd.SetFilter(storage.NewExtensionFileFilter([]string{ext}))
		}
		fd.Show()
	})
}
