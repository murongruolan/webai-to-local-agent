package platform

import (
	"sync"
	"syscall"
	"unsafe"
)

const (
	wmNCDestroy           = 0x0082
	wmImeStartComposition = 0x010D
	wmImeComposition      = 0x010F
	wmImeNotify           = 0x0282
	wmAppUpdateIME        = 0x8041

	imnChangeCandidate = 0x0003
	imnOpenCandidate   = 0x0005

	cfsPoint        = 0x0002
	cfsCandidatePos = 0x0040
	cfsExclude      = 0x0080
)

type winPoint struct {
	X int32
	Y int32
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type compositionForm struct {
	dwStyle      uint32
	ptCurrentPos winPoint
	rcArea       winRect
}

type candidateForm struct {
	dwIndex      uint32
	dwStyle      uint32
	ptCurrentPos winPoint
	rcArea       winRect
}

type logFontW struct {
	lfHeight         int32
	lfWidth          int32
	lfEscapement     int32
	lfOrientation    int32
	lfWeight         int32
	lfItalic         uint8
	lfUnderline      uint8
	lfStrikeOut      uint8
	lfCharSet        uint8
	lfOutPrecision   uint8
	lfClipPrecision  uint8
	lfQuality        uint8
	lfPitchAndFamily uint8
	lfFaceName       [32]uint16
}

type imeCaretState struct {
	x          int32
	y          int32
	lineHeight int32
	fontSize   int32
	valid      bool
}

var (
	imeUser32              = syscall.NewLazyDLL("user32.dll")
	imeImm32               = syscall.NewLazyDLL("imm32.dll")
	procSetWindowLongPtrW  = imeUser32.NewProc("SetWindowLongPtrW")
	procCallWindowProcW    = imeUser32.NewProc("CallWindowProcW")
	procPostMessageW       = imeUser32.NewProc("PostMessageW")
	procImmGetContext      = imeImm32.NewProc("ImmGetContext")
	procImmReleaseContext  = imeImm32.NewProc("ImmReleaseContext")
	procImmSetCompWindow   = imeImm32.NewProc("ImmSetCompositionWindow")
	procImmSetCandWindow   = imeImm32.NewProc("ImmSetCandidateWindow")
	procImmSetCompFontW    = imeImm32.NewProc("ImmSetCompositionFontW")

	imeMu        sync.Mutex
	imeOrigProcs = make(map[uintptr]uintptr)
	imeStates    = make(map[uintptr]imeCaretState)
	imeHookPtr   = syscall.NewCallback(imeWndProc)
)

// UpdateIMECaret caches the active Entry caret position (in Win32 client pixels)
// and ensures the window's IME composition/candidate windows follow it.
func UpdateIMECaret(hwnd uintptr, x, y, lineHeight, fontSize int32) {
	if hwnd == 0 {
		return
	}
	if lineHeight <= 0 {
		lineHeight = 18
	}
	if fontSize <= 0 {
		fontSize = 14
	}

	imeMu.Lock()
	imeStates[hwnd] = imeCaretState{
		x:          x,
		y:          y,
		lineHeight: lineHeight,
		fontSize:   fontSize,
		valid:      true,
	}
	_, hooked := imeOrigProcs[hwnd]
	if !hooked {
		gwlp := int32(-4) // GWLP_WNDPROC
		prev, _, _ := procSetWindowLongPtrW.Call(hwnd, uintptr(gwlp), imeHookPtr)
		if prev != 0 {
			imeOrigProcs[hwnd] = prev
		}
	}
	imeMu.Unlock()

	_, _, _ = procPostMessageW.Call(hwnd, wmAppUpdateIME, 0, 0)
}

func imeWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmAppUpdateIME:
		applyIMECaret(hwnd)
		return 0
	case wmImeStartComposition, wmImeComposition:
		applyIMECaret(hwnd)
	case wmImeNotify:
		if wParam == imnChangeCandidate || wParam == imnOpenCandidate {
			applyIMECaret(hwnd)
		}
	}

	imeMu.Lock()
	orig := imeOrigProcs[hwnd]
	if msg == wmNCDestroy {
		delete(imeOrigProcs, hwnd)
		delete(imeStates, hwnd)
	}
	imeMu.Unlock()

	if orig == 0 {
		return 0
	}
	ret, _, _ := procCallWindowProcW.Call(orig, hwnd, msg, wParam, lParam)
	return ret
}

func applyIMECaret(hwnd uintptr) {
	imeMu.Lock()
	st := imeStates[hwnd]
	imeMu.Unlock()
	if !st.valid || hwnd == 0 {
		return
	}

	himc, _, _ := procImmGetContext.Call(hwnd)
	if himc == 0 {
		return
	}
	defer procImmReleaseContext.Call(hwnd, himc)

	cf := compositionForm{
		dwStyle:      cfsPoint,
		ptCurrentPos: winPoint{X: st.x, Y: st.y},
	}
	_, _, _ = procImmSetCompWindow.Call(himc, uintptr(unsafe.Pointer(&cf)))

	candExcl := candidateForm{
		dwIndex:      0,
		dwStyle:      cfsExclude,
		ptCurrentPos: winPoint{X: st.x, Y: st.y + st.lineHeight + 2},
		rcArea: winRect{
			Left:   st.x,
			Top:    st.y,
			Right:  st.x + 2,
			Bottom: st.y + st.lineHeight + 4,
		},
	}
	_, _, _ = procImmSetCandWindow.Call(himc, uintptr(unsafe.Pointer(&candExcl)))

	lf := logFontW{
		lfHeight:  -st.fontSize,
		lfWeight:  400,
		lfCharSet: 1, // DEFAULT_CHARSET
		lfQuality: 5, // CLEARTYPE_QUALITY
	}
	if u16, err := syscall.UTF16FromString("Microsoft YaHei UI"); err == nil {
		copy(lf.lfFaceName[:], u16)
	}
	_, _, _ = procImmSetCompFontW.Call(himc, uintptr(unsafe.Pointer(&lf)))
}
