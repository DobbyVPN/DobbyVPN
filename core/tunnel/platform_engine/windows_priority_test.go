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
		if err := p.apply(read, write); err != nil || current != (windowsMetric{value: 1}) {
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
	if !errors.Is(p.apply(read, write), failure) || !p.pending {
		t.Fatal("missing snapshot on failed apply")
	}
	if p.apply(read, write) == nil || p.previous != initial {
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
	if p.apply(failRead, ignore) == nil || p.pending {
		t.Fatal("snapshot unavailable")
	}
	read := func() (windowsMetric, error) { return windowsMetric{5, true}, nil }
	if p.apply(read, ignore) == nil || !p.pending {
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
