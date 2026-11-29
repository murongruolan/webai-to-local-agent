package ui

import (
	"math"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/platform"
)

// imeEntry wraps widget.Entry to forward caret coordinates to Windows IMM32
// and support Enter-to-send (Shift+Enter for newline) while focused.
type imeEntry struct {
	widget.Entry
	win       fyne.Window
	onSend    func()
	focused   bool
	shiftDown bool
}

func newIMEMultiLineEntry(win fyne.Window, onSend func()) *imeEntry {
	e := &imeEntry{win: win, onSend: onSend}
	e.MultiLine = true
	e.Wrapping = fyne.TextWrapWord
	e.ExtendBaseWidget(e)
	e.OnCursorChanged = func() {
		e.syncIMECaret()
	}
	return e
}

func (e *imeEntry) FocusGained() {
	e.Entry.FocusGained()
	e.focused = true
	e.syncIMECaret()
}

func (e *imeEntry) FocusLost() {
	e.focused = false
	e.shiftDown = false
	e.Entry.FocusLost()
}

func (e *imeEntry) KeyDown(key *fyne.KeyEvent) {
	if key.Name == desktop.KeyShiftLeft || key.Name == desktop.KeyShiftRight {
		e.shiftDown = true
	}
	e.Entry.KeyDown(key)
}

func (e *imeEntry) KeyUp(key *fyne.KeyEvent) {
	if key.Name == desktop.KeyShiftLeft || key.Name == desktop.KeyShiftRight {
		e.shiftDown = false
	}
	e.Entry.KeyUp(key)
}

func (e *imeEntry) TypedKey(key *fyne.KeyEvent) {
	if (key.Name == fyne.KeyReturn || key.Name == fyne.KeyEnter) && !e.shiftDown {
		if e.onSend != nil {
			e.onSend()
		}
		return
	}
	e.Entry.TypedKey(key)
}

func (e *imeEntry) syncIMECaret() {
	if !e.focused || e.win == nil {
		return
	}
	nw, ok := e.win.(driver.NativeWindow)
	if !ok {
		return
	}
	app := fyne.CurrentApp()
	if app == nil {
		return
	}
	drv := app.Driver()
	if drv == nil {
		return
	}

	absPos := drv.AbsolutePositionForObject(e)
	curPos := e.CursorPosition()
	th := e.Theme()
	textSize := th.Size(theme.SizeNameText)
	innerPad := th.Size(theme.SizeNameInnerPadding)
	lineH := fyne.MeasureText("你好", textSize, e.TextStyle).Height
	if lineH <= 0 {
		lineH = textSize * 1.35
	}

	sz := e.Size()
	relX := curPos.X
	if relX < innerPad {
		relX = innerPad
	}
	if maxX := sz.Width - innerPad; maxX > innerPad && relX > maxX {
		relX = maxX
	}
	relY := curPos.Y
	if relY < innerPad {
		relY = innerPad
	}
	if maxY := sz.Height - lineH - innerPad; maxY > innerPad && relY > maxY {
		relY = maxY
	}

	sc := e.win.Canvas().Scale()
	if sc <= 0 {
		sc = 1
	}
	pxX := int32(math.Ceil(float64((absPos.X + relX) * sc)))
	pxY := int32(math.Ceil(float64((absPos.Y + relY) * sc)))
	pxLineH := int32(math.Ceil(float64(lineH * sc)))
	pxFont := int32(math.Ceil(float64(textSize * sc)))

	nw.RunNative(func(ctx any) {
		if wc, ok := ctx.(driver.WindowsWindowContext); ok && wc.HWND != 0 {
			platform.UpdateIMECaret(wc.HWND, pxX, pxY, pxLineH, pxFont)
		}
	})
}
