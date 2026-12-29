//go:build windows && (amd64 || arm64)

package routing

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWFPResultDWORD(t *testing.T) {
	missing := uintptr(windows.FWP_E_PROVIDER_NOT_FOUND)
	for _, tc := range []struct{ raw, want uintptr }{
		{0, 0}, {0xabcdef0100000000, 0},
		{missing, missing}, {0xffffffff80320005, missing},
		{0xffffffff80320007, 0x80320007}, {5, 5},
	} {
		code, err := wfpResult("test", tc.raw)
		if code != tc.want || (err != nil) != (tc.want != 0) {
			t.Fatalf("raw=%#x: code=%#x, err=%v", tc.raw, code, err)
		}
	}
}
