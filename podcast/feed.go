// Package podcast parses RSS podcast feeds and OPML, then exposes the service for
// subscriptions, sync, downloads, transcripts, artwork, and retention. All remote
// I/O goes through internal/netsafe.
package podcast

import (
	"bytes"
	"encoding/xml"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/source"
	"github.com/colespringer/waxbin/waxerr"
)

// Go's encoding/xml matches an element by (namespace URI, local name) regardless
// of the prefix the feed chose, so the struct tags below qualify each extension
// element with its full namespace URI and read itunes:/podcast:/content: fields no
// matter the declared prefix:
//
//	itunes  http://www.itunes.com/dtds/podcast-1.0.dtd
//	podcast https://podcastindex.org/namespace/1.0
//	content http://purl.org/rss/1.0/modules/content/
//
// Feeds also declare these under other spellings, and some use the prefixes without
// declaring them, so nsReader rewrites each token's namespace onto the URI above first.
const (
	nsITunes  = "http://www.itunes.com/dtds/podcast-1.0.dtd"
	nsPodcast = "https://podcastindex.org/namespace/1.0"
	nsContent = "http://purl.org/rss/1.0/modules/content/"
)

// nsAliases maps a namespace's spellings, lowercased with the scheme, a leading "www."
// and a trailing slash dropped, to the URI the struct tags name. A bare prefix is what
// encoding/xml leaves as the namespace of a prefix the feed never declared. The GitHub
// addresses, on either branch and in their raw form, are where the Podcasting 2.0
// namespace lived before podcastindex.org, and some feeds still declare one of them.
var nsAliases = map[string]string{
	"itunes.com/dtds/podcast-1.0.dtd":                                                 nsITunes,
	"podcastindex.org/namespace/1.0":                                                  nsPodcast,
	"github.com/podcastindex-org/podcast-namespace/blob/main/docs/1.0.md":             nsPodcast,
	"github.com/podcastindex-org/podcast-namespace/blob/master/docs/1.0.md":           nsPodcast,
	"raw.githubusercontent.com/podcastindex-org/podcast-namespace/main/docs/1.0.md":   nsPodcast,
	"raw.githubusercontent.com/podcastindex-org/podcast-namespace/master/docs/1.0.md": nsPodcast,
	"purl.org/rss/1.0/modules/content":                                                nsContent,
	"itunes":                                                                          nsITunes,
	"podcast":                                                                         nsPodcast,
	"content":                                                                         nsContent,
}

// canonicalNS returns the URI the struct tags use for a namespace, or space unchanged.
func canonicalNS(space string) string {
	key := strings.ToLower(space)
	key = strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
	key = strings.TrimPrefix(key, "www.")
	if ns, ok := nsAliases[strings.TrimSuffix(key, "/")]; ok {
		return ns
	}
	return space
}

// nsReader passes a feed's tokens through with every element and attribute namespace
// rewritten by canonicalNS. An end element takes the name its start was given, since the
// permissive decoder repairs a tag left open by repeating its start's untranslated name,
// which would not pair with the rewritten start.
type nsReader struct {
	dec  *xml.Decoder
	open []xml.Name
}

func (r *nsReader) Token() (xml.Token, error) {
	tok, err := r.dec.Token()
	switch t := tok.(type) {
	case xml.StartElement:
		t.Name.Space = canonicalNS(t.Name.Space)
		for i := range t.Attr {
			t.Attr[i].Name.Space = canonicalNS(t.Attr[i].Name.Space)
		}
		r.open = append(r.open, t.Name)
		tok = t
	case xml.EndElement:
		if n := len(r.open); n > 0 {
			t.Name = r.open[n-1]
			r.open = r.open[:n-1]
		}
		tok = t
	}
	return tok, err
}

// rssDoc is the subset of an RSS 2.0 podcast feed WaxBin reads.
type rssDoc struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title          string              `xml:"title"`
	Link           string              `xml:"link"`
	Description    string              `xml:"description"`
	Language       string              `xml:"language"`
	ITunesAuthor   string              `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd author"`
	ManagingEditor string              `xml:"managingEditor"`
	ITunesExplicit string              `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd explicit"`
	ITunesImage    hrefImage           `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
	Image          rssImage            `xml:"image"`
	ITunesCategory repeated[itunesCat] `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd category"`
	PodcastGUID    string              `xml:"https://podcastindex.org/namespace/1.0 guid"`
	Funding        repeated[pcFunding] `xml:"https://podcastindex.org/namespace/1.0 funding"`
	Medium         string              `xml:"https://podcastindex.org/namespace/1.0 medium"`
	Persons        repeated[pcPerson]  `xml:"https://podcastindex.org/namespace/1.0 person"`
	Items          itemList            `xml:"item"`
}

type rssImage struct {
	URL string `xml:"url"`
}

type hrefImage struct {
	Href string `xml:"href,attr"`
}

type itunesCat struct {
	Text string `xml:"text,attr"`
}

type rssItem struct {
	Title             string                 `xml:"title"`
	Link              string                 `xml:"link"`
	Description       string                 `xml:"description"`
	ContentEncoded    string                 `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	ITunesSummary     string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd summary"`
	GUID              rssGUID                `xml:"guid"`
	PubDate           string                 `xml:"pubDate"`
	Enclosure         rssEnclosure           `xml:"enclosure"`
	ITunesDuration    string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
	ITunesEpisode     string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd episode"`
	ITunesSeason      string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd season"`
	ITunesEpisodeType string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd episodeType"`
	ITunesExplicit    string                 `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd explicit"`
	ITunesImage       hrefImage              `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image"`
	Transcripts       repeated[pcTranscript] `xml:"https://podcastindex.org/namespace/1.0 transcript"`
	Chapters          pcChapters             `xml:"https://podcastindex.org/namespace/1.0 chapters"`
	Persons           repeated[pcPerson]     `xml:"https://podcastindex.org/namespace/1.0 person"`
	Soundbites        repeated[pcSoundbite]  `xml:"https://podcastindex.org/namespace/1.0 soundbite"`
}

type rssGUID struct {
	Value       string `xml:",chardata"`
	IsPermaLink string `xml:"isPermaLink,attr"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type pcTranscript struct {
	URL      string `xml:"url,attr"`
	Type     string `xml:"type,attr"`
	Language string `xml:"language,attr"`
}

type pcChapters struct {
	URL  string `xml:"url,attr"`
	Type string `xml:"type,attr"`
}

type pcFunding struct {
	URL     string `xml:"url,attr"`
	Message string `xml:",chardata"`
}

type pcPerson struct {
	Name  string `xml:",chardata"`
	Role  string `xml:"role,attr"`
	Group string `xml:"group,attr"`
	Img   string `xml:"img,attr"`
	Href  string `xml:"href,attr"`
}

type pcSoundbite struct {
	StartTime string `xml:"startTime,attr"`
	Duration  string `xml:"duration,attr"`
	Title     string `xml:",chardata"`
}

// ParseFeed parses an RSS 2.0 podcast feed (iTunes + Podcasting 2.0 extensions)
// into a normalized model.Feed. It tolerates unknown elements and namespaces and
// only fails on XML that is not a recognizable RSS document, with
// source.ReasonNotAFeed. Its text is held to the bounds in caps.go, and it decodes at
// most MaxEpisodesPerFeed items and MaxPersons of any other repeated tag, counting the
// items past the bound in EpisodesDropped, so a hostile feed costs memory and index
// space only up to them.
func ParseFeed(data []byte) (*model.Feed, error) {
	const op = "podcast.ParseFeed"
	var doc rssDoc
	raw := xml.NewDecoder(bytes.NewReader(data))
	// Some feeds declare non-UTF-8 charsets or include stray entities; be permissive
	// rather than rejecting an otherwise-parseable feed.
	raw.Strict = false
	raw.CharsetReader = charsetPassthrough
	dec := xml.NewTokenDecoder(&nsReader{dec: raw})
	dec.Strict = false
	if err := dec.Decode(&doc); err != nil {
		return nil, &waxerr.Error{Code: waxerr.CodeInvalid, Op: op, Err: err, Reason: source.ReasonNotAFeed}
	}
	ch := doc.Channel
	if strings.TrimSpace(ch.Title) == "" && len(ch.Items.items) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "not a recognizable RSS podcast feed").WithReason(source.ReasonNotAFeed)
	}

	feed := &model.Feed{
		Title:       strings.TrimSpace(ch.Title),
		Author:      firstNonEmpty(strings.TrimSpace(ch.ITunesAuthor), strings.TrimSpace(ch.ManagingEditor)),
		Description: strings.TrimSpace(ch.Description),
		Link:        strings.TrimSpace(ch.Link),
		Language:    strings.TrimSpace(ch.Language),
		Explicit:    parseExplicit(ch.ITunesExplicit),
		// The medium is stored as published (lowercased, no whitelist): the vocabulary
		// is open-ended and a client filters on the string.
		Medium:   strings.ToLower(strings.TrimSpace(ch.Medium)),
		GUID:     strings.TrimSpace(ch.PodcastGUID),
		ImageURL: firstNonEmpty(strings.TrimSpace(ch.ITunesImage.Href), strings.TrimSpace(ch.Image.URL)),
		Persons:  normalizePersons(ch.Persons.list),
	}
	if cats := ch.ITunesCategory.list; len(cats) > 0 {
		feed.Category = strings.TrimSpace(cats[0].Text)
	}
	// A feed may list several funding tags; keep the first that carries a URL (a
	// tag without one has nothing to link to).
	for _, f := range ch.Funding.list {
		if u := strings.TrimSpace(f.URL); u != "" {
			feed.FundingURL = u
			feed.FundingMessage = strings.TrimSpace(f.Message)
			break
		}
	}

	feed.Episodes = make([]model.FeedEpisode, 0, len(ch.Items.items))
	for i := range ch.Items.items {
		feed.Episodes = append(feed.Episodes, normalizeItem(&ch.Items.items[i]))
	}
	feed.EpisodesDropped = ch.Items.dropped
	capFeed(feed)
	return feed, nil
}

// normalizeItem converts a parsed RSS item into a normalized FeedEpisode.
func normalizeItem(it *rssItem) model.FeedEpisode {
	published, precision := parsePubDate(it.PubDate)
	ep := model.FeedEpisode{
		GUID:             strings.TrimSpace(it.GUID.Value),
		Title:            strings.TrimSpace(it.Title),
		Description:      firstNonEmpty(strings.TrimSpace(it.ContentEncoded), strings.TrimSpace(it.Description), strings.TrimSpace(it.ITunesSummary)),
		Link:             strings.TrimSpace(it.Link),
		PubDateNS:        published,
		PubDatePrecision: precision,
		Season:           atoiSafe(it.ITunesSeason),
		EpisodeNo:        atoiSafe(it.ITunesEpisode),
		EpisodeType:      normalizeEpisodeType(it.ITunesEpisodeType),
		DurationMS:       parseDurationMS(it.ITunesDuration),
		Explicit:         parseExplicit(it.ITunesExplicit),
		EnclosureURL:     strings.TrimSpace(it.Enclosure.URL),
		EnclosureType:    strings.TrimSpace(it.Enclosure.Type),
		EnclosureSize:    atoi64Safe(it.Enclosure.Length),
		ImageURL:         strings.TrimSpace(it.ITunesImage.Href),
		ChaptersURL:      strings.TrimSpace(it.Chapters.URL),
		Persons:          normalizePersons(it.Persons.list),
		Soundbites:       normalizeSoundbites(it.Soundbites.list),
	}
	ep.Year = yearOf(ep.PubDateNS)
	if t := pickTranscript(it.Transcripts.list); t != nil {
		ep.TranscriptURL = strings.TrimSpace(t.URL)
		ep.TranscriptType = strings.TrimSpace(t.Type)
	}
	return ep
}

// pickTranscript chooses one transcript among a feed item's <podcast:transcript>
// tags, preferring machine-friendly formats (JSON, then SRT/VTT) over HTML.
func pickTranscript(ts []pcTranscript) *pcTranscript {
	if len(ts) == 0 {
		return nil
	}
	rank := func(t string) int {
		switch {
		case strings.Contains(t, "json"):
			return 0
		case strings.Contains(t, "srt"), strings.Contains(t, "vtt"):
			return 1
		case strings.Contains(t, "plain"), strings.Contains(t, "text"):
			return 2
		default:
			return 3
		}
	}
	best := -1
	bestRank := 99
	for i := range ts {
		if strings.TrimSpace(ts[i].URL) == "" {
			continue
		}
		if r := rank(strings.ToLower(ts[i].Type)); r < bestRank {
			best, bestRank = i, r
		}
	}
	if best < 0 {
		return nil
	}
	return &ts[best]
}

// normalizePersons converts <podcast:person> tags into feed credits, in feed
// order. A nameless tag is skipped (a credit without a person); role and group
// are lowercased for stable matching, and an absent role stays "" rather than
// being defaulted (the spec default reads as "host", left to consumers).
func normalizePersons(ps []pcPerson) []model.FeedPerson {
	if len(ps) == 0 {
		return nil
	}
	out := make([]model.FeedPerson, 0, len(ps))
	for i := range ps {
		name := strings.TrimSpace(ps[i].Name)
		if name == "" {
			continue
		}
		out = append(out, model.FeedPerson{
			Name:  name,
			Role:  strings.ToLower(strings.TrimSpace(ps[i].Role)),
			Group: strings.ToLower(strings.TrimSpace(ps[i].Group)),
			Img:   strings.TrimSpace(ps[i].Img),
			Href:  strings.TrimSpace(ps[i].Href),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeSoundbites converts <podcast:soundbite> tags into clip windows, in
// feed order. startTime/duration are decimal seconds, converted to whole
// milliseconds. A malformed entry (unparseable numbers, a negative start, or a
// nonpositive duration) is dropped rather than stored as a bogus span, the same
// drop-malformed-entries policy parseChapterDoc applies to a negative chapter
// start.
func normalizeSoundbites(sbs []pcSoundbite) []model.FeedSoundbite {
	if len(sbs) == 0 {
		return nil
	}
	// ParseFloat accepts "inf" and "nan" without error; the bound rejects inf and the
	// IsNaN checks reject nan, which passes every ordered comparison.
	out := make([]model.FeedSoundbite, 0, len(sbs))
	for i := range sbs {
		start, serr := strconv.ParseFloat(strings.TrimSpace(sbs[i].StartTime), 64)
		dur, derr := strconv.ParseFloat(strings.TrimSpace(sbs[i].Duration), 64)
		if serr != nil || derr != nil || math.IsNaN(start) || math.IsNaN(dur) ||
			start < 0 || dur <= 0 || start > maxFeedSeconds || dur > maxFeedSeconds {
			continue
		}
		out = append(out, model.FeedSoundbite{
			StartMS:    int64(start * 1000),
			DurationMS: int64(dur * 1000),
			Title:      strings.TrimSpace(sbs[i].Title),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// pubDateLayouts are the date formats podcast feeds use, less the weekday, tried in order.
// Only numeric-offset forms are listed: Go's time.Parse cannot resolve a named abbreviation
// like EST/PST that is not the process's local zone and silently fabricates a zero offset,
// so a named-zone value is instead rewritten to a numeric offset (replaceTZAbbrev) before
// parsing.
var pubDateLayouts = []string{
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04 -0700",
	"2 Jan 06 15:04:05 -0700",
	"2 Jan 06 15:04 -0700",
	"2 January 2006 15:04:05 -0700",
	"2 January 2006 15:04 -0700",
	"2006-01-02T15:04:05Z07:00", // ISO 8601 (some feeds use it)
}

// pubDayLayouts are the same dates with no zone or no time, which leaves the day.
var pubDayLayouts = []string{
	"2 Jan 2006 15:04:05",
	"2 Jan 2006 15:04",
	"2 Jan 2006",
	"2 Jan 06 15:04:05",
	"2 Jan 06 15:04",
	"2 Jan 06",
	"2 January 2006 15:04:05",
	"2 January 2006 15:04",
	"2 January 2006",
	"2006-01-02T15:04:05",
	time.DateTime,
	time.DateOnly,
}

// tzOffsets maps the common English timezone abbreviations feeds use to their
// numeric offsets, so a named-zone pubDate resolves to the correct instant instead
// of Go's fabricated +0000. CST/MST resolve to the US zones (the dominant podcast
// case).
var tzOffsets = map[string]string{
	"UT": "-0000", "GMT": "-0000", "UTC": "-0000", "Z": "-0000",
	"EST": "-0500", "EDT": "-0400", "CST": "-0600", "CDT": "-0500",
	"MST": "-0700", "MDT": "-0600", "PST": "-0800", "PDT": "-0700",
}

// parsePubDate parses an RSS pubDate into unix nanoseconds and how closely they are known,
// returning 0 when it is empty or unparseable (an undated episode sorts last rather than
// erroring). A time whose zone is missing or unknown is read as UTC and known to its day.
func parsePubDate(s string) (int64, model.DatePrecision) {
	// The weekday says nothing the date does not, and feeds spell it out or have it wrong.
	if _, rest, ok := strings.Cut(s, ","); ok {
		s = rest
	}
	s = strings.TrimSpace(s)
	zoned := s
	if repl, ok := replaceTZAbbrev(s); ok {
		zoned = repl
	}
	if ns, ok := tryLayouts(pubDateLayouts, zoned); ok {
		return ns, model.DateExact
	}
	if ns, ok := tryLayouts(pubDayLayouts, s); ok {
		return ns, model.DateToDay
	}
	if i := strings.LastIndexByte(s, ' '); i > 0 {
		if ns, ok := tryLayouts(pubDayLayouts, s[:i]); ok {
			return ns, model.DateToDay
		}
	}
	return 0, model.DateExact
}

func tryLayouts(layouts []string, s string) (int64, bool) {
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixNano(), true
		}
	}
	return 0, false
}

// replaceTZAbbrev rewrites a date string whose last space-separated token is a known
// timezone abbreviation into one with the equivalent numeric offset.
func replaceTZAbbrev(s string) (string, bool) {
	i := strings.LastIndexByte(s, ' ')
	if i < 0 {
		return "", false
	}
	off, ok := tzOffsets[strings.ToUpper(s[i+1:])]
	if !ok {
		return "", false
	}
	return s[:i+1] + off, true
}

func yearOf(ns int64) int {
	if ns == 0 {
		return 0
	}
	return time.Unix(0, ns).UTC().Year()
}

// maxFeedSeconds bounds a time a feed states in seconds: far past any real episode, and
// far enough inside int64 that the millisecond conversion cannot overflow.
const maxFeedSeconds = 1 << 40

// parseDurationMS parses an itunes:duration: plain seconds ("3600"), or a colon
// form H:MM:SS / MM:SS. Whole-second precision (a feed value) is enough, so each
// colon-separated field is floored to whole seconds before the base-60 fold. A
// negative, infinite or out-of-range value reads as unknown (0), like a malformed one.
func parseDurationMS(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if !strings.Contains(s, ":") {
		// NaN fails f > 0, and inf fails the bound.
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 && f <= maxFeedSeconds {
			return int64(f * 1000)
		}
		return 0
	}
	var secs int64
	for p := range strings.SplitSeq(s, ":") {
		// Floor a fractional seconds field ("05.5" -> "05") before parsing.
		field := strings.TrimSpace(p)
		if dot := strings.IndexByte(field, '.'); dot >= 0 {
			field = field[:dot]
		}
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil || n < 0 || n > maxFeedSeconds {
			return 0
		}
		// Checked at every step, so a long chain of fields cannot overflow the fold.
		if secs = secs*60 + n; secs > maxFeedSeconds {
			return 0
		}
	}
	return secs * 1000
}

func normalizeEpisodeType(s string) model.EpisodeType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "trailer":
		return model.EpisodeTrailer
	case "bonus":
		return model.EpisodeBonus
	default:
		return model.EpisodeFull
	}
}

// parseExplicit reads an iTunes explicit flag ("yes"/"true"/"explicit" are true).
func parseExplicit(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "true", "explicit", "1":
		return true
	default:
		return false
	}
}

func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

func atoi64Safe(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// charsetPassthrough lets the XML decoder accept a declared non-UTF-8 charset by
// reading the bytes as-is. WaxBin targets UTF-8 feeds; this avoids a hard failure
// on a mislabeled-but-actually-UTF-8 document rather than transcoding (which would
// pull in a charset dependency).
func charsetPassthrough(_ string, input io.Reader) (io.Reader, error) {
	return input, nil
}
