//go:build windows && !amd64 && !arm64

package routing

const WindowsNRPTSupported = false

func ApplyWindowsNRPT(uint64) error { return nil }
func ReleaseWindowsNRPT() error     { return nil }
func closeNRPT(string) error        { return nil }
func recoverNRPT(bool) error        { return nil }

func (p *WindowsServiceProtection) PrepareNormalMode() error { return nil }
func (p *WindowsServiceProtection) checkNormalMode() error   { return nil }
