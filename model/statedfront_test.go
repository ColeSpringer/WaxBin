package model

import "testing"

// TestStatedFrontPicksTheFirstRealPicture: of the files ahead of the first whose cover is
// unknown, the first real picture is the item's, else the first stand-in; an unknown file
// ahead of any picture leaves the cover unknown.
func TestStatedFrontPicksTheFirstRealPicture(t *testing.T) {
	t.Parallel()
	pic := func(h string) FrontStatement { return FrontStatement{Hash: h} }
	stand := func(h string) FrontStatement { return FrontStatement{Hash: h, Placeholder: true} }
	none, unknown := FrontStatement{}, FrontStatement{Unknown: true}
	for _, c := range []struct {
		name    string
		files   []FrontStatement
		pick    int
		unknown bool
	}{
		{"no files", nil, -1, false},
		{"none stated", []FrontStatement{none, none}, -1, false},
		{"a picture after none", []FrontStatement{none, pic("a")}, 1, false},
		{"a real picture past a stand-in", []FrontStatement{stand("p"), none, pic("a"), pic("b")}, 2, false},
		{"stand-ins alone", []FrontStatement{stand("p"), stand("q")}, 0, false},
		{"an unknown file ahead of a picture", []FrontStatement{none, unknown, pic("a")}, -1, true},
		{"a stand-in ahead of an unknown file", []FrontStatement{stand("p"), unknown, pic("a")}, 0, false},
		{"a real picture ahead of an unknown file", []FrontStatement{pic("a"), unknown}, 0, false},
	} {
		if pick, unk := StatedFront(c.files); pick != c.pick || unk != c.unknown {
			t.Errorf("%s: StatedFront = %d (unknown %v), want %d (unknown %v)", c.name, pick, unk, c.pick, c.unknown)
		}
	}
}
