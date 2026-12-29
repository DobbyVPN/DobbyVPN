package main

import "testing"

func TestTie(t *testing.T) {
	for _, c := range []struct {
		base, physical uint32
		ok             bool
	}{
		{5, 5, true}, {5, 10, true}, {5, 1, false}, {5, 0, false}, {5, 11, false}, {1, 5, false}, {10, 10, false},
	} {
		if safeTie(c.base, c.physical) != c.ok {
			t.Fatal(c)
		}
	}
}
func TestBothMetricRanges(t *testing.T) {
	for _, c := range []uint32{1, 4, 5, 6, 9, 10, 11, 100} {
		if competes(c, 5, 10) != (c <= 10) {
			t.Fatal(c)
		}
	}
}
