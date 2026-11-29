package ui

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/test"
)

func TestIMEEntryEnterSendShiftNewlineAndEmoji(t *testing.T) {
	a := test.NewApp()
	defer a.Quit()
	w := test.NewWindow(nil)
	defer w.Close()

	sentCount := 0
	e := newIMEMultiLineEntry(w, func() {
		sentCount++
	})
	w.SetContent(e)
	w.Canvas().Focus(e)

	e.TypedRune('h')
	e.TypedRune('i')
	e.TypedRune('😀')
	if e.Text != "hi😀" {
		t.Fatalf("expected emoji preserved in Text, got %q", e.Text)
	}

	// Shift+Enter inserts newline without sending.
	e.KeyDown(&fyne.KeyEvent{Name: desktop.KeyShiftLeft})
	e.TypedKey(&fyne.KeyEvent{Name: fyne.KeyReturn})
	e.KeyUp(&fyne.KeyEvent{Name: desktop.KeyShiftLeft})
	if sentCount != 0 {
		t.Fatalf("Shift+Enter should not send, got sentCount=%d", sentCount)
	}
	if e.Text != "hi😀\n" {
		t.Fatalf("expected newline inserted after Shift+Enter, got %q", e.Text)
	}

	// Plain Enter triggers send.
	e.TypedKey(&fyne.KeyEvent{Name: fyne.KeyReturn})
	if sentCount != 1 {
		t.Fatalf("plain Enter should send once, got sentCount=%d", sentCount)
	}
}
