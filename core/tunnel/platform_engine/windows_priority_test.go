package platform_engine

import (
	"errors"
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
	if p.restore(func() (windowsMetric, error) { return windowsMetric{5, false}, nil }, ignore) == nil || !p.pending {
		t.Fatal("manual mode accepted")
	}
	if err := p.restore(func() (windowsMetric, error) { return windowsMetric{10, true}, nil }, ignore); err != nil {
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
