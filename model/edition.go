package model

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// EditionValues lists the values of an album's label or catalog number, which holds every one
// its files state, joined with "; ", each once. They part at ";" alone, since a label's own
// name can hold a slash or a comma.
func EditionValues(joined string) []string {
	var out []string
	for v := range strings.SplitSeq(joined, ";") {
		v = strings.TrimSpace(v)
		if v != "" && !slices.ContainsFunc(out, func(have string) bool { return strings.EqualFold(have, v) }) {
			out = append(out, v)
		}
	}
	return out
}

// JoinEditionValues is the text EditionValues parts again, each value once.
func JoinEditionValues(values []string) string {
	return strings.Join(EditionValues(strings.Join(values, ";")), "; ")
}

// ReleaseLabels and ReleaseNumbers are the labels and the catalog numbers MusicBrainz lists for a
// release, less the "[no label]" and the "[none]" by which it says that there is none.
func ReleaseLabels(names []string) []string    { return less(names, "[no label]") }
func ReleaseNumbers(numbers []string) []string { return less(numbers, "[none]") }

func less(values []string, none string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, none) {
			out = append(out, v)
		}
	}
	return out
}

// partialDateLayouts are the precisions a release date is known to, the finest first.
var partialDateLayouts = []string{time.DateOnly, "2006-01", "2006"}

// ValidPartialDate reports whether s is a year, a month or a day ("1973", "1973-03",
// "1973-03-01") that exists, as the tag library reads a date.
func ValidPartialDate(s string) bool {
	for _, layout := range partialDateLayouts {
		if len(s) == len(layout) && !strings.HasPrefix(s, "0000") {
			_, err := time.Parse(layout, s)
			return err == nil
		}
	}
	return false
}

// PartialDate is the date text begins with, a year, a month or a day (ValidPartialDate), as finely
// as it gives one, and "" for none. What follows a date (the time of a timestamp) is left out. A
// day is read without its hyphens too, as yt-dlp writes one ("20190308").
func PartialDate(text string) string {
	text = strings.TrimSpace(text)
	opens := func(n int) bool {
		return len(text) == n || len(text) > n && (text[n] < '0' || text[n] > '9')
	}
	if opens(8) {
		if day, err := time.Parse("20060102", text[:8]); err == nil && day.Year() > 0 {
			return day.Format(time.DateOnly)
		}
	}
	for _, layout := range partialDateLayouts {
		if n := len(layout); opens(n) && ValidPartialDate(text[:n]) {
			return text[:n]
		}
	}
	return ""
}

// MostPreciseDate is the finest date among values (PartialDate), the first of several as fine, and
// "" where none is one.
func MostPreciseDate(values []string) string {
	best := ""
	for _, v := range values {
		if d := PartialDate(v); len(d) > len(best) {
			best = d
		}
	}
	return best
}

// LeadingDate is the date the first of values to hold one gives, as closely as a later one that
// agrees with it does: beets writes a file's year beside its day.
func LeadingDate(values []string) string {
	best := ""
	for _, v := range values {
		if d := PartialDate(v); strings.HasPrefix(d, best) {
			best = d
		}
	}
	return best
}

// DateOf is the release date of an item of year: date where that falls in the year, else the year
// alone, "" for none.
func DateOf(date string, year int) string {
	switch {
	case year <= 0:
		return ""
	case DateYear(date) == year:
		return date
	}
	return fmt.Sprintf("%04d", year)
}

// OriginalDateOf is the original date a release group takes from those its files state, empty
// ones ignored: the year by the rule an album's has (AlbumYear), and of the dates in that year
// the finest, then the most common, then the earliest.
func OriginalDateOf(dates []string) string {
	years := make([]int, len(dates))
	for i, d := range dates {
		years[i] = DateYear(d)
	}
	year := AlbumYear(years)
	if year == 0 {
		return ""
	}
	counts := map[string]int{}
	for i, d := range dates {
		if years[i] == year {
			counts[d]++
		}
	}
	best := ""
	for d, n := range counts {
		if best == "" || cmp.Or(cmp.Compare(len(d), len(best)), cmp.Compare(n, counts[best]), cmp.Compare(best, d)) > 0 {
			best = d
		}
	}
	return best
}

// DateYear is the year of a partial date, 0 for none.
func DateYear(date string) int {
	if len(date) < 4 || !ValidPartialDate(date) {
		return 0
	}
	year := 0
	for _, c := range date[:4] {
		year = year*10 + int(c-'0')
	}
	return year
}
