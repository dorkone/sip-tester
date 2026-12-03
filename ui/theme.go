package ui

import (
	"image/color"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/theme"
)

// Theme is the stock Fyne theme tightened up for a dense diagnostic tool.
type Theme struct{}

func (Theme) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	return themeColor(n, v)
}

// themeColor lifts the contrast of secondary text, which carries real
// information here (timestamps, addresses, hints).
func themeColor(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	dark := v == theme.VariantDark
	switch n {
	case theme.ColorNamePlaceHolder:
		if dark {
			return color.NRGBA{0x9a, 0xa3, 0xb2, 0xff}
		}
		return color.NRGBA{0x5b, 0x64, 0x72, 0xff}
	case theme.ColorNameDisabled:
		if dark {
			return color.NRGBA{0x8a, 0x93, 0xa2, 0xff}
		}
		return color.NRGBA{0x6b, 0x74, 0x82, 0xff}
	case theme.ColorNameSuccess:
		if dark {
			return color.NRGBA{0x34, 0xd3, 0x99, 0xff}
		}
		return color.NRGBA{0x04, 0x78, 0x57, 0xff}
	}
	return theme.DefaultTheme().Color(n, v)
}
func (Theme) Font(s fyne.TextStyle) fyne.Resource     { return theme.DefaultTheme().Font(s) }
func (Theme) Icon(n fyne.ThemeIconName) fyne.Resource { return theme.DefaultTheme().Icon(n) }
func (Theme) Size(n fyne.ThemeSizeName) float32 {
	switch n {
	case theme.SizeNameText:
		return 13
	case theme.SizeNameCaptionText:
		return 11
	case theme.SizeNameInnerPadding:
		return 6
	case theme.SizeNameInlineIcon:
		return 18
	}
	return theme.DefaultTheme().Size(n)
}

// forced pins a light/dark variant (used for rendering tests).
type forced struct {
	Theme
	variant fyne.ThemeVariant
}

func (f forced) Color(n fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	return themeColor(n, f.variant)
}
