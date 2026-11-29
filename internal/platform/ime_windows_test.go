package platform

import (
	"testing"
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
}
