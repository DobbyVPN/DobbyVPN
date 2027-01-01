//go:build windows && (amd64 || arm64)

package routing

import (
	"context"
	"core/common"
	"core/log"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const WindowsNRPTSupported = true

var (
	errOrphan      = errors.New("NRPT rule without journal")
	errUnprotected = errors.New("NRPT recovery requires retained WFP protection")
	errConflict    = errors.New("NRPT ownership conflict")
)

type nrptJournal struct {
	Version int      `json:"version"`
	Owner   string   `json:"owner"`
	Servers []string `json:"servers"`
	ID      string   `json:"id"`
}

func (j nrptJournal) valid() bool {
	if j.Version != 1 || len(j.Owner) != 32 || len(j.Servers) == 0 {
		return false
	}
	if _, err := hex.DecodeString(j.Owner); err != nil || strings.ToLower(j.Owner) != j.Owner {
		return false
	}
	for _, s := range j.Servers {
		ip, e := netip.ParseAddr(s)
		if e != nil || !ip.Is4() {
			return false
		}
	}
	return true
}
func (j nrptJournal) tag() string { return "DobbyVPN-v1-" + j.Owner }
func (j nrptJournal) matches(r nrptRule) bool {
	return len(r.names) == 1 && r.names[0] == "." && slices.Equal(r.servers, j.Servers)
}
func (j nrptJournal) owns(r nrptRule) bool {
	return r.id != "" && (j.ID == "" || strings.EqualFold(j.ID, r.id)) && r.tag == j.tag() && r.comment == j.tag() && j.matches(r) && r.version == 2 && r.encoding == "Disable" && !r.extra
}
func isDobby(r nrptRule) bool {
	for _, s := range []string{r.tag, r.comment} {
		// A foreign display name or comment can start with the product name.
		// Treat either intact generation tag as an orphan, never as deletion authority.
		owner, tagged := strings.CutPrefix(strings.ToLower(s), "dobbyvpn-v1-")
		if !tagged || len(owner) != 32 {
			continue
		}
		if _, err := hex.DecodeString(owner); err == nil {
			return true
		}
	}
	return false
}
func nrptPath() (string, error) {
	dir, e := windows.GetSystemDirectory()
	if e != nil {
		return "", e
	}
	return filepath.Join(dir, "config", "systemprofile", "AppData", "Local", "DobbyVPN-NRPT-v1.json"), nil
}
func (j nrptJournal) save(path string) error {
	f, e := os.CreateTemp(filepath.Dir(path), "nrpt-*.tmp")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(j)
	if e == nil {
		e = f.Sync()
	}
	if e = errors.Join(e, f.Close()); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
func nrptDomain() (bool, error) {
	var name *uint16
	var kind uint32
	if err := windows.NetGetJoinInformation(nil, &name, &kind); err != nil {
		return false, err
	}
	if name != nil {
		defer windows.NetApiBufferFree((*byte)(unsafe.Pointer(name)))
	}
	return kind != windows.NetSetupWorkgroupName && kind != windows.NetSetupUnjoined, nil
}

// A timed-out provider call retains the exclusive file handle until it returns.
// Its caller cannot release WFP or start a competing recovery in the interim.
func runNRPT(action, owner string, servers []string) error {
	user, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return e
	}
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return errors.New("NRPT requires SYSTEM")
	}
	path, e := nrptPath()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- lockedNRPT(ctx, path, action, owner, servers)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case e := <-done:
		if e != nil {
			return fmt.Errorf("NRPT %s: %w", action, e)
		}
		return nil
	}
}
func lockedNRPT(ctx context.Context, path, action, owner string, servers []string) error {
	p, e := windows.UTF16PtrFromString(path + ".lock")
	if e != nil {
		return e
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(h)
	return withNRPT(ctx, func(c nrptClient) error {
		data, e := os.ReadFile(path)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if e == nil {
			if action == "apply" {
				return errConflict
			}
			if action == "check" {
				return errUnprotected
			}
			var j nrptJournal
			if json.Unmarshal(data, &j) != nil || !j.valid() {
				return errConflict
			}
			if action == "close" && j.Owner != owner {
				return errConflict
			}
			if action != "close" && action != "recover" && action != "uninstall" {
				return errConflict
			}
			return c.remove(path, j)
		}
		rows, e := c.invoke("Get", nil)
		if e != nil {
			return e
		}
		if slices.ContainsFunc(rows, isDobby) {
			return errOrphan
		}
		if action != "apply" {
			return nil
		}
		j := nrptJournal{Version: 1, Owner: owner, Servers: servers}
		if !j.valid() {
			return errConflict
		}
		domain, e := nrptDomain()
		if e != nil {
			return e
		}
		if domain {
			log.Info(Category, "Windows NRPT skipped: domain joined", nil)
			return nil
		}
		if len(rows) > 0 {
			log.Info(Category, "Windows NRPT skipped: existing rules", nil)
			return nil
		}
		policy, e := c.effective()
		if e != nil {
			return e
		}
		if len(policy) > 0 {
			log.Info(Category, "Windows NRPT skipped: existing effective policy", nil)
			return nil
		}
		return c.apply(path, j)
	})
}
func (c nrptClient) effective() ([]nrptRule, error) {
	return c.invoke("Get", map[string]any{"Effective": true})
}

// Effective policies may belong to another administrator. Report only
// counts and comparisons, never names, server addresses or owner tags.
func (j nrptJournal) verifyEffective(policy []nrptRule) error {
	if len(policy) != 1 {
		return fmt.Errorf("NRPT policy not effective: rules=%d", len(policy))
	}
	r := policy[0]
	if j.matches(r) {
		return nil
	}
	sameOrder := slices.Equal(r.servers, j.Servers)
	sameSet := sameOrder
	if !sameSet && len(r.servers) == len(j.Servers) {
		actual, expected := slices.Clone(r.servers), slices.Clone(j.Servers)
		slices.Sort(actual)
		slices.Sort(expected)
		sameSet = slices.Equal(actual, expected)
	}
	return fmt.Errorf("NRPT policy not effective: rules=1 namespaces=%d root=%t servers=%d expected=%d same_servers=%t same_order=%t",
		len(r.names), len(r.names) == 1 && r.names[0] == ".", len(r.servers), len(j.Servers), sameSet, sameOrder)
}

func (c nrptClient) apply(path string, j nrptJournal) error {
	if e := j.save(path); e != nil {
		return e
	}
	started := time.Now()
	added, e := c.invoke("Add", map[string]any{"NameServers": j.Servers, "Namespace": []string{"."}, "DisplayName": j.tag(), "Comment": j.tag(), "PassThru": true})
	if e != nil {
		return e
	}
	if len(added) != 1 || !j.owns(added[0]) {
		return errConflict
	}
	addedAt := time.Now()
	j.ID = added[0].id
	if e = j.save(path); e != nil {
		return e
	}
	rows, e := c.invoke("Get", nil)
	if e != nil {
		return e
	}
	if len(rows) != 1 || !j.owns(rows[0]) {
		return errConflict
	}
	storedAt := time.Now()
	policy, e := c.effective()
	elapsed := time.Since(storedAt)
	if e != nil {
		return fmt.Errorf("NRPT effective read after verified local rule: %w", e)
	}
	timing := fmt.Sprintf("add_ms=%d store_check_ms=%d effective_read_ms=%d",
		addedAt.Sub(started).Milliseconds(), storedAt.Sub(addedAt).Milliseconds(), elapsed.Milliseconds())
	if err := j.verifyEffective(policy); err != nil {
		return fmt.Errorf("%w local_verified=true %s", err, timing)
	}
	log.Infof(Category, "Windows NRPT tunnel policy verified effective %s", timing)
	return nil
}

// A display name, comment, or DNS server list alone is never deletion authority.
func (j nrptJournal) removalID(rows []nrptRule) (string, error) {
	id := ""
	for _, r := range rows {
		if !isDobby(r) && (j.ID == "" || !strings.EqualFold(j.ID, r.id)) {
			continue
		}
		if id != "" || !j.owns(r) {
			return "", errConflict
		}
		id = r.id
	}
	return id, nil
}

func (j nrptJournal) confirmRemoval(id string, rows []nrptRule) error {
	current, err := j.removalID(rows)
	if err != nil || id == "" || !strings.EqualFold(id, current) {
		return errConflict
	}
	return nil
}

// Effective policy lacks the local rule ID. Accept a matching DNS policy only
// when a distinct local rule explains it and our original ID is known gone.
func (j nrptJournal) verifyReleased(left, policy []nrptRule) error {
	foreign := false
	for _, r := range left {
		if isDobby(r) || (j.ID != "" && strings.EqualFold(r.id, j.ID)) {
			return errConflict
		}
		if j.ID != "" && r.id != "" && j.matches(r) {
			foreign = true
		}
	}
	if !foreign && slices.ContainsFunc(policy, j.matches) {
		return errConflict
	}
	return nil
}

// Recover the ID from an interrupted Add before the first destructive call.
// A later crash or failed readback must leave the same identity for Stop.
func (j *nrptJournal) prepareRemoval(path string, rows []nrptRule) (string, error) {
	id, err := j.removalID(rows)
	if err != nil || id == "" || j.ID != "" {
		return id, err
	}
	next := *j
	next.ID = id
	if err := next.save(path); err != nil {
		return "", err
	}
	*j = next
	return id, nil
}

func (c nrptClient) remove(path string, j nrptJournal) error {
	rows, err := c.invoke("Get", nil)
	if err != nil {
		return err
	}
	id, err := j.prepareRemoval(path, rows)
	if err != nil {
		return err
	}
	if id != "" {
		// The provider accepts only Name, not a compare-and-delete predicate.
		// Re-read after preparing the COM arguments to minimize the race.
		check := func() error {
			current, e := c.invoke("Get", nil)
			if e != nil {
				return e
			}
			return j.confirmRemoval(id, current)
		}
		if _, e := c.invokeChecked("Remove", map[string]any{"Name": id, "Force": true}, check); e != nil {
			return e
		}
	}
	left, e := c.invoke("Get", nil)
	if e != nil {
		return e
	}
	policy, e := c.effective()
	if e != nil {
		return e
	}
	if e = j.verifyReleased(left, policy); e != nil {
		return e
	}
	return os.Remove(path)
}

func ApplyWindowsNRPT(luid uint64) error {
	p := ServiceWindowsProtection
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.active
	if g == nil || g.tunnelLUID != luid || luid == 0 || g.nrptOwner != "" {
		return errors.New("NRPT requires an active, fresh tunnel guard")
	}
	if p.normalMode {
		log.Info(Category, "Windows NRPT skipped: standalone mode", nil)
		return p.checkNormalMode()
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

// PrepareNormalMode is called only by the direct desktop entrypoint, before
// opening its control pipe. A service or MSI process never selects this mode.
func (p *WindowsServiceProtection) PrepareNormalMode() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != nil || p.restore != nil || p.retain || p.retryNRPT || p.normalMode {
		return errConflict
	}
	if err := checkStandaloneDNS(); err != nil {
		return err
	}
	p.normalMode = true
	return nil
}

func (p *WindowsServiceProtection) checkNormalMode() error {
	if !p.normalMode {
		return nil
	}
	return checkStandaloneDNS()
}

// Direct mode may observe installed policy but must never edit it or
// acquire the SYSTEM journal lock. An unreadable owner is not a clean host.
func checkStandaloneDNS() error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+wfpServiceName, registry.QUERY_VALUE)
	if err == nil {
		k.Close()
		return errConflict
	}
	if !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	path, err := nrptPath()
	if err != nil {
		return err
	}
	if _, err = os.Stat(path); err == nil {
		return errConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- withNRPT(ctx, func(c nrptClient) error {
			rows, e := c.invoke("Get", nil)
			if e != nil {
				return e
			}
			if slices.ContainsFunc(rows, isDobby) {
				return errOrphan
			}
			return nil
		})
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case e := <-done:
		return e
	}
}
