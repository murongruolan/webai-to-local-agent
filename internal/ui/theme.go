package ui

import (
	"image/color"
	"os"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
)

var (
	colAppBg    = color.NRGBA{R: 17, G: 20, B: 27, A: 255}
	colSideBg   = color.NRGBA{R: 21, G: 25, B: 34, A: 255}
	colCardBg   = color.NRGBA{R: 27, G: 32, B: 44, A: 255}
	colInputBg  = color.NRGBA{R: 14, G: 17, B: 24, A: 255}
	colBorder   = color.NRGBA{R: 42, G: 49, B: 64, A: 255}
	colBorderHi = color.NRGBA{R: 59, G: 130, B: 246, A: 140}
	colButtonBg = color.NRGBA{R: 34, G: 40, B: 55, A: 255}
	colHoverBg  = color.NRGBA{R: 45, G: 53, B: 72, A: 255}
	colText     = color.NRGBA{R: 236, G: 239, B: 244, A: 255}
	colText2    = color.NRGBA{R: 155, G: 165, B: 183, A: 255}
	colBlue     = color.NRGBA{R: 59, G: 130, B: 246, A: 255}
	colGreen    = color.NRGBA{R: 52, G: 211, B: 153, A: 255}
	colAmber    = color.NRGBA{R: 251, G: 191, B: 36, A: 255}
	colRed      = color.NRGBA{R: 248, G: 113, B: 113, A: 255}
	colBubbleIn = color.NRGBA{R: 27, G: 32, B: 44, A: 255}
	colBubbleOut = color.NRGBA{R: 24, G: 37, B: 58, A: 255}
)

type bridgeTheme struct {
	base     fyne.Theme
	fontReg  fyne.Resource
	fontBold fyne.Resource
}

func NewBridgeTheme() fyne.Theme {
	return newBridgeTheme()
}

func newBridgeTheme() fyne.Theme {
	t := &bridgeTheme{base: theme.DefaultTheme()}
	t.fontReg = loadFirstFontResource([]string{
		`C:\Windows\Fonts\Deng.ttf`,
		`C:\Windows\Fonts\simhei.ttf`,
		`C:\Windows\Fonts\NotoSansSC-VF.ttf`,
		`C:\Windows\Fonts\msyh.ttc`,
	}, "cjk-regular.ttf")
	// Reuse single CJK font for Bold to avoid duplicating a 16MB glyph cache & atlas.
	return t
}

func loadFirstFontResource(paths []string, resName string) fyne.Resource {
	for _, p := range paths {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			return fyne.NewStaticResource(resName, raw)
		}
	}
	return nil
}

func (t *bridgeTheme) Color(name fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameBackground:
		return colAppBg
	case theme.ColorNameOverlayBackground, theme.ColorNameMenuBackground:
		return colCardBg
	case theme.ColorNameButton:
		return colButtonBg
	case theme.ColorNameHover:
		return colHoverBg
	case theme.ColorNameInputBackground:
		return colInputBg
	case theme.ColorNameInputBorder:
		return colBorder
	case theme.ColorNameForeground:
		return colText
	case theme.ColorNamePlaceHolder, theme.ColorNameDisabled:
		return colText2
	case theme.ColorNamePrimary, theme.ColorNameFocus, theme.ColorNameHyperlink:
		return colBlue
	case theme.ColorNameSuccess:
		return colGreen
	case theme.ColorNameWarning:
		return colAmber
	case theme.ColorNameError:
		return colRed
	case theme.ColorNameSeparator:
		return colBorder
	case theme.ColorNameScrollBar:
		return color.NRGBA{R: 176, G: 189, B: 214, A: 170}
	default:
		return t.base.Color(name, theme.VariantDark)
	}
}

func (t *bridgeTheme) Font(style fyne.TextStyle) fyne.Resource {
	if style.Monospace {
		return t.base.Font(style)
	}
	if style.Bold && t.fontBold != nil {
		return t.fontBold
	}
	if t.fontReg != nil {
		return t.fontReg
	}
	return t.base.Font(style)
}

func (t *bridgeTheme) Icon(name fyne.ThemeIconName) fyne.Resource {
	return t.base.Icon(name)
}

func (t *bridgeTheme) Size(name fyne.ThemeSizeName) float32 {
	switch name {
	case theme.SizeNameText:
		return 13
	case theme.SizeNameSubHeadingText:
		return 14
	case theme.SizeNameHeadingText:
		return 16
	case theme.SizeNamePadding:
		return 5
	case theme.SizeNameInnerPadding:
		return 7
	case theme.SizeNameInputRadius, theme.SizeNameSelectionRadius:
		return 6
	case theme.SizeNameScrollBar:
		return 12
	case theme.SizeNameScrollBarSmall:
		return 6
	default:
		return t.base.Size(name)
	}
}

func makeCard(bgColor, borderColor color.Color, content fyne.CanvasObject) fyne.CanvasObject {
	rect := canvas.NewRectangle(bgColor)
	rect.CornerRadius = 8
	rect.StrokeColor = borderColor
	rect.StrokeWidth = 1
	return container.NewStack(rect, container.NewPadded(content))
}

func coloredText(txt string, c color.Color, size float32, bold bool) *canvas.Text {
	t := canvas.NewText(txt, c)
	t.TextSize = size
	t.TextStyle = fyne.TextStyle{Bold: bold}
	return t
}
