package model

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DiagnosticCode names a persisted per-file observation. Each word names the
// consequence rather than the tag library's underlying condition.
//
// The vocabulary is a curated subset of what the parser reports, not the whole of
// it. A trailing ID3v1 tag, a legacy APE block, and an inherited encoder stamp all
// fire on most pre-2005 rips, so folding them in would store millions of rows and
// leave the audit reporting problems on a healthy library. The parser's own code
// word travels in Detail, where it informs without becoming a finding.
type DiagnosticCode string

const (
	// DiagUnsupportedFormat marks a file whose container has no parser. It is still
	// cataloged, with a filename-derived title and no tags; the read path used to
	// swallow the condition silently.
	DiagUnsupportedFormat DiagnosticCode = "unsupported_format"
	// DiagLegacyOnlyTags marks a file whose display fields were filled from a legacy
	// container because the authoritative tag set had none. It is emitted only when a
	// fallback was applied, not whenever a legacy-only key exists, since the latter
	// fires on a legacy-only ENCODEDBY that no consumer reads.
	DiagLegacyOnlyTags DiagnosticCode = "legacy_only_tags"
	// DiagLyricsPartial marks a .lrc sidecar that parsed with some lines timed and
	// some dropped. A fully untimed .lrc is plain text rather than a broken sidecar,
	// and is not reported.
	DiagLyricsPartial DiagnosticCode = "lyrics_partial"
	// DiagSidecarSkipped marks a sidecar that was on disk but not applied, because it
	// is far larger than any real .lrc/.cue and reading it whole into memory during a
	// scan is what the size guard exists to prevent. Without the diagnostic the skip
	// is invisible: the user sees a sidecar beside the audio, no lyrics or chapters,
	// and no explanation.
	DiagSidecarSkipped DiagnosticCode = "sidecar_skipped"
	// DiagCueTrackDropped marks a cue TRACK the scanner could not use: the sheet gave
	// it no usable INDEX 01, the next TRACK starts on the same frame and leaves it
	// holding nothing, or its datatype names a data mode rather than audio. Such a
	// track is dropped rather than anchored at 0, since a virtual track's content
	// window is carved from its start offset and a book chapter's end is read off the
	// next chapter's start; a fabricated 0 would claim the head of the file and
	// truncate the track before it. The sheet's other tracks are used as usual.
	//
	// The same row lists the lines of a sheet that could not be read, which the parser
	// skips, and says why a sheet could not be applied at all: it indexes several audio
	// FILEs or none, or its tracks cannot divide the file (they do not ascend, a cooked
	// MODE1/2048 data track sits ahead of audio, or no INDEX places a data track between
	// audio tracks). A rip is not carved from such a sheet: an existing rip keeps its
	// tracks and a new file stays one whole-file track. A book applies the lines that did
	// read, so a misspelled TRACK line costs it a chapter and gives the chapter before
	// the lost track's title. Whenever a sheet was refused or had unread lines, the
	// detail ends by saying what became of it.
	//
	// Without the diagnostic the drop is invisible: the user sees fewer tracks or
	// chapters than the sheet declares, and no explanation.
	DiagCueTrackDropped DiagnosticCode = "cue_track_dropped"
	// DiagTagWriteLost marks an on-disk tag write that did not land a value as asked.
	DiagTagWriteLost DiagnosticCode = "tag_write_lost"
	// DiagTagWriteUnsynced marks a catalog field edit whose on-disk tag write-back did
	// not apply, leaving the file's tags out of sync with the catalog until they are
	// re-written. It fires when write-back is refused, as for a file shared by several
	// items, or when it fails, as on a read-only mount or a permission error. This is
	// not DiagTagWriteLost, which is for a write that ran but hit a value the format
	// could not store. The enrichment write-back records it under its own origin for a
	// write that failed, which stays owed until a later pass lands it and clears the
	// row, and for a shared file it refuses, which it settles since the refusal would
	// only repeat.
	DiagTagWriteUnsynced DiagnosticCode = "tag_write_unsynced"
	// DiagTagWriteOwed marks a value an edit changed in the catalog that the file does not
	// carry yet. It is the edit writer's, one row per value with its key in TagKey: an
	// item field or credit ("genre", "credit.composer"), a custom tag ("tag.MOOD"), or one
	// of the Owed keys. The edit records it in its own transaction, and a write-back that
	// lands the value clears it, so a failed or refused write-back leaves it standing, apart
	// from a custom tag the file's format writes as a field of its own, which no write-back
	// can ever carry there. A scan that re-reads the file clears it once the catalog holds
	// what the file says; a writer replacing its set never drops one. Library.PayOwed pays what
	// an item's files owe, and so does making the same edit again with write-back, with force past a
	// lock the first edit set.
	DiagTagWriteOwed DiagnosticCode = "tag_write_owed"
	// DiagCorruptAudio marks audio that is truncated, has no frames, or would not
	// decode cleanly. Two writers record it. The scan's half comes from the tag parse,
	// which names a file cut short in every format it reads and sees no damage inside the
	// coded audio. The analyze half comes from the analyze pass's decodes, which do: a
	// warning when the read worked around damage, an error when the decode failed on it.
	// It describes the audio analyze read, and reads as absent once the file changes.
	// Until analyze has read a file the code proves nothing when it does not fire, so its
	// absence is not evidence of health.
	DiagCorruptAudio DiagnosticCode = "corrupt_audio"
	// DiagUnplayedAudio marks a file with sound audio the decoder does not play: an Ogg rip of
	// a station that changed its codec, whose length is what plays, or chapters joined into one
	// MP3 of which one ends inside a frame or has another sample rate or channel count, whose
	// length is all of them. Loudness, waveform and fingerprint cover what does play. Detail
	// says how much is left out. It is the scan origin's, at Warn.
	DiagUnplayedAudio DiagnosticCode = "unplayed_audio"
	// DiagSortNameFallback marks a file whose empty display fields were filled from its
	// sort tags (an iTunes file carrying only sonm, soar and soal) or whose number came
	// from its file name. It also names a sort value left unused because it was the
	// inverted "Last, First" form, which explains a display field that stayed empty.
	DiagSortNameFallback DiagnosticCode = "sort_name_fallback"
	// DiagFingerprintFallback marks a file fpcalc could not fingerprint, so the analyze
	// pass stored the pure-Go fingerprint instead, with fpcalc's reason in Detail. Such a
	// file does not group with copies fingerprinted by Chromaprint, and every analyze run
	// tries fpcalc on it again; the row goes once one succeeds, or once a run finds no
	// fpcalc at all. It is the analyze origin's, at Info.
	DiagFingerprintFallback DiagnosticCode = "fingerprint_fallback"
	// DiagDuplicateCopy marks a file with the same audio as its item's primary file,
	// attached to the item as an alternate rather than given an item of its own. Its
	// tags do not describe the item. Detail names the primary's path. It is the scan
	// origin's, at Info.
	DiagDuplicateCopy DiagnosticCode = "duplicate_copy"
	// DiagAlternateEncoding marks a file holding another encoding of its item's
	// recording (the same MusicBrainz recording id, different audio) that ranked below
	// the primary, a writable library first and then quality, so it is attached as an
	// alternate. Detail names the primary's path. It is the scan origin's, at Info.
	DiagAlternateEncoding DiagnosticCode = "alternate_encoding"
)

// The DiagTagWriteOwed keys other than an item field or a credit: the item's front cover,
// its acquisition, an album's front cover, and the MusicBrainz ids. A detach or an mbid clear
// takes the two release ids off the files naming them and a user's set puts them on, owed as
// well to a file that joins the album later without them. An artist's id somebody edited is owed
// to each file that credits the artist and does not list it, one that comes to credit them later
// included, and one taken back to each still listing it. A copy of a song goes by whom its own
// tags credit. An entity value written to member files is keyed "<entity>.<field>"
// ("album.label", "artist.sort").
//
// An owed release id taken off by a detach or a clear records what its payment strips
// (OwedStrip), so it can be paid any time later. The album or release group the file sits
// under decides how: one that holds an id has it set again with write-back, which
// replaces the tag whole, and one that holds none has its mbid cleared again with
// write-back, either with force while the field is locked; a detach with write-back pays
// one member's file once neither its album nor its release group holds an id. Library.PayOwed does
// whichever it is for the items it is given.
const (
	OwedArt              = "art"
	OwedAcquisition      = "acquisition"
	OwedAlbumArt         = "album.art"
	OwedAlbumMBID        = "album.mbid"
	OwedReleaseGroupMBID = "release_group.mbid"
	OwedArtistMBID       = "artist.mbid"
)

// AlbumValueOwed is the owed key of one of an album's values. A value the enrichment pass found by
// a release id and wrote into the file is owed a strip once the album loses the id, or the track
// the album: Library.PayOwed pays it, and so does an edit of the album's mbid, a detach or an
// album-title edit with write-back. A track given the value for itself owes none (model.ItemView.Label).
func AlbumValueOwed(field string) string { return "album." + field }

// OwedStrip is what paying an owed row takes off a file's tag: every value it holds (All, a
// detach's), or the ones the catalog gave up, a clear's ids or what the pass found by one.
type OwedStrip struct {
	All    bool
	Values []string
}

// Merge returns s with o added. A strip of every value takes in any ids, and ids join
// without a repeat, compared without case.
func (s OwedStrip) Merge(o OwedStrip) OwedStrip {
	if s.All || o.All {
		return OwedStrip{All: true}
	}
	out := OwedStrip{Values: slices.Clone(s.Values)}
	for _, id := range o.Values {
		if !slices.ContainsFunc(out.Values, func(have string) bool { return strings.EqualFold(have, id) }) {
			out.Values = append(out.Values, id)
		}
	}
	return out
}

// Empty reports a strip that takes nothing off.
func (s OwedStrip) Empty() bool { return !s.All && len(s.Values) == 0 }

// Valid reports whether c is a known diagnostic code. Every writer records
// codes from this vocabulary, so a filter naming anything else is a typo to
// reject rather than an empty result to return.
func (c DiagnosticCode) Valid() bool {
	switch c {
	case DiagUnsupportedFormat, DiagLegacyOnlyTags, DiagLyricsPartial, DiagSidecarSkipped,
		DiagCueTrackDropped, DiagTagWriteLost, DiagTagWriteUnsynced, DiagTagWriteOwed,
		DiagCorruptAudio, DiagUnplayedAudio, DiagSortNameFallback, DiagFingerprintFallback,
		DiagDuplicateCopy, DiagAlternateEncoding:
		return true
	default:
		return false
	}
}

// DiagnosticOrigin identifies the writer that produced a diagnostic, rather than the
// phase it occurred in. Each writer replaces its own rows wholesale, so cross-writer
// isolation is a property of the schema (origin sits in the primary key) instead of
// a delete predicate, and a retry that comes back clean clears its own stale rows
// without extra work.
//
// The alternative, a scan/write pair plus a delete predicate over the keys an edit
// attempted, rests on an assumption the tag library does not honor. Its MP4 path
// reports dropped values across the whole edited tag set with no changed-key map
// (the ID3 path does pass one), so a PID-only write to an .m4a can report a drop for
// a key the edit never touched. That row falls outside any attempted-key set and can
// never be deleted. Per-writer origins drop the assumption, and the over-broad MP4
// row clears on that writer's next run.
type DiagnosticOrigin string

const (
	OriginScan       DiagnosticOrigin = "scan"
	OriginOrganize   DiagnosticOrigin = "organize"
	OriginReplayGain DiagnosticOrigin = "replaygain"
	OriginEdit       DiagnosticOrigin = "edit"
	OriginEnrichment DiagnosticOrigin = "enrichment"
	// OriginAnalyze is the analyze pass's decode, which reads every file end to end.
	OriginAnalyze DiagnosticOrigin = "analyze"
)

// Valid reports whether o is a known diagnostic writer.
func (o DiagnosticOrigin) Valid() bool {
	switch o {
	case OriginScan, OriginOrganize, OriginReplayGain, OriginEdit, OriginEnrichment, OriginAnalyze:
		return true
	default:
		return false
	}
}

// FileDiagnostic is one persisted observation about a file. Severity reuses
// AuditSeverity because the audit's sort already ranks that vocabulary. TagKey
// is the canonical tag key a key-specific diagnostic concerns, or "" when it
// names none.
//
// Source and Provider name who set the value an owed row (DiagTagWriteOwed) carries,
// from the edit's attribution, the last edit of the key winning; every other row names
// none. A clear drops the value's provenance row, so the owed row is then the only
// record of who cleared it. ItemPID, filled on a read, is the item the file backs, or
// empty when it backs several (a rip, a shared file) or none.
type FileDiagnostic struct {
	FilePID     PID
	DisplayPath string
	ItemPID     PID
	Origin      DiagnosticOrigin
	Code        DiagnosticCode
	Severity    AuditSeverity
	TagKey      string
	Detail      string
	SeenAt      int64
	Source      ProvenanceSource
	Provider    string
	// Writes says that paying an owed row puts the catalog's value in the file, and Strip what
	// paying it takes off the file's tag. A row can be owed both.
	Writes bool
	Strip  OwedStrip
}

// DiagnosticFilter selects a slice of the persisted per-file diagnostics. The
// zero filter selects everything, which is what the audit reads. A zero
// dimension means "any"; a non-empty Origin, Code, Severity, Source, or ExcludeSource
// outside its vocabulary is CodeInvalid (a typo fails closed instead of matching nothing),
// and an unknown LibraryPID, FilePID, or ItemPID is CodeNotFound. A non-positive
// Limit is uncapped and a non-positive Offset skips nothing: both are treated as
// unset and never reach the SQL, so a negative value cannot produce a surprising
// window. Offset pages over the deterministic path/origin/code order, which is
// enough at this table's grain (a curated finding vocabulary, not a per-track
// table), so there is no keyset cursor here.
//
// Every dimension ANDs with the rest, so FilePID together with ItemPID means "that
// file, if it backs that item".
//
// It lives in model, not read, because the audit's Store port consumes it and
// audit depends only on model (the established seam: the port's other option
// and result types live here too).
type DiagnosticFilter struct {
	Origin     DiagnosticOrigin
	Code       DiagnosticCode
	Severity   AuditSeverity
	LibraryPID PID // scope to files under one library root
	// FilePID scopes to one file, the grain a diagnostic row is recorded at.
	FilePID PID
	// ItemPID scopes to every file backing one item, which is what "this item's
	// issues" actually asks: an item can be multi-file (a multi-part audiobook), so a
	// FilePID-only API would leave the consumer resolving the parts and fanning out
	// one call per part.
	ItemPID PID
	// Source keeps the rows whose value that setter set, and ExcludeSource leaves them
	// out, keeping every other row, those that name no setter included. Either outside
	// the provenance vocabulary is CodeInvalid.
	Source        ProvenanceSource
	ExcludeSource ProvenanceSource
	// OmitItemPID leaves each row's ItemPID empty, sparing the per-row item lookup for a
	// reader that does not use it, as the audit's full read does not.
	OmitItemPID bool
	Limit       int
	Offset      int
}

// DiagnosticCount is one bucket of the grouped diagnostic summary: how many
// diagnostics one writer recorded under one code and severity.
type DiagnosticCount struct {
	Origin   DiagnosticOrigin
	Code     DiagnosticCode
	Severity AuditSeverity
	Count    int
}

// MaxDetailBytes bounds a persisted diagnostic detail. A tag_write_lost detail comes
// from a WaxLabel warning whose message can embed a file-derived snippet, which
// upstream sanitizes but does not bound, and an analyze detail carries a decoder's
// error text, so the store bounds every writer's detail.
const MaxDetailBytes = 512

// CapDetail makes s a stored detail: one line a terminal prints as text, at most
// MaxDetailBytes long. What a terminal would act on comes out escaped (see
// escapedRune), a byte that is not UTF-8 as \xNN, and the result is truncated on a
// rune boundary. The store applies it to every writer's detail.
func CapDetail(s string) string { return CapBytes(escapeDetail(s), MaxDetailBytes) }

// CapDetailWithTail is CapDetail for a detail that has to end with tail: s gives way,
// so a summary that closes by saying what happened still says it.
func CapDetailWithTail(s, tail string) string {
	return CapBytes(escapeDetail(s), max(MaxDetailBytes-len(tail), 0)) + tail
}

// CapText makes s one line of stored text at most maxChars characters long, for the
// text a remote feed supplies: a run of spaces holding a tab, a line break or another
// whitespace control reads as one space; any other control character, a bidirectional
// embedding, override or isolate, or a byte that is not UTF-8 is escaped as CapDetail
// escapes it; and the cut falls between characters, never inside an escape, with no
// space left at its end. The right-to-left marks and the joiners stay, since
// right-to-left and emoji text carry them, while an unbalanced override would reorder
// whatever a terminal prints after it.
func CapText(s string, maxChars int) string {
	var b strings.Builder
	left, cut := maxChars, false
	put := func(piece string) {
		if n := utf8.RuneCountInString(piece); n <= left {
			b.WriteString(piece)
			left -= n
		} else {
			left, cut = 0, true
		}
	}
	i := 0
	for i < len(s) && left > 0 {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == ' ' || breaksLine(r):
			j, broke := i, false
			for j < len(s) {
				r, n := utf8.DecodeRuneInString(s[j:])
				if r != ' ' && !breaksLine(r) {
					break
				}
				broke = broke || breaksLine(r)
				j += n
			}
			if broke {
				put(" ")
			} else {
				cut = cut || j-i > left
				put(s[i:min(j, i+left)])
			}
			i = j
			continue
		case r == utf8.RuneError && size == 1, escapedRune(r) && !keptInText(r):
			put(escapedForm(s, i, r, size))
		default:
			put(s[i : i+size])
		}
		i += size
	}
	if cut || i < len(s) {
		return strings.TrimRight(b.String(), " ")
	}
	return b.String()
}

// keptInText reports a rune escapedRune names that a line of feed text keeps: the
// right-to-left marks, which right-to-left titles carry, and the invisible spaces and
// joiners; the separators CapText folds before it would get here.
func keptInText(r rune) bool {
	switch r {
	case '\u200e', '\u200f', '\u061c', '\u200b', '\u2060', '\ufeff', '\u2028', '\u2029':
		return true
	}
	return false
}

// breaksLine reports whitespace a single line of text cannot hold: a tab, a line feed or
// carriage return, a vertical tab or form feed, a next-line control, or a line or
// paragraph separator.
func breaksLine(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// escapeDetail writes an ASCII control or a byte that is not UTF-8 as \xNN and any
// other rune escapedRune names as \uXXXX. Escaped text has nothing left to escape.
func escapeDetail(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, escapedRune) < 0 {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 || escapedRune(r) {
			b.WriteString(escapedForm(s, i, r, size))
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// escapedForm is the rune r at s[i:i+size] escaped: an ASCII control or a byte that is not
// UTF-8 as \xNN, any other rune as \uXXXX.
func escapedForm(s string, i int, r rune, size int) string {
	if r == utf8.RuneError && size == 1 || r < utf8.RuneSelf {
		return fmt.Sprintf(`\x%02x`, s[i])
	}
	return fmt.Sprintf(`\u%04x`, r)
}

// escapedRune reports a rune a terminal acts on rather than prints: a control
// character (the tab and newline included, since a detail is one line), a
// bidirectional control, a zero width space, word joiner or byte order mark, or a line
// or paragraph separator. The joiners emoji and Indic text need stay.
func escapedRune(r rune) bool {
	switch r {
	case '\u200b', '\u2060', '\ufeff', '\u2028', '\u2029':
		return true
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
}

// CapBytes truncates s to at most n bytes on a rune boundary.
func CapBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	b := s[:n]
	for len(b) > 0 {
		// size > 1 distinguishes a genuine U+FFFD in the text from the RuneError the
		// decoder returns for a byte sequence cut in half.
		if r, size := utf8.DecodeLastRuneInString(b); r != utf8.RuneError || size > 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}
