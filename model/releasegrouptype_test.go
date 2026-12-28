package model

import "testing"

// TestReleaseGroupTypeOf: a secondary type that makes the record another kind of thing
// outranks the primary one, and every answer is a type a release group takes.
func TestReleaseGroupTypeOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		primary   string
		secondary []string
		want      string
	}{
		{"Album", nil, "album"},
		{"EP", nil, "ep"},
		{" single ", nil, "single"},
		{"Album", []string{"Live"}, "album"},
		{"Album", []string{"Compilation"}, "compilation"},
		{"EP", []string{"Live", "Compilation"}, "compilation"},
		{"Album", []string{"Audiobook"}, "audiobook"},
		{"Other", []string{"Audio drama"}, "audiobook"},
		{"Album", []string{"Spokenword"}, "audiobook"},
		{"Broadcast", nil, "album"},
		{"Other", nil, "album"},
		{"", nil, ""},
		{"", []string{"Soundtrack"}, ""},
	} {
		got := ReleaseGroupTypeOf(c.primary, c.secondary)
		if got != c.want || got != "" && !ValidReleaseGroupType(got) {
			t.Errorf("ReleaseGroupTypeOf(%q, %q) = %q, want %q", c.primary, c.secondary, got, c.want)
		}
	}
}
