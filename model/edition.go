package model

import (
	"cmp"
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

// MostPreciseDate is the finest date among values, the first of several as fine, and "" where
// none is one. What follows a date (the time of a timestamp) is left out.
func MostPreciseDate(values []string) string {
	best := ""
	for _, v := range values {
		v = strings.TrimSpace(v)
		for _, layout := range partialDateLayouts {
			n := len(layout)
			if len(v) < n || len(v) > n && v[n] >= '0' && v[n] <= '9' || !ValidPartialDate(v[:n]) {
				continue
			}
			if n > len(best) {
				best = v[:n]
			}
			break
		}
	}
	return best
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
