//go:build windows && nrptprototype && (amd64 || arm64)

package routing

import (
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNRPTMachineJournal(t *testing.T) {
	// MSI can run as SYSTEM with a user-scoped LocalApplicationData.
	if strings.Contains(nrptScript, "GetFolderPath('LocalApplicationData')") ||
		!strings.Contains(nrptScript, `Join-Path ([Environment]::SystemDirectory) 'config\systemprofile\AppData\Local'`) {
		t.Fatal("NRPT recovery must use the machine journal in both service and MSI")
	}
}

func TestNRPTGuardRequired(t *testing.T) {
	if ApplyWindowsNRPT(0) == nil {
		t.Fatal("accepted missing guard")
	}
	if err := closeNRPT(""); err != nil {
		t.Fatal(err)
	}
}

// Opt in only on the dedicated offline, disposable guest. No real resolver
// traffic, WFP manipulation, service registration or physical adapter changes.
func TestNRPTGuest(t *testing.T) {
	if os.Getenv("DOBBY_NRPT_LAB") != "offline" || os.Getenv("COMPUTERNAME") != "DOBBYTEST" {
		t.Skip("requires isolated test VM")
	}
	const owner = "ba2b0d7b6dcf48389026db566abfcf52"
	servers := []string{"192.0.2.53", "192.0.2.54"}
	check := func(stage string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		t.Log(stage)
	}
	dir, err := windows.GetSystemDirectory()
	check("system directory", err)
	fixture := func(code string) error {
		cmd := exec.Command(filepath.Join(dir, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-Command",
			`$ErrorActionPreference='Stop'; $path=Join-Path ([Environment]::SystemDirectory) 'config\systemprofile\AppData\Local\DobbyVPN-NRPT-v1.json'; `+code)
		return cmd.Run()
	}
	check("empty guest", fixture(`if((Test-Path $path) -or @(Get-DnsClientNrptRule).Count -or @(Get-DnsClientNrptPolicy -Effective).Count){exit 7}`))
	check("baseline", recoverNRPT(false))
	t.Run("foreign policy", func(t *testing.T) {
		if err := fixture(`Add-DnsClientNrptRule -Namespace '.lab.invalid' -NameServers '192.0.2.55' -Comment 'test-527-foreign-ba2b0d7b6dcf'`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := fixture(`$r=@(Get-DnsClientNrptRule|Where-Object {$_.Comment -eq 'test-527-foreign-ba2b0d7b6dcf' -and $_.Namespace -contains '.lab.invalid' -and $_.NameServers -contains '192.0.2.55'});if($r.Count -ne 1){exit 8};Remove-DnsClientNrptRule -Name $r[0].Name -Force`); err != nil {
				t.Error(err)
			}
		})
		if err := runNRPT("apply", owner, servers); err != nil {
			t.Fatal(err)
		}
		if err := fixture(`if((Test-Path $path) -or @(Get-DnsClientNrptRule).Count -ne 1 -or (Get-DnsClientNrptPolicy -Effective).Namespace -notcontains '.lab.invalid'){exit 9}`); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(func() {
		if err := closeNRPT(owner); err != nil {
			t.Error(err)
		}
	})
	check("apply", runNRPT("apply", owner, servers))
	if err := closeNRPT(strings.Repeat("a", 32)); err == nil {
		t.Fatal("stale generation accepted")
	}
	if err := (&WindowsServiceProtection{}).SetEnabled(t.Context(), false); err == nil || !strings.Contains(err.Error(), "exit status 26") {
		t.Fatalf("detached release not blocked: %v", err)
	}
	if err := recoverNRPT(false); err == nil {
		t.Fatal("pending policy without WFP accepted")
	}
	t.Run("lost journal", func(t *testing.T) {
		if err := fixture(`[IO.File]::Move($path,"$path.test-backup")`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := fixture(`[IO.File]::Move("$path.test-backup",$path)`); err != nil {
				t.Error(err)
			}
		})
		if err := recoverNRPT(true); err == nil || !strings.Contains(err.Error(), "exit status 21") {
			t.Fatalf("missing journal: %v", err)
		}
	})
	check("restart with retained protection", recoverNRPT(true))
	check("crash fixture", runNRPT("apply", owner, servers))
	check("simulate missing ID", fixture(`$j=[IO.File]::ReadAllText($path)|ConvertFrom-Json;$j.id='';[IO.File]::WriteAllText($path,($j|ConvertTo-Json -Compress))`))
	check("recover before ID write", recoverNRPT(true))
	check("repeat recovery", recoverNRPT(true))
	check("apply again", runNRPT("apply", owner, servers))
	check("installer cleanup", ReleaseWindowsNRPT())
	check("clean", recoverNRPT(false))
}
