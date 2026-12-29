//go:build nrptprototype

package sessionapi

import (
	"context"
	"errors"
	"testing"
)

type failedStartupGuard struct {
	err      error
	releases int
}

func (*failedStartupGuard) Recover(context.Context) (bool, error) { panic("unexpected Recover") }
func (*failedStartupGuard) PrepareRestore(context.Context) error  { panic("unexpected restore") }
func (g *failedStartupGuard) SetEnabled(_ context.Context, b bool) error {
	if b {
		panic("unexpected activation")
	}
	g.releases++
	return g.err
}
func TestNRPTStartupCleanup(t *testing.T) {
	for _, retained := range []bool{false, true} {
		g := &failedStartupGuard{err: errors.New("unresolved policy")}
		m := NewManager(ManagerOptions{Protection: g, StartupFailure: g.err, RetainedProtection: retained, StartupCleanupPending: true})
		ctx := t.Context()
		id := m.session.id
		restore := m.PrepareRestoreAtServiceStart()
		verify := func() {
			s, e := m.Snapshot(ctx, id)
			if e != nil || s.Generation == 0 || s.PrimaryAction != "STOP" {
				t.Fatal("missing Stop", s.PrimaryAction, e)
			}
			if _, e = m.Restore(ctx, true); CodeOf(e) != FailureCleanup {
				t.Fatal("direct Restore", e)
			}
			if _, e = m.Start(ctx, id, s.Sequence, StartTarget{}); CodeOf(e) != FailureCleanup {
				t.Fatal("Start", e)
			}
			if _, e = m.Configure(ctx, id, s.Sequence, nil); CodeOf(e) != FailureCleanup {
				t.Fatal("Configure", e)
			}
		}
		verify()
		if _, e := m.Stop(ctx, id, 1); !errors.Is(e, g.err) {
			t.Fatal(e)
		}
		verify()
		g.err = nil
		if _, e := m.Stop(ctx, id, 1); e != nil {
			t.Fatal(e)
		}
		if e := restore(ctx); CodeOf(e) != FailureCleanup {
			t.Fatal("stale restore", e)
		}
		s, e := m.Snapshot(ctx, id)
		if e != nil || s.PrimaryAction != "START" || g.releases != 2 {
			t.Fatal(s.PrimaryAction, e, g.releases)
		}
	}
}
