//go:build windows && nrptprototype && (amd64 || arm64)

package routing

import (
	"encoding/json"
	"errors"
	"github.com/go-ole/go-ole"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const labOwner = "ba2b0d7b6dcf48389026db566abfcf52"

func TestNRPTGuardRequired(t *testing.T) {
	if ApplyWindowsNRPT(0) == nil || closeNRPT("") != nil {
		t.Fatal("guard enforcement")
	}
}
func TestNRPTMachineJournal(t *testing.T) {
	d, e := windows.GetSystemDirectory()
	p, err := nrptPath()
	if e != nil || err != nil || p != filepath.Join(d, "config", "systemprofile", "AppData", "Local", "DobbyVPN-NRPT-v1.json") {
		t.Fatal("wrong journal location")
	}
}
func TestNRPTOwnership(t *testing.T) {
	j := nrptJournal{1, labOwner, []string{"192.0.2.53"}, "one"}
	r := nrptRule{"one", j.tag(), j.tag(), []string{"."}, j.Servers, 2, "Disable", false}
	if !j.valid() || !j.owns(r) {
		t.Fatal("expected owned rule")
	}
	for _, edit := range []func(*nrptRule){func(a *nrptRule) { a.extra = true }, func(a *nrptRule) { a.tag = "" }, func(a *nrptRule) { a.servers = nil }, func(a *nrptRule) { a.id = "two" }, func(a *nrptRule) { a.comment = "" }, func(a *nrptRule) { a.names = []string{".other.invalid"} }} {
		x := r
		edit(&x)
		if j.owns(x) {
			t.Fatal("modified rule accepted")
		}
	}
}
func requireLab(t *testing.T) string {
	t.Helper()
	if os.Getenv("DOBBY_NRPT_LAB") != "offline" || os.Getenv("COMPUTERNAME") != "DOBBYTEST" {
		t.Skip("offline guest only")
	}
	domain, e := nrptDomain()
	if e != nil || domain {
		t.Fatal("domain machine")
	}
	p, e := nrptPath()
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func TestNRPTGuest(t *testing.T) {
	p := requireLab(t)
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	empty := func() error {
		return withNRPT(t.Context(), func(c nrptClient) error {
			for _, args := range []map[string]any{nil, {"Effective": true}} {
				r, e := c.invoke("Get", args)
				if e != nil {
					return e
				}
				if len(r) != 0 {
					return errConflict
				}
			}
			if _, e := os.Stat(p); !os.IsNotExist(e) {
				return errConflict
			}
			return nil
		})
	}
	check(empty())
	servers := []string{"192.0.2.53", "192.0.2.54"}
	apply := func() error { return runNRPT("apply", labOwner, servers) }
	check(withNRPT(t.Context(), func(c nrptClient) error {
		rs, e := c.invoke("Add", map[string]any{"Namespace": []string{".lab.invalid"}, "NameServers": []string{"192.0.2.55"}, "Comment": "DobbyVPN-vendor", "PassThru": true})
		if e != nil {
			return e
		}
		if len(rs) != 1 || rs[0].id == "" || rs[0].comment != "DobbyVPN-vendor" {
			return errConflict
		}
		defer func() {
			if _, e := c.invoke("Remove", map[string]any{"Name": rs[0].id, "Force": true}); e != nil {
				t.Error(e)
			}
		}()
		stale := nrptJournal{Version: 1, Owner: labOwner, Servers: []string{"192.0.2.55"}, ID: rs[0].id}
		if !errors.Is(c.remove(p, stale), errConflict) {
			return errors.New("accepted changed rule with matching ID")
		}
		if e = apply(); e != nil {
			return e
		}
		if e = recoverNRPT(true); e != nil {
			return e
		}
		if e = ReleaseWindowsNRPT(); e != nil {
			return e
		}
		left, e := c.effective()
		if e != nil {
			return e
		}
		if len(left) != 1 || len(left[0].names) != 1 || left[0].names[0] != ".lab.invalid" {
			return errConflict
		}
		return nil
	}))
	check(empty())
	t.Cleanup(func() {
		if e := closeNRPT(labOwner); e != nil {
			t.Error(e)
		}
	})
	check(apply())
	if !errors.Is(closeNRPT(strings.Repeat("a", 32)), errConflict) {
		t.Fatal("stale generation")
	}
	if !errors.Is((&WindowsServiceProtection{}).SetEnabled(t.Context(), false), errUnprotected) || !errors.Is(recoverNRPT(false), errUnprotected) {
		t.Fatal("missing WFP")
	}
	b, e := os.ReadFile(p)
	check(e)
	var j nrptJournal
	check(json.Unmarshal(b, &j))
	check(os.Rename(p, p+".test-backup"))
	lost := recoverNRPT(true)
	check(os.Rename(p+".test-backup", p))
	if !errors.Is(lost, errOrphan) {
		t.Fatal("orphan not detected", lost)
	}
	check(recoverNRPT(true))
	check(empty())
	check(apply())
	j.ID = ""
	check(j.save(p))
	check(recoverNRPT(true))
	check(recoverNRPT(true))
	check(apply())
	check(ReleaseWindowsNRPT())
	check(empty())
}

// These are separate invocations in the VM so no in-process cleanup can help.
func TestLabCrash(t *testing.T) {
	requireLab(t)
	if os.Getenv("DOBBY_NRPT_CRASH") != "seed" {
		t.Skip("requires explicit crash experiment")
	}
	if err := runNRPT("apply", labOwner, []string{"192.0.2.53", "192.0.2.54"}); err != nil {
		t.Fatal(err)
	}
	os.Exit(52)
}
func TestLabRestart(t *testing.T) {
	path := requireLab(t)
	if os.Getenv("DOBBY_NRPT_CRASH") != "recover" {
		t.Skip("requires explicit restart experiment")
	}
	b, e := os.ReadFile(path)
	var j nrptJournal
	if e != nil || json.Unmarshal(b, &j) != nil || j.Owner != labOwner || j.ID == "" {
		t.Fatal("missing test journal")
	}
	if err := withNRPT(t.Context(), func(c nrptClient) error {
		p, e := c.effective()
		if e != nil {
			return e
		}
		if len(p) != 1 || !j.matches(p[0]) {
			return errConflict
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseWindowsNRPT(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("journal was not cleared")
	}
}

func TestNRPTReconnectGuest(t *testing.T) {
	path := requireLab(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expected clean lab")
	}
	check(withNRPT(t.Context(), func(c nrptClient) error {
		for _, opts := range []map[string]any{nil, {"Effective": true}} {
			rows, err := c.invoke("Get", opts)
			if err != nil {
				return err
			}
			if len(rows) != 0 {
				return errConflict
			}
		}
		return nil
	}))
	next := strings.Repeat("c", 32)
	for _, id := range []string{labOwner, next} {
		t.Cleanup(func() {
			if err := closeNRPT(id); err != nil && !errors.Is(err, errConflict) {
				t.Error(err)
			}
		})
	}
	servers := []string{"192.0.2.53"}
	check(runNRPT("apply", labOwner, servers))
	if !errors.Is(runNRPT("apply", next, servers), errConflict) {
		t.Fatal("overlapping owner accepted")
	}
	check(closeNRPT(labOwner))
	check(runNRPT("apply", next, servers))
	if !errors.Is(closeNRPT(labOwner), errConflict) {
		t.Fatal("stale close accepted")
	}
	b, err := os.ReadFile(path)
	check(err)
	var j nrptJournal
	check(json.Unmarshal(b, &j))
	if !j.valid() || j.Owner != next || j.ID == "" {
		t.Fatal("lost new owner")
	}
	check(withNRPT(t.Context(), func(c nrptClient) error {
		r, err := c.invoke("Get", nil)
		if err != nil {
			return err
		}
		if len(r) != 1 || !j.owns(r[0]) {
			return errConflict
		}
		p, err := c.effective()
		if err != nil {
			return err
		}
		if len(p) != 1 || !j.matches(p[0]) {
			return errUnprotected
		}
		return nil
	}))
	check(closeNRPT(next))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("journal remains")
	}
}

func TestNRPTForeignPrefix(t *testing.T) {
	for _, name := range []string{"DobbyVPN-vendor", "DobbyVPN-v1-", "DobbyVPN-v1-" + strings.Repeat("x", 32), "DobbyVPN-v1-" + labOwner + " suffix"} {
		if isDobby(nrptRule{comment: name}) || isDobby(nrptRule{tag: name}) {
			t.Fatal("foreign rule classified as owned")
		}
	}
	tag := (nrptJournal{Owner: labOwner}).tag()
	if !isDobby(nrptRule{comment: tag}) || !isDobby(nrptRule{tag: strings.ToUpper(tag)}) {
		t.Fatal("missed orphan")
	}
}

func TestNRPTNullWMI(t *testing.T) {
	empty := &ole.VARIANT{VT: ole.VT_DISPATCH}
	if r, err := nrptOutput("Get", empty); err != nil || len(r) != 0 {
		t.Fatal("empty policy", err)
	}
	if _, err := nrptOutput("Add", empty); !errors.Is(err, badWMI) {
		t.Fatal("missing Add output")
	}

	for _, m := range []string{"Get", "Add", "Remove"} {
		for _, o := range []*ole.VARIANT{nil, {}} {
			if _, err := nrptOutput(m, o); !errors.Is(err, badWMI) {
				t.Fatal("missing WMI result accepted", m)
			}
		}
	}
}

func TestNRPTNestedMTA(t *testing.T) {
	requireLab(t)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED)
	var hr *ole.OleError
	if err != nil && (!errors.As(err, &hr) || hr.Code() != 1) {
		t.Fatal(err)
	}
	defer ole.CoUninitialize()
	called := false
	err = withNRPT(t.Context(), func(c nrptClient) error { called = true; _, e := c.invoke("Get", nil); return e })
	if err != nil || !called {
		t.Fatal("nested COM client", err)
	}
}

// Requires the previous lab build's synthetic crash fixture, not a live service.
func TestNRPTStopAfterLockedRecovery(t *testing.T) {
	path := requireLab(t)
	if os.Getenv("DOBBY_NRPT_CRASH") != "locked-recovery" {
		t.Skip("requires isolated crash fixture")
	}
	b, e := os.ReadFile(path)
	var j nrptJournal
	if e != nil || json.Unmarshal(b, &j) != nil || j.Owner != labOwner || j.ID == "" || !j.valid() {
		t.Fatal("wrong fixture")
	}
	guard := ServiceWindowsProtection
	ctx := t.Context()
	func() {
		name, err := windows.UTF16PtrFromString(path + ".lock")
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		owned, err := guard.Recover(ctx)
		if !owned || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Fatal("expected blocked startup", owned, err)
		}
		if err = guard.SetEnabled(ctx, false); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Fatal("premature release", err)
		}
		if _, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}()
	if e = guard.SetEnabled(ctx, false); e != nil {
		t.Fatal("retry Stop", e)
	}
	if _, e = os.Stat(path); !os.IsNotExist(e) {
		t.Fatal("journal remains")
	}
	if owned, err := guard.Recover(ctx); err != nil || owned {
		t.Fatal("not clean", owned, err)
	}
}
