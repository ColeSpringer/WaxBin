package organize

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Canonical buckets for missing required (top-level, non-optional) grouping
// fields, so every layout renders the same placeholder rather than an empty path
// segment. Optional and group-internal fields never use a bucket.
const (
	unknownArtist  = "Unknown Artist"
	unknownAlbum   = "Unknown Album"
	unknownTitle   = "Untitled"
	unknownGenre   = "Unknown Genre"
	unknownPodcast = "Unknown Podcast"
	variousArtists = "Various Artists"
)

// unknownBuckets maps a required string field to its placeholder. A name absent
// here (e.g. ext, subtitle) renders empty when missing.
var unknownBuckets = map[string]string{
	"albumartist": unknownArtist,
	"artist":      unknownArtist,
	"album":       unknownAlbum,
	"title":       unknownTitle,
	"genre":       unknownGenre,
	"authorsort":  unknownArtist,
	"author":      unknownArtist,
	"podcast":     unknownPodcast,
}

// filingFields are the fields an item's artist, album artist and album give.
var filingFields = []string{"albumartist", "artist", "album", "author", "authorsort", "podcast"}

// knownFields is the template vocabulary. A template referencing any other field
// is rejected at validation and render time so a typo fails loudly instead of
// silently dropping a segment.
var knownFields = map[string]bool{
	// Music.
	"albumartist": true, "artist": true, "album": true, "title": true,
	"genre": true, "ext": true, "track": true, "disc": true, "year": true,
	"composer": true,
	// Audiobook fields.
	"author": true, "authorsort": true, "series": true, "seq": true,
	"narrator": true, "subtitle": true, "asin": true, "edition": true,
	// Podcast fields.
	"podcast": true, "season": true, "episode": true, "pubdate": true,
}

// fieldVal is a template field that formats either as text or as a zero-paddable
// number.
type fieldVal struct {
	s     string
	n     int
	isNum bool
}

// empty reports whether the field has no value: an empty string, or a zero
// number (so {disc?} and {year?} drop when absent).
func (f fieldVal) empty() bool {
	if f.isNum {
		return f.n == 0
	}
	return f.s == ""
}

// maxPadWidth caps a {field:0N} width at what one path segment holds, since the segment
// is cut there anyway.
const maxPadWidth = maxSegmentBytes

func (f fieldVal) format(spec string) string {
	if !f.isNum {
		return f.s
	}
	if len(spec) > 0 && spec[0] == '0' {
		if width, err := strconv.Atoi(spec); err == nil {
			return fmt.Sprintf("%0*d", min(width, maxPadWidth), f.n)
		}
	}
	return strconv.Itoa(f.n)
}

// RenderRelPath renders an item's destination path relative to the library root
// using the profile's template for the item's media kind, sanitizing each path
// segment. Empty segments (a fully dropped conditional group between separators)
// collapse rather than leaving an empty directory.
func RenderRelPath(p Profile, item *model.ItemView) (string, error) {
	rel, _, err := renderRel(p, item)
	return rel, err
}

// renderRel is RenderRelPath, also naming the fields the path fell back on an unknown
// bucket for.
func renderRel(p Profile, item *model.ItemView) (string, map[string]bool, error) {
	buckets := map[string]bool{}
	rendered, err := renderWith(p.templateFor(item.Kind), itemFields(p, item), buckets)
	if err != nil {
		return "", nil, err
	}

	parts := strings.Split(rendered, "/")
	clean := make([]string, 0, len(parts))
	for _, raw := range parts {
		// A non-empty segment is kept even when it sanitizes to "_" (a title of only
		// illegal characters), so the file is never left nameless.
		if raw == "" {
			continue
		}
		clean = append(clean, sanitizeSegment(raw))
	}
	if len(clean) == 0 {
		return "", nil, waxerr.New(waxerr.CodeInvalid, "organize.RenderRelPath", "template produced an empty path")
	}
	return filepath.Join(clean...), buckets, nil
}

// itemFields builds the template vocabulary from an item view. String values are
// folded (separators neutralized) but not bucketed here, so a group-internal field
// stays genuinely empty and lets its group drop. A compilation files under the profile's
// compilation folder.
func itemFields(p Profile, item *model.ItemView) map[string]fieldVal {
	// Seed every known field empty so a template for another media kind can still
	// render a music item, dropping the unused fields' optional groups.
	f := make(map[string]fieldVal, len(knownFields))
	for name := range knownFields {
		f[name] = fieldVal{}
	}

	albumArtist := firstNonEmpty(item.AlbumArtist, item.Artist)
	if item.Compilation {
		albumArtist = p.compilationArtist(item.AlbumArtist)
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(item.DisplayPath)), ".")
	if ext == "" {
		ext = item.Codec
	}
	f["albumartist"] = fieldVal{s: foldField(albumArtist)}
	f["artist"] = fieldVal{s: foldField(firstNonEmpty(item.Artist, item.AlbumArtist))}
	f["album"] = fieldVal{s: foldField(item.Album)}
	f["title"] = fieldVal{s: foldField(item.Title)}
	f["genre"] = fieldVal{s: foldField(item.Genre)}
	f["composer"] = fieldVal{s: foldField(item.Composer)}
	f["ext"] = fieldVal{s: foldField(ext)}
	f["track"] = fieldVal{n: item.TrackNo, isNum: true}
	f["disc"] = fieldVal{n: item.DiscNo, isNum: true}
	f["year"] = fieldVal{n: item.Year, isNum: true}

	// Audiobook tokens. For a book the view's Artist is the author (COALESCE'd in
	// the read view), so author/authorsort derive from it.
	f["author"] = fieldVal{s: foldField(firstNonEmpty(item.Artist, item.AlbumArtist))}
	// {authorsort} renders the collation key (model.SortKey of the sort spelling, else the
	// author), lower-cased and without accents, for a custom layout that files books by
	// it; the native one uses {author}.
	f["authorsort"] = fieldVal{s: foldField(model.SortKey(firstNonEmpty(item.AuthorSort, item.Artist)))}
	f["series"] = fieldVal{s: foldField(item.Series)}
	f["seq"] = fieldVal{s: foldField(item.SeriesSeq)}
	f["narrator"] = fieldVal{s: foldField(item.Narrator)}
	f["subtitle"] = fieldVal{s: foldField(item.Subtitle)}
	f["asin"] = fieldVal{s: foldField(item.ASIN)}
	f["edition"] = fieldVal{s: foldField(item.Edition)}

	// Podcast tokens. For an episode, Album is the podcast title in the shared item
	// view and Title is the episode title.
	f["podcast"] = fieldVal{s: foldField(item.Album)}
	f["episode"] = fieldVal{s: foldField(item.Title)}
	f["season"] = fieldVal{n: item.Season, isNum: true}
	f["pubdate"] = fieldVal{s: pubDateField(item.PubDateNS)}
	return f
}

// pubDateField formats an episode publication time as YYYY-MM-DD for a path
// segment, or "" when undated (its optional group then drops).
func pubDateField(ns int64) string {
	if ns == 0 {
		return ""
	}
	return time.Unix(0, ns).UTC().Format("2006-01-02")
}

// renderTemplate renders a template string against a field set. The grammar:
//
//	{field}        substitute the field (required: an empty value renders its
//	               unknown bucket); {field:0N} zero-pads a number to N digits,
//	               at most 255.
//	{field?}       optional: an empty value renders nothing (no bucket).
//	<...>          a conditional group: rendered only when at least one field
//	               token inside resolves to a non-empty value; otherwise dropped.
//	               Groups may nest, up to 32 deep. Fields inside a group are
//	               implicitly optional.
//	\{ \} \< \> \\ a literal '{', '}', '<', '>', or '\'.
func renderTemplate(tmpl string, fields map[string]fieldVal) (string, error) {
	return renderWith(tmpl, fields, nil)
}

// renderWith is renderTemplate, noting in buckets (when not nil) each field rendered as
// its unknown bucket.
func renderWith(tmpl string, fields map[string]fieldVal, buckets map[string]bool) (string, error) {
	text, _, _, err := renderNodes(tmpl, 0, 0, fields, buckets)
	if err != nil {
		return "", err
	}
	return text, nil
}

// maxGroupDepth bounds how deep '<' groups nest. Each level is one frame of the
// renderer, and a layout has no use for more than a handful.
const maxGroupDepth = 32

// renderNodes renders from tmpl[i] until end (top level, depth 0) or the matching '>'
// (inside a group at depth). It returns the rendered text, whether any field token
// contributed a value (which decides a group's survival), and the next index.
func renderNodes(tmpl string, i, depth int, fields map[string]fieldVal, buckets map[string]bool) (string, bool, int, error) {
	inGroup := depth > 0
	var b strings.Builder
	anyVal := false
	for i < len(tmpl) {
		switch c := tmpl[i]; c {
		case '\\':
			if i+1 < len(tmpl) {
				b.WriteByte(tmpl[i+1])
				i += 2
				continue
			}
			b.WriteByte('\\')
			i++
		case '>':
			if inGroup {
				return b.String(), anyVal, i + 1, nil
			}
			b.WriteByte('>') // a stray '>' at top level is a literal
			i++
		case '<':
			if depth >= maxGroupDepth {
				return "", false, 0, waxerr.New(waxerr.CodeInvalid, "organize.render",
					fmt.Sprintf("'<' groups nest deeper than %d in template", maxGroupDepth))
			}
			inner, innerHas, ni, err := renderNodes(tmpl, i+1, depth+1, fields, buckets)
			if err != nil {
				return "", false, 0, err
			}
			i = ni
			if innerHas {
				b.WriteString(inner)
				anyVal = true
			}
		case '{':
			val, has, ni, err := renderField(tmpl, i, inGroup, fields, buckets)
			if err != nil {
				return "", false, 0, err
			}
			b.WriteString(val)
			anyVal = anyVal || has
			i = ni
		default:
			b.WriteByte(c)
			i++
		}
	}
	if inGroup {
		return "", false, 0, waxerr.New(waxerr.CodeInvalid, "organize.render", "unterminated '<' group in template")
	}
	return b.String(), anyVal, i, nil
}

// renderField parses and renders a {field[:spec][?]} token at tmpl[i]=='{'.
func renderField(tmpl string, i int, inGroup bool, fields map[string]fieldVal, buckets map[string]bool) (string, bool, int, error) {
	const op = "organize.render"
	rel := strings.IndexByte(tmpl[i:], '}')
	if rel < 0 {
		return "", false, 0, waxerr.New(waxerr.CodeInvalid, op, "unterminated '{' in template")
	}
	token := tmpl[i+1 : i+rel]
	next := i + rel + 1

	optional := strings.HasSuffix(token, "?")
	if optional {
		token = token[:len(token)-1]
	}
	name, spec, _ := strings.Cut(token, ":")
	fv, ok := fields[name]
	if !ok {
		return "", false, 0, waxerr.New(waxerr.CodeInvalid, op, "unknown template field {"+name+"}")
	}
	if fv.empty() {
		// An optional or group-internal field contributes nothing when empty. A
		// required top-level numeric still formats (0 -> "00"), and a required string
		// renders its unknown bucket.
		if optional || inGroup {
			return "", false, next, nil
		}
		if fv.isNum {
			return fv.format(spec), false, next, nil
		}
		if buckets != nil {
			buckets[name] = true
		}
		return unknownBuckets[name], false, next, nil
	}
	return fv.format(spec), true, next, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// validateTemplate checks a template parses (balanced groups/braces) and
// references only known fields, so a typo surfaces at profile-load time rather
// than at the first organize.
func validateTemplate(tmpl string) error {
	full := make(map[string]fieldVal, len(knownFields))
	for name := range knownFields {
		full[name] = fieldVal{s: "x"}
	}
	_, err := renderTemplate(tmpl, full)
	return err
}
