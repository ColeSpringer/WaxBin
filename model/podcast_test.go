package model

import (
	"testing"
	"time"
)

func TestAPublicationDateShowsNoMoreThanIsKnown(t *testing.T) {
	t.Parallel()
	ns := time.Date(2024, 3, 9, 23, 30, 0, 0, time.UTC).UnixNano()
	for precision, want := range map[DatePrecision]string{
		DateExact: "2024-03-09", DateToMinute: "2024-03-09", DateToHour: "2024-03-09", DateToDay: "2024-03-09",
		DateToWeek: "2024-03", DateToMonth: "2024-03", DateToYear: "2024",
	} {
		if got := FormatPubDate(ns, precision); got != want {
			t.Errorf("a date known to %q shows as %q, want %q", precision, got, want)
		}
		if got := FormatPubDate(0, precision); got != "" {
			t.Errorf("no date known to %q shows as %q, want nothing", precision, got)
		}
	}
}

func TestCoarserPrecisionsSpanMore(t *testing.T) {
	t.Parallel()
	last := time.Duration(-1)
	for _, p := range []DatePrecision{DateExact, DateToMinute, DateToHour, DateToDay, DateToWeek, DateToMonth, DateToYear} {
		if !p.Valid() || p.Span() <= last {
			t.Errorf("%q: valid %t, span %v, want a valid one spanning more than %v", p, p.Valid(), p.Span(), last)
		}
		last = p.Span()
	}
	if DatePrecision("decade").Valid() {
		t.Error("an unknown precision reads as valid")
	}
}
