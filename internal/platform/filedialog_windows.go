package platform

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

const (
	ofnHideReadOnly     = 0x00000004
	ofnNoChangeDir      = 0x00000008
	ofnAllowMultiSelect = 0x00000200
	ofnPathMustExist    = 0x00000800
	ofnFileMustExist    = 0x00001000
	ofnExplorer         = 0x00080000

	coinitApartmentThreaded = 0x2
)

type openFileNameW struct {
	lStructSize       uint32
	hwndOwner         uintptr
	hInstance         uintptr
	lpstrFilter       *uint16
	lpstrCustomFilter *uint16
	nMaxCustFilter    uint32
	nFilterIndex      uint32
	lpstrFile         *uint16
	nMaxFile          uint32
	lpstrFileTitle    *uint16
	nMaxFileTitle     uint32
	lpstrInitialDir   *uint16
	lpstrTitle        *uint16
	flags             uint32
	nFileOffset       uint16
	nFileExtension    uint16
	lpstrDefExt       *uint16
	lCustData         uintptr
	lpfnHook          uintptr
	lpTemplateName    *uint16
	pvReserved        unsafe.Pointer
	dwReserved        uint32
	flagsEx           uint32
}

var (
	comdlg32                 = syscall.NewLazyDLL("comdlg32.dll")
	ole32                    = syscall.NewLazyDLL("ole32.dll")
	procGetOpenFileNameW     = comdlg32.NewProc("GetOpenFileNameW")
	procCommDlgExtendedError = comdlg32.NewProc("CommDlgExtendedError")
	procCoInitializeEx       = ole32.NewProc("CoInitializeEx")
	procCoUninitialize       = ole32.NewProc("CoUninitialize")

	fileDialogActive atomic.Bool
)

// buildDoubleNullFilter encodes label/pattern pairs into a Win32 double-NUL UTF-16 filter buffer.
func buildDoubleNullFilter(pairs []string) []uint16 {
	var raw strings.Builder
	for _, s := range pairs {
		raw.WriteString(s)
		raw.WriteByte(0)
	}
	raw.WriteByte(0)
	return utf16.Encode([]rune(raw.String()))
}

// parseMultiSelectUTF16 parses a GetOpenFileNameW OFN_EXPLORER buffer:
//   - single file:  "C:\dir\a.txt\0\0"
//   - multi file:   "C:\dir\0a.txt\0b.pdf\0\0"
func parseMultiSelectUTF16(buf []uint16) []string {
	var parts []string
	start := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] == 0 {
			if i == start {
				break
			}
			parts = append(parts, syscall.UTF16ToString(buf[start:i]))
			start = i + 1
		}
	}
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 {
		return []string{filepath.Clean(parts[0])}
	}
	dir := parts[0]
	out := make([]string, 0, len(parts)-1)
	for _, name := range parts[1:] {
		if strings.TrimSpace(name) == "" {
			continue
		}
		out = append(out, filepath.Clean(filepath.Join(dir, name)))
	}
	return out
}

// PickOpenFiles opens the native Windows Explorer file picker (supporting sort by date, search,
// thumbnails, and optional Ctrl/Shift multi-select). Returns (nil, nil) if the user cancels.
func PickOpenFiles(title string, filterPairs []string, multi bool) ([]string, error) {
	if !fileDialogActive.CompareAndSwap(false, true) {
		return nil, nil
	}
	defer fileDialogActive.Store(false)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if hr == 0 || hr == 1 { // S_OK or S_FALSE
		defer procCoUninitialize.Call()
	}

	buf := make([]uint16, 65536)
	var titlePtr *uint16
	if strings.TrimSpace(title) != "" {
		if p, err := syscall.UTF16PtrFromString(title); err == nil {
			titlePtr = p
		}
	}
	if len(filterPairs) < 2 {
		filterPairs = []string{
			"所有文件 (*.*)", "*.*",
			"常见图片与文档", "*.png;*.jpg;*.jpeg;*.webp;*.gif;*.pdf;*.docx;*.doc;*.xlsx;*.xls;*.csv;*.txt;*.md;*.json;*.zip",
		}
	}
	filterBuf := buildDoubleNullFilter(filterPairs)

	flags := uint32(ofnExplorer | ofnFileMustExist | ofnPathMustExist | ofnHideReadOnly | ofnNoChangeDir)
	if multi {
		flags |= ofnAllowMultiSelect
	}

	ofn := openFileNameW{
		lStructSize:  uint32(unsafe.Sizeof(openFileNameW{})),
		lpstrFilter:  &filterBuf[0],
		nFilterIndex: 1,
		lpstrFile:    &buf[0],
		nMaxFile:     uint32(len(buf)),
		lpstrTitle:   titlePtr,
		flags:        flags,
	}

	ret, _, _ := procGetOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
	if ret == 0 {
		extErr, _, _ := procCommDlgExtendedError.Call()
		if extErr == 0 {
			return nil, nil // user canceled
		}
		return nil, fmt.Errorf("Windows 文件选择器返回错误码 0x%x", extErr)
	}
	return parseMultiSelectUTF16(buf), nil
}
