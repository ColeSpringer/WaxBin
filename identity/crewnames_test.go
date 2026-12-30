package identity

import (
	"slices"
	"strings"
	"testing"
)

// TestCrewNames reads the values of a role's tag as the taggers people use write them.
func TestCrewNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		values []string
		want   []string
	}{
		{"none", nil, nil},
		{"one", []string{" Rick Rubin "}, []string{"Rick Rubin"}},
		{"a value each", []string{"Rick Rubin", "George Drakoulias"}, []string{"Rick Rubin", "George Drakoulias"}},
		{"joined by Picard in ID3v2.3", []string{"Cora Poser/Del Tune"}, []string{"Cora Poser", "Del Tune"}},
		{"joined with a semicolon", []string{"A; B;C"}, []string{"A", "B", "C"}},
		{"a slash in a list with semicolons", []string{"AC/DC; Mutt Lange"}, []string{"AC/DC", "Mutt Lange"}},
		{"a pair with one MusicBrainz entry", []string{"Jimmy Jam & Terry Lewis"}, []string{"Jimmy Jam & Terry Lewis"}},
		{"the pair beside another", []string{"Janet Jackson", "Jimmy Jam & Terry Lewis"}, []string{"Janet Jackson", "Jimmy Jam & Terry Lewis"}},
		{"a value of a list stands as it is", []string{"AC/DC", "Mutt Lange"}, []string{"AC/DC", "Mutt Lange"}},
		{"one person twice", []string{"Björk", "BJORK"}, []string{"Björk"}},
		{"a filler names nobody", []string{"-"}, nil},
		{"a slash between two instruments", []string{"Ann (vocals/keys); Bo (drums)"}, []string{"Ann (vocals/keys)", "Bo (drums)"}},
		{"a bracket never closed", []string{"Ann (vocals; Bo"}, []string{"Ann (vocals", "Bo"}},
	} {
		if got := CrewNames(tc.values); !slices.Equal(got, tc.want) {
			t.Errorf("%s: CrewNames(%q) = %q, want %q", tc.name, tc.values, got, tc.want)
		}
	}
}

// TestPerformers reads the PERFORMER values Picard and others write, one for each instrument.
func TestPerformers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ values, want []string }{
		{nil, nil},
		{[]string{"Ann"}, []string{"Ann"}},
		{[]string{"Ann (guitar)", "Bo (drums)"}, []string{"Ann (guitar)", "Bo (drums)"}},
		{[]string{"Ann (guitar)", "Bo (drums)", "ANN (lead vocals)", "Ann (Guitar)"}, []string{"Ann (guitar, lead vocals)", "Bo (drums)"}},
		{[]string{"Ann (guitar)", "Ann"}, []string{"Ann (guitar)"}},
		{[]string{"John Bonham (drums (drum set))"}, []string{"John Bonham (drums (drum set))"}},
		{[]string{"Ann (guitar; bass, vocals)"}, []string{"Ann (guitar, bass, vocals)"}},
		{[]string{"Ann (guitar)/Bo (drums)"}, []string{"Ann (guitar)", "Bo (drums)"}},
		{[]string{"(note)"}, []string{"(note)"}},
		{[]string{"Ann ()"}, []string{"Ann ()"}},
	} {
		if got := Performers(CrewNames(tc.values)); !slices.Equal(got, tc.want) {
			t.Errorf("the performers of %q = %q, want %q", tc.values, got, tc.want)
		}
	}
	for _, tc := range []struct{ value, artist, want string }{
		{"John Lennon, Paul McCartney", "The Beatles", "John Lennon|Paul McCartney"}, // as beets joined them
		{"Max Martin, Shellback, Taylor Swift", "Else", "Max Martin|Shellback|Taylor Swift"},
		{"Taylor Swift, Shellback", "Taylor Swift", "Taylor Swift|Shellback"},
		{"Prince, Wendy Melvoin", "Prince", "Prince|Wendy Melvoin"},
		{"Ann Lee (guitar, vocals), Bo Day (drums)", "Else", "Ann Lee (guitar, vocals)|Bo Day (drums)"},
		{"Harry Connick, Jr., Marc Shaiman", "Else", "Harry Connick, Jr.|Marc Shaiman"},
		{"Tyler, The Creator, Frank Ocean", "Tyler, The Creator", "Tyler, The Creator|Frank Ocean"},
		{"Frank Ocean, Tyler, The Creator", "Tyler, the Creator", "Frank Ocean|Tyler, The Creator"},
		// Each of these can be one name.
		{"Lennon, John", "Else", "Lennon, John"},
		{"Karajan, Herbert von", "Else", "Karajan, Herbert von"},
		{"Tyler, The Creator", "Else", "Tyler, The Creator"},
		{"Harry Connick, Jr.", "Else", "Harry Connick, Jr."},
		{"Earth, Wind & Fire", "Else", "Earth, Wind & Fire"},
		{"Crosby, Stills, Nash & Young", "Else", "Crosby, Stills, Nash & Young"},
		{"Peter, Paul, and Mary", "Else", "Peter, Paul, and Mary"},
		{"10,000 Maniacs", "Else", "10,000 Maniacs"},
		{"Max Martin, Shellback", "Else", "Max Martin, Shellback"},
		{"Ann (guitar, lead vocals)", "Else", "Ann (guitar, lead vocals)"},
	} {
		if got := strings.Join(CrewNames([]string{tc.value}, tc.artist), "|"); got != tc.want {
			t.Errorf("behind a song by %s, %q is %q, want %q", tc.artist, tc.value, got, tc.want)
		}
	}
	for _, tc := range []struct {
		value string
		want  []string
	}{
		{"AC/DC", []string{"AC/DC"}},
		{"Ac/Dc (background vocals)", []string{"Ac/Dc (background vocals)"}},
		{"Lennon/McCartney", []string{"Lennon", "McCartney"}},
	} {
		if got := CrewNames([]string{tc.value}, "Someone Else", "AC/DC"); !slices.Equal(got, tc.want) {
			t.Errorf("behind a song by AC/DC, %q is %q, want %q", tc.value, got, tc.want)
		}
	}
	if got := Instruments("drums (drum set), handclaps"); !slices.Equal(got, []string{"drums (drum set)", "handclaps"}) {
		t.Errorf("Instruments = %q, want the two", got)
	}
}
