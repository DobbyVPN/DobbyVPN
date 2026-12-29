//go:build windows && !nrptprototype

package routing

const WindowsNRPTPrototype = false

func ApplyWindowsNRPT(uint64) error { return nil }
func ReleaseWindowsNRPT() error     { return nil }
func closeNRPT(string) error        { return nil }
func recoverNRPT(bool) error        { return nil }

func (p *WindowsServiceProtection) PrepareNormalMode() error { return nil }
func (p *WindowsServiceProtection) checkNormalMode() error   { return nil }
