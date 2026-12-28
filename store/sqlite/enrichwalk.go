package sqlite

import (
	"slices"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// enrichWalk is what one enrichment phase walks, read by its queue and by
// CountEntitiesNeedingEnrichment alike: the tables its WHERE reads, the id it pages by,
// the WHERE with its values, and the exclusion rule it judges candidates by. A queue adds
// only the joins its columns need, so a queue and the count cannot disagree about what is
// due.
type enrichWalk struct {
	from, id string
	where    string
	args     []any
	rule     *query.Compiled
}

// page is the queue's statement: the next keyset page after afterID, joinArgs being the
// values its joins bind.
func (w enrichWalk) page(cols, joins string, joinArgs []any, afterID int64, limit int) (string, []any) {
	return `SELECT ` + cols + `
		FROM ` + w.from + joins + `
		WHERE ` + w.id + ` > ? AND ` + w.where + `
		ORDER BY ` + w.id + ` LIMIT ?`, slices.Concat(joinArgs, []any{afterID}, w.args, []any{limitOr(limit)})
}

// count is the statement counting the walk.
func (w enrichWalk) count() (string, []any) {
	return `SELECT COUNT(*) FROM ` + w.from + ` WHERE ` + w.where, w.args
}

// outside reads, as an AND term with its values, that the walk's rule does not name the
// item id; nothing when the walk has no rule.
func (w enrichWalk) outside(id string) (string, []any) {
	if w.rule == nil {
		return "", nil
	}
	return " AND " + notNamed(w.rule, id), w.rule.Args
}

// notNamed reads that rule does not name the item id, judged on that item alone. The rule
// reads the item view's aliases (pi, t, rg and the rest), which would shadow a statement's
// own, so id is read where only xi is bound and carried in through it.
func notNamed(rule *query.Compiled, id string) string {
	return `NOT EXISTS (SELECT 1 FROM playable_item xi WHERE xi.id = ` + id + `
		AND EXISTS (SELECT 1` + itemJoins + ` WHERE pi.id = xi.id AND (` + rule.Where + `)))`
}

// phaseWalk returns one phase's walk under opts, scoped to ids when they are not nil, the
// art backfills asking about slots. Under an exclusion rule the WHERE ends with a term
// true when a live item the rule does not name holds the entity: a track crediting the artist
// or an item it contributes to, a track of one of the group's albums or of the album, or the
// item itself. Last, so the rule is judged on the candidates a page reaches and nothing else.
//
// The item walks write +pi.kind to keep the planner off the kind index: read through it,
// every page sorted the whole kind before taking its hundred.
func phaseWalk(p model.EnrichPhase, opts model.EnrichQueueOptions, ids []int64, slots model.ArtSlots) (enrichWalk, error) {
	var w enrichWalk
	var outside func(*query.Compiled) (string, []any)
	item := func(id string) func(*query.Compiled) (string, []any) {
		return func(c *query.Compiled) (string, []any) { return notNamed(c, id), c.Args }
	}
	switch p {
	case model.EnrichPhaseArtist, model.EnrichPhaseArtistArt:
		due := notEnriched(model.EnrichArtistType, "a.id", opts)
		if p == model.EnrichPhaseArtistArt {
			due = artistArtNeededPredicate(slots, opts)
		}
		w = enrichWalk{from: "artist a", id: "a.id", where: enrichBacksFilter(enrichArtistBacksItems, ids) + ` AND ` + due}
		outside = func(c *query.Compiled) (string, []any) {
			return `(EXISTS (SELECT 1 FROM track t ` + liveMembers + ` WHERE (t.artist_id = a.id OR t.album_artist_id = a.id)
		AND ` + notNamed(c, "t.item_id") + `)
	OR EXISTS (SELECT 1 FROM item_contributor ic ` + liveCredits + ` WHERE ic.artist_id = a.id
		AND ` + notNamed(c, "ic.item_id") + `))`, slices.Concat(c.Args, c.Args)
		}
	case model.EnrichPhaseReleaseGroup, model.EnrichPhaseGroupArt:
		due := notEnriched(model.EnrichReleaseGroupType, "rg.id", opts)
		if p == model.EnrichPhaseGroupArt {
			due = groupArtNeededPredicate(slots, opts)
		}
		w = enrichWalk{from: "release_group rg", id: "rg.id", where: enrichBacksFilter(enrichRGBacksItems, ids) + ` AND ` + due}
		outside = func(c *query.Compiled) (string, []any) {
			return `EXISTS (SELECT 1 FROM album al JOIN track t ON t.album_id = al.id ` + liveMembers + `
		WHERE al.release_group_id = rg.id AND ` + notNamed(c, "t.item_id") + `)`, c.Args
		}
	case model.EnrichPhaseAlbumRelease, model.EnrichPhaseAlbumFacts, model.EnrichPhaseAlbumArt, model.EnrichPhaseAlbumFields:
		switch p {
		case model.EnrichPhaseAlbumRelease:
			w = enrichWalk{from: "album al JOIN release_group rg ON rg.id = al.release_group_id", id: "al.id",
				where: enrichBacksFilter(enrichAlbumBacksItems, ids) + ` AND (al.mbid IS NULL OR al.mbid = '') AND rg.mbid IS NOT NULL AND rg.mbid <> ''
		  AND ` + albumMatchEvidencePredicate("al") + `
		  AND ` + notEnriched(model.EnrichAlbumType, "al.id", opts)}
		case model.EnrichPhaseAlbumFacts:
			w = enrichWalk{from: "album al", id: "al.id",
				where: enrichBacksFilter(enrichAlbumBacksItems, ids) + ` AND COALESCE(al.mbid, '') <> ''
		  AND (` + albumLacksAValue + `) AND ` + notEnriched(enrichEntityAlbumFacts, "al.id", opts)}
		case model.EnrichPhaseAlbumArt:
			w = enrichWalk{from: "album al", id: "al.id",
				where: enrichBacksFilter(enrichAlbumBacksItems, ids) + ` AND ` + albumArtNeededPredicate(slots, opts)}
		default:
			w = enrichWalk{from: "album al", id: "al.id",
				where: `al.title <> '' AND ` + enrichBacksFilter(enrichAlbumBacksItems, ids) + `
		  AND (COALESCE(al.label,'') = '' OR al.year IS NULL)
		  AND ` + notEnriched(enrichEntityAlbumFields, "al.id", opts)}
		}
		outside = func(c *query.Compiled) (string, []any) {
			return `EXISTS (SELECT 1 FROM track t ` + liveMembers + ` WHERE t.album_id = al.id
		AND ` + notNamed(c, "t.item_id") + `)`, c.Args
		}
	case model.EnrichPhaseBook:
		w = enrichWalk{from: "book bk JOIN playable_item pi ON pi.id = bk.item_id", id: "bk.item_id",
			where: enrichBacksFilter(enrichBookLive, ids) + ` AND bk.mbid IS NOT NULL AND bk.mbid <> '' AND ` + notEnriched(model.EnrichBookType, "bk.item_id", opts)}
		outside = item("bk.item_id")
	case model.EnrichPhaseLyrics:
		w = enrichWalk{from: "playable_item pi JOIN track t ON t.item_id = pi.id", id: "pi.id",
			where: lyricsNeededPredicate + `
		  AND ` + notEnriched(enrichEntityLyrics, "pi.id", opts)}
		outside = item("pi.id")
	case model.EnrichPhaseTrackFields:
		w = enrichWalk{from: "playable_item pi JOIN track t ON t.item_id = pi.id", id: "pi.id",
			where: `+pi.kind = 'track' AND pi.state = 'present' AND pi.title <> ''
		  AND t.artist <> '' AND ` + trackFieldsVacancy + `
		  AND ` + notEnriched(enrichEntityFields, "pi.id", opts)}
		outside = item("pi.id")
	case model.EnrichPhaseBookFields:
		w = enrichWalk{from: "playable_item pi JOIN book bk ON bk.item_id = pi.id", id: "pi.id",
			where: `+pi.kind = 'book' AND pi.state = 'present' AND pi.title <> ''
		  AND (bk.author <> '' OR bk.asin <> '' OR bk.isbn <> '') AND ` + bookFieldsVacancy + `
		  AND ` + notEnriched(enrichEntityFields, "pi.id", opts)}
		outside = item("pi.id")
	default:
		return w, waxerr.New(waxerr.CodeInvalid, "store.phaseWalk", "no enrichment phase "+string(p))
	}
	scope, scopeArgs := enrichIDsFilter(w.id, ids)
	w.where, w.args = w.where+scope, scopeArgs
	if opts.Exclude != nil {
		c, err := compileEnrichExclusion(*opts.Exclude)
		if err != nil {
			return enrichWalk{}, err
		}
		term, args := outside(c)
		w.where, w.args, w.rule = w.where+` AND `+term, append(w.args, args...), c
	}
	return w, nil
}

// scopeIDs returns the ids scope lists for one phase's walk.
func scopeIDs(scope *model.EnrichScope, p model.EnrichPhase) []int64 {
	switch p {
	case model.EnrichPhaseArtist, model.EnrichPhaseArtistArt:
		return scope.ArtistIDs
	case model.EnrichPhaseReleaseGroup, model.EnrichPhaseGroupArt:
		return scope.ReleaseGroupIDs
	case model.EnrichPhaseAlbumRelease, model.EnrichPhaseAlbumFacts, model.EnrichPhaseAlbumArt, model.EnrichPhaseAlbumFields:
		return scope.AlbumIDs
	case model.EnrichPhaseBook:
		return scope.BookItemIDs
	case model.EnrichPhaseLyrics:
		return scope.LyricsItemIDs
	case model.EnrichPhaseTrackFields, model.EnrichPhaseBookFields:
		return scope.FieldsItemIDs
	}
	return nil
}

// CheckEnrichExclusion refuses a rule an enrichment pass cannot leave items out by
// (CodeInvalid): one over anything but items, one with a sort, a limit or an offset, one
// with no condition, one naming a field read per user, and one that does not compile.
func CheckEnrichExclusion(q query.Query) error {
	_, err := compileEnrichExclusion(q)
	return err
}

func compileEnrichExclusion(q query.Query) (*query.Compiled, error) {
	const op = "store.CheckEnrichExclusion"
	switch {
	case q.Entity == "":
		return nil, waxerr.New(waxerr.CodeInvalid, op, `an enrichment exclusion is a rule over items, and this one names no entity (want "entity": "items")`)
	case q.Entity != query.EntityItems:
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an enrichment exclusion is a rule over items, not "+string(q.Entity))
	case len(q.Sorts) > 0 || q.Limit != 0 || q.Offset != 0 || q.LimitMode != query.LimitCount || q.LimitSeed != 0:
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an enrichment exclusion takes no sort, limit or offset")
	case len(q.Conds()) == 0:
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an enrichment exclusion needs a condition")
	}
	c, err := query.Compile(q, tagFields{static: itemFields})
	if err != nil {
		return nil, err
	}
	if c.NeedsUser {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an enrichment exclusion cannot name a field read per user")
	}
	return c, nil
}
