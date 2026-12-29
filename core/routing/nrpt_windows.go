//go:build windows && nrptprototype && (amd64 || arm64)

package routing

import (
	"context"
	"core/common"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const WindowsNRPTPrototype = true

//go:embed nrpt.ps1
var nrptScript string

// Only the installed LocalSystem service may change machine-wide DNS policy.
// No input from a profile, IPC client or log is evaluated as a command.
func runNRPT(action, owner string, servers []string) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	input, err := json.Marshal(map[string]any{"action": action, "owner": owner, "servers": servers})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", nrptScript)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stdin = strings.NewReader(string(input) + "\n")
	if err := cmd.Run(); err != nil {
		var status *exec.ExitError
		if action == "apply" && errors.As(err, &status) && status.ExitCode() == 20 && ctx.Err() == nil {
			return nil
		}
		return fmt.Errorf("NRPT %s: %w", action, errors.Join(err, ctx.Err()))
	}
	return nil
}

func ApplyWindowsNRPT(luid uint64) error {
	p := ServiceWindowsProtection
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.active
	if g == nil || g.tunnelLUID != luid || luid == 0 || g.nrptOwner != "" {
		return errors.New("NRPT requires an active, fresh tunnel guard")
	}
	servers := common.VPNDNSServers()
	for _, s := range servers {
		if addr, err := netip.ParseAddr(s); err != nil || !addr.Is4() {
			return errors.New("invalid tunnel DNS")
		}
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	// Keep the generation even on partial failure so Close can retry.
	g.nrptOwner = hex.EncodeToString(key[:])
	return runNRPT("apply", g.nrptOwner, servers)
}

func closeNRPT(owner string) error {
	if owner == "" {
		return nil
	}
	return runNRPT("close", owner, nil)
}

func recoverNRPT(protected bool) error {
	if !protected {
		return runNRPT("check", "", nil)
	}
	return runNRPT("recover", "", nil)
}

// The MSI release-protection action runs after StopServices, never on upgrade.
func ReleaseWindowsNRPT() error { return runNRPT("uninstall", "", nil) }
