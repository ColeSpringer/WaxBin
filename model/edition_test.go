package model

import (
	"slices"
	"testing"
)

func TestEditionValuesPartAtTheSemicolonAlone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		joined string
		want   []string
	}{
		{"", nil},
		{"Apple", []string{"Apple"}},
		{"Apple; Parlophone", []string{"Apple", "Parlophone"}},
		{"Apple;Parlophone ; ", []string{"Apple", "Parlophone"}},
		{"Warner/Chappell, Inc.; Reprise", []string{"Warner/Chappell, Inc.", "Reprise"}},
		{"Apple; APPLE; Parlophone", []string{"Apple", "Parlophone"}},
	} {
		got := EditionValues(c.joined)
		if !slices.Equal(got, c.want) {
			t.Errorf("EditionValues(%q) = %q, want %q", c.joined, got, c.want)
		}
		if again := EditionValues(JoinEditionValues(got)); !slices.Equal(again, c.want) {
			t.Errorf("%q joined and parted again = %q", c.want, again)
		}
	}
}

func TestMostPreciseDate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		values []string
		want   string
	}{
		{nil, ""},
		{[]string{"1973", "1973-03-01"}, "1973-03-01"},
		{[]string{"1973-03-01", "1973"}, "1973-03-01"},
		{[]string{" 1973-03 "}, "1973-03"},
		{[]string{"1973-03-01T00:00:00Z"}, "1973-03-01"},
		{[]string{"1973-00-00"}, "1973"},
		{[]string{"1973-02-31"}, "1973-02"},
		{[]string{"19730301"}, "1973-03-01"},
		{[]string{"0000", "unknown"}, ""},
		{[]string{"1973-03", "1974-05"}, "1973-03"},
	} {
		if got := MostPreciseDate(c.values); got != c.want {
			t.Errorf("MostPreciseDate(%q) = %q, want %q", c.values, got, c.want)
		}
	}
}

// TestPartialDate: a tag's date is what a tagger wrote, a timestamp or a day with no hyphens among
// them, and a run of digits that is no day is no date.
func TestPartialDate(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"2019": "2019", "2019-03": "2019-03", "2019-03-08": "2019-03-08", " 2019-03-08 ": "2019-03-08",
		"2005-09-27T07:00:00Z": "2005-09-27", "2019-03-08 10:20": "2019-03-08", "2019.03.08": "2019",
		"20190308": "2019-03-08", "20190308T101500Z": "2019-03-08",
		"20191345": "", "2019030810": "", "1552003200": "", "201903": "", "24": "", "": "", "0000": "", "00000101": "", "unknown": "",
	} {
		if got := PartialDate(text); got != want {
			t.Errorf("PartialDate(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestLeadingDate: the first date says the year, whatever finer one follows, and beets' year beside
// its day takes nothing from the day.
func TestLeadingDate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		values []string
		want   string
	}{
		{nil, ""},
		{[]string{"2011", "2011-09-26"}, "2011-09-26"},
		{[]string{"2011-09-26", "2011"}, "2011-09-26"},
		{[]string{"2011", "2019-03-08"}, "2011"},
		{[]string{"2011-09", "2011-10-05"}, "2011-09"},
		{[]string{"unknown", "2011"}, "2011"},
	} {
		if got := LeadingDate(c.values); got != c.want {
			t.Errorf("LeadingDate(%q) = %q, want %q", c.values, got, c.want)
		}
	}
}

func TestDateOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		date string
		year int
		want string
	}{
		{"2019-03-08", 2019, "2019-03-08"}, {"2019-03-08", 2021, "2021"}, {"", 2021, "2021"}, {"", 850, "0850"},
		{"2019-03-08", 0, ""}, {"", 0, ""},
	} {
		if got := DateOf(c.date, c.year); got != c.want {
			t.Errorf("DateOf(%q, %d) = %q, want %q", c.date, c.year, got, c.want)
		}
	}
}

func TestOriginalDateOf(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		dates []string
		want  string
	}{
		{"none", []string{"", ""}, ""},
		{"one", []string{"1973-03-01", ""}, "1973-03-01"},
		{"the finest of the year", []string{"1973", "1973", "1973-03-01"}, "1973-03-01"},
		{"the year first", []string{"1973", "1973", "1974-05-05"}, "1973"},
		{"the most common", []string{"1973-03-10", "1973-03-10", "1973-03-01"}, "1973-03-10"},
		{"then the earliest", []string{"1973-03-10", "1973-03-01"}, "1973-03-01"},
		{"no year shared is the latest", []string{"1965-01-01", "1971", "1980-02"}, "1980-02"},
	} {
		if got := OriginalDateOf(c.dates); got != c.want {
			t.Errorf("%s: OriginalDateOf(%q) = %q, want %q", c.name, c.dates, got, c.want)
		}
	}
}
