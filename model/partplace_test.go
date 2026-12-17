package model

import "testing"

// TestPartNumbered: a part's place is a number from 1 to 999. A part with no place sits
// at 0 and the back matter after every number, which are places to sort by and not
// numbers to name a part by.
func TestPartNumbered(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		place int
		want  bool
	}{{0, false}, {1, true}, {42, true}, {999, true}, {BackMatterPlace, false}, {1001, false}} {
		if got := PartNumbered(c.place); got != c.want {
			t.Errorf("PartNumbered(%d) = %t, want %t", c.place, got, c.want)
		}
	}
	if _, place := SplitPartPosition(PartPosition(2, BackMatterPlace)); PartNumbered(place) {
		t.Errorf("the back matter of disc 2 sits at place %d, which reads as a number", place)
	}
}
