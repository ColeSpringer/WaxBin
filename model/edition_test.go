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
		{[]string{"19730301"}, ""},
		{[]string{"0000", "unknown"}, ""},
		{[]string{"1973-03", "1974-05"}, "1973-03"},
	} {
		if got := MostPreciseDate(c.values); got != c.want {
			t.Errorf("MostPreciseDate(%q) = %q, want %q", c.values, got, c.want)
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
