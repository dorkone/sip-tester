// Package assets holds files compiled into the program.
package assets

import _ "embed"

// IconPNG is the window/taskbar icon shown at run time. (The icon of the
// Windows .exe file itself comes from icon/app.rc, compiled by "make windows".)
//
//go:embed icon/icon-256.png
var IconPNG []byte
