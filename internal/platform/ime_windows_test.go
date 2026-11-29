package platform

import (
	"reflect"
	"testing"
	"unicode/utf16"
	"unsafe"
)

func TestWin32IMEStructSizes(t *testing.T) {
	if got := unsafe.Sizeof(compositionForm{}); got != 28 {
		t.Fatalf("compositionForm size = %d, want 28", got)
	}
	if got := unsafe.Sizeof(candidateForm{}); got != 32 {
		t.Fatalf("candidateForm size = %d, want 32", got)
	}
	if got := unsafe.Sizeof(logFontW{}); got != 92 {
		t.Fatalf("logFontW size = %d, want 92", got)
	}
	if got := unsafe.Sizeof(openFileNameW{}); got != 152 {
		t.Fatalf("openFileNameW size = %d, want 152", got)
	}
}

func TestParseMultiSelectUTF16(t *testing.T) {
	single := utf16.Encode([]rune("C:\\Temp\\report.pdf\x00\x00"))
	if got := parseMultiSelectUTF16(single); !reflect.DeepEqual(got, []string{`C:\Temp\report.pdf`}) {
		t.Fatalf("single parse = %#v", got)
	}
	multi := utf16.Encode([]rune("C:\\Temp\\docs\x00a.pdf\x00测试.png\x00\x00"))
	want := []string{`C:\Temp\docs\a.pdf`, `C:\Temp\docs\测试.png`}
	if got := parseMultiSelectUTF16(multi); !reflect.DeepEqual(got, want) {
		t.Fatalf("multi parse = %#v, want %#v", got, want)
	}
}
