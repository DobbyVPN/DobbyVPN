package platform_engine

import (
	"errors"
	"strings"
	"testing"
)

func TestWindowsPriorityRoundTrip(t *testing.T) {
	for _, initial := range []windowsMetric{{5, true}, {31, false}, {1, false}, {1, true}} {
		var p windowsPriority
		current, writes := initial, 0
		read := func() (windowsMetric, error) { return current, nil }
		write := func(m windowsMetric) error { current = m; writes++; return nil }
		if err := p.apply(read, write, func(windowsMetric) error { return nil }); err != nil || current != (windowsMetric{value: 1}) {
			t.Fatalf("apply %v: %v %v", initial, current, err)
		}
		if err := p.restore(read, write); err != nil || current != initial || p.pending {
			t.Fatalf("restore %v: %v %v", initial, current, err)
		}
		if err := p.restore(read, write); err != nil {
			t.Fatal(err)
		}
		expected := 2
		if initial == (windowsMetric{value: 1}) {
			expected = 0
		}
		if writes != expected {
			t.Fatalf("writes %d, want %d", writes, expected)
		}
	}
}

func TestWindowsPriorityPartialFailureAndRetry(t *testing.T) {
	var p windowsPriority
	failure := errors.New("partial failure")
	initial := windowsMetric{value: 8}
	current := initial
	read := func() (windowsMetric, error) { return current, nil }
	write := func(m windowsMetric) error { current = m; return failure }
	if !errors.Is(p.apply(read, write, func(windowsMetric) error { return nil }), failure) || !p.pending {
		t.Fatal("missing snapshot on failed apply")
	}
	if p.apply(read, write, func(windowsMetric) error { return nil }) == nil || p.previous != initial {
		t.Fatal("snapshot overwritten")
	}
	if !errors.Is(p.restore(read, write), failure) || !p.pending {
		t.Fatal("lost restoration retry")
	}
	if err := p.restore(read, func(m windowsMetric) error { current = m; return nil }); err != nil || p.pending || current != initial {
		t.Fatal("restore retry failed")
	}
}

func TestWindowsPriorityReadAndVerification(t *testing.T) {
	var p windowsPriority
	failRead := func() (windowsMetric, error) { return windowsMetric{}, errors.New("read") }
	ignore := func(windowsMetric) error { return nil }
	if p.apply(failRead, ignore, func(windowsMetric) error { return nil }) == nil || p.pending {
		t.Fatal("snapshot unavailable")
	}
	read := func() (windowsMetric, error) { return windowsMetric{5, true}, nil }
	if p.apply(read, ignore, func(windowsMetric) error { return nil }) == nil || !p.pending {
		t.Fatal("silent write failure")
	}
	if p.restore(failRead, ignore) == nil || !p.pending {
		t.Fatal("restore read failure")
	}
	// Ownership must be observed before the write. Verify the mode afterwards.
	restoreAs := func(after windowsMetric) error {
		current := windowsMetric{value: 1}
		return p.restore(func() (windowsMetric, error) { return current, nil },
			func(windowsMetric) error { current = after; return nil })
	}
	if restoreAs(windowsMetric{5, false}) == nil || !p.pending {
		t.Fatal("manual mode accepted after restoring automatic mode")
	}
	if err := restoreAs(windowsMetric{10, true}); err != nil {
		t.Fatalf("automatic recalculation: %v", err)
	}
}

func TestWindowsPriorityCrashRecovery(t *testing.T) {
	initial := windowsMetric{value: 35, automatic: true}
	current := initial
	read := func() (windowsMetric, error) { return current, nil }
	var saved windowsMetric
	save := func(m windowsMetric) error { saved = m; return nil }
	write := func(m windowsMetric) error {
		if saved != initial {
			t.Fatal("metric written before saving original")
		}
		current = m
		return nil
	}
	var p windowsPriority
	if err := p.apply(read, write, save); err != nil {
		t.Fatal(err)
	}
	if current != (windowsMetric{value: 1}) {
		t.Fatal(current)
	}
	// Only the saved snapshot survives a process exit.
	for _, tc := range []struct {
		name         string
		live, same   bool
		metric, want windowsMetric
		clear        bool
	}{
		{"dead owner", false, true, current, initial, true},
		{"live owner", true, true, current, current, false},
		{"different adapter", false, false, current, current, false},
		{"external change", false, true, windowsMetric{value: 9}, windowsMetric{value: 9}, true},
		{"before write", false, true, initial, initial, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current = tc.metric
			clear, err := recoverMetric(saved, tc.same, tc.live, read, write)
			if err != nil || clear != tc.clear || current != tc.want {
				t.Fatalf("clear=%v current=%v err=%v", clear, current, err)
			}
		})
	}
}

func TestWindowsPriorityJournalFailures(t *testing.T) {
	failure := errors.New("write")
	var p windowsPriority
	read := func() (windowsMetric, error) { return windowsMetric{value: 21}, nil }
	write := func(windowsMetric) error { t.Fatal("unexpected write"); return nil }
	if err := p.apply(read, write, func(windowsMetric) error { return failure }); !errors.Is(err, failure) || p.pending {
		t.Fatal(err)
	}
	target := func() (windowsMetric, error) { return windowsMetric{value: 1}, nil }
	for _, fail := range []error{failure, nil} {
		clear, err := recoverMetric(windowsMetric{value: 21}, true, false, target, func(windowsMetric) error { return fail })
		if clear || err == nil {
			t.Fatalf("lost journal after failed restore or verification: %v", err)
		}
	}
}

func TestWindowsPriorityStopObligations(t *testing.T) {
	metric, other := errors.New("metric"), errors.New("other")
	if err := windowsStopResult(metric, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		var pending [4]error
		pending[i] = other
		err := windowsStopResult(metric, pending[0], pending[1], pending[2], pending[3])
		if !errors.Is(err, other) || !errors.Is(err, metric) {
			t.Fatalf("lost pending stage %d: %v", i, err)
		}
	}
}

func TestWindowsPriorityRejectsIncompleteSnapshots(t *testing.T) {
	const prefix = `{"Name":"owned","PID":42,"Created":123`
	for _, suffix := range []string{`}`, `,"Value":30}`, `,"Automatic":false}`, `,"Value":1,"Automatic":false}`, `,"Value":null,"Automatic":true}`} {
		if _, err := decodeMetricSnapshot([]byte(prefix + suffix)); err == nil {
			t.Fatalf("accepted %s", suffix)
		}
	}
	s, err := decodeMetricSnapshot([]byte(prefix + `,"Value":30,"Automatic":false}`))
	if err != nil || *s.Automatic || *s.Value != 30 {
		t.Fatal(s, err)
	}
}

func TestWindowsPriorityStopPreservesNewOwner(t *testing.T) {
	for _, external := range []windowsMetric{{value: 42}, {value: 1, automatic: true}, {value: 77, automatic: true}} {
		p := windowsPriority{pending: true, previous: windowsMetric{value: 35}}
		current := external
		writes := 0
		read := func() (windowsMetric, error) { return current, nil }
		write := func(m windowsMetric) error { writes++; current = m; return nil }
		for range 2 {
			if err := p.restore(read, write); err != nil || p.pending || writes != 0 || current != external {
				t.Fatalf("external=%v current=%v writes=%d pending=%v error=%v", external, current, writes, p.pending, err)
			}
		}
	}
}

func TestWindowsPriorityStopReadFailureKeepsSnapshot(t *testing.T) {
	failure := errors.New("interface lookup failed")
	saved := windowsMetric{value: 35}
	p := windowsPriority{pending: true, previous: saved}
	write := func(windowsMetric) error { t.Fatal("write without checked ownership"); return nil }
	if err := p.restore(func() (windowsMetric, error) { return windowsMetric{}, failure }, write); !errors.Is(err, failure) || !p.pending || p.previous != saved {
		t.Fatalf("lost recovery state: %+v error=%v", p, err)
	}
}

func TestWindowsPriorityChangedBetweenReadAndWrite(t *testing.T) {
	saved := windowsMetric{value: 18}
	read := func() (windowsMetric, error) { return windowsMetric{value: 1}, nil }
	write := func(windowsMetric) error { return errMetricReplaced }
	p := windowsPriority{pending: true, previous: saved}
	if err := p.restore(read, write); err != nil || p.pending {
		t.Fatalf("Stop: %v pending=%v", err, p.pending)
	}
	if clear, err := recoverMetric(saved, true, false, read, write); err != nil || !clear {
		t.Fatalf("recovery: %v clear=%v", err, clear)
	}
}

func TestWindowsMetricRecoveryErrorAttribution(t *testing.T) {
	metric, firewall := errors.New("metric lookup"), errors.New("rule cleanup")
	if err := windowsRecoveryResult(nil, nil); err != nil {
		t.Fatal(err)
	}
	err := windowsRecoveryResult(nil, metric)
	if !errors.Is(err, metric) || strings.Contains(err.Error(), "IPv6") || !strings.Contains(err.Error(), "IPv4 metric") {
		t.Fatalf("misattributed metric recovery: %v", err)
	}
	err = windowsRecoveryResult(firewall, metric)
	if !errors.Is(err, metric) || !errors.Is(err, firewall) || !strings.Contains(err.Error(), "IPv6 firewall") {
		t.Fatalf("missing recovery failure: %v", err)
	}
}
