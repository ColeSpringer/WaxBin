package model

import "strings"

// Advisory is what a track or an episode says of its words: that they are explicit, or that it is the
// clean version of a song that has another. It is "" for one that says neither.
type Advisory string

const (
	AdvisoryExplicit Advisory = "explicit"
	AdvisoryClean    Advisory = "clean"
)

// AdvisoryOfTag reads the number an ITUNESADVISORY tag holds: 1 and iTunes' older 4 are explicit and
// 2 is clean. Any other says nothing.
func AdvisoryOfTag(value string) Advisory {
	switch strings.TrimSpace(value) {
	case "1", "4":
		return AdvisoryExplicit
	case "2":
		return AdvisoryClean
	}
	return ""
}

// TagValue is the number the tag holds for a, "" where a file that says it holds none.
func (a Advisory) TagValue() string {
	switch a {
	case AdvisoryExplicit:
		return "1"
	case AdvisoryClean:
		return "2"
	}
	return ""
}

// ParseAdvisory reads an edit of a track's explicit field, the track saying was so far: a yes is
// explicit, "clean" and "explicit" are themselves, and an empty value says nothing. A no takes the
// mark off an explicit track and leaves a clean one what it is, so that a form of yes and no saved as
// it stands loses nothing. ok is false for any other value.
func ParseAdvisory(value string, was Advisory) (a Advisory, ok bool) {
	switch v := Advisory(strings.ToLower(strings.TrimSpace(value))); v {
	case "", AdvisoryExplicit, AdvisoryClean:
		return v, true
	}
	yes, ok := ParseBoolValue(value)
	switch {
	case !ok:
		return "", false
	case yes:
		return AdvisoryExplicit, true
	case was == AdvisoryClean:
		return was, true
	}
	return "", true
}
