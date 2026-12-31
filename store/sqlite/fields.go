package sqlite

import (
	"context"
	"path/filepath"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// itemArtistIDExpr / itemAlbumArtistIDExpr resolve an item's effective artist /
// album-artist entity id, COALESCEing the book author so an audiobook carries its
// author where a track carries its artist. Both the artist facet specs
// (facetSpecFor) and the artist_pid/album_artist_pid query fields consume the
// same expression, so a facet bucket's EntityPID and a pid filter can never
// disagree about which entity an item belongs to.
const (
	itemArtistIDExpr      = "COALESCE(t.artist_id, bk.author_id)"
	itemAlbumArtistIDExpr = "COALESCE(t.album_artist_id, bk.author_id)"
)

// eachEditionValue is the field of a column holding an album's values joined as
// model.JoinEditionValues joins them. A rule is asked of each, and of the whole as it is shown.
func eachEditionValue(expr string) query.Column {
	return query.Column{Expr: expr, Kind: query.KindText, Each: &query.SetColumn{
		Sub:       `SELECT 1 FROM json_each('[' || json_quote(` + expr + `) || ',' || replace(json_quote(` + expr + `), '; ', '","') || ']') evq WHERE 1=1`,
		ValueExpr: "evq.value",
	}}
}

// itemYearExpr is an item's effective release year: a track's, else a book's, else an
// episode's (derived from its pub date). Shared by the year field, itemViewCols, and
// the by-year spec so they cannot disagree; newest orders by playable_item.release_year,
// the same year without the episode's, which db verify checks. The year facet
// deliberately does not use it; see GroupYear.
const itemYearExpr = "COALESCE(t.year, bk.year, ep.year)"

// itemDateExpr is the release date an item's year is of (model.ItemView.Date), empty for none and for
// an episode, whose date the published field reads.
const itemDateExpr = "COALESCE(NULLIF(t.date,''), bk.date, '')"

// itemDatedExpr is itemDateExpr for a rule, NULL for none as the year is, so a comparison leaves an
// undated item out. Empty text would come before every date.
const itemDatedExpr = "COALESCE(NULLIF(t.date,''), NULLIF(bk.date,''))"

// archiveReasonExpr is an item's archive reason, shared by the field and itemViewCols:
// the stored one, except that an item the trash archived reads purge once no active trash
// entry restores it. That half is read rather than stored, so a path that drops or
// restores journal rows has nothing of its own to keep true.
const archiveReasonExpr = `CASE WHEN pi.archive_reason = 'trash' AND NOT ` + inTrashExpr + `
	THEN 'purge' ELSE pi.archive_reason END`

// inTrashExpr is whether an active trash entry restores the item pi.
const inTrashExpr = `EXISTS (SELECT 1 FROM trash_item tiq
	JOIN trash tq ON tq.id = tiq.trash_id WHERE tiq.item_pid = pi.pid AND tq.restored_at IS NULL)`

// itemArtSlotExpr selects the art_map entity_type slot an item's own art lives
// under. Tracks and books both store item art under the 'track' slot (the shared
// attachArtTx path treats the entity id as the playable_item id), but an
// episode's cover attaches under 'episode' (attachEntityArtUnlessLockedTx(...,
// model.ArtEpisode, itemID, ...) on download). Any read predicate probing item-own art must switch
// the slot by kind through this expression; a track-only predicate would read 0
// for every covered episode.
const itemArtSlotExpr = "CASE WHEN pi.kind='episode' THEN 'episode' ELSE 'track' END"

// The value-side lowering subqueries behind the entity-handle query fields: each
// resolves one caller-supplied pid to the internal id the item row carries, and is
// emitted where the value's placeholder would otherwise go (query.Column.ValueSub).
// Each holds exactly one ?, which binds the pid; the SQL around it is constant, so
// no caller text ever reaches the statement.
const (
	artistIDByPIDSub       = "(SELECT apq.id FROM artist apq WHERE apq.pid = ?)"
	albumIDByPIDSub        = "(SELECT albq.id FROM album albq WHERE albq.pid = ?)"
	releaseGroupIDByPIDSub = "(SELECT rgq.id FROM release_group rgq WHERE rgq.pid = ?)"
	podcastIDByPIDSub      = "(SELECT podq.id FROM podcast podq WHERE podq.pid = ?)"
	seriesIDByPIDSub       = "(SELECT srsq.id FROM series srsq WHERE srsq.pid = ?)"
)

// libraryMemberSub selects the items with a file in the libraries the compiled condition
// names, through every edge, so an item counts in its alternates' libraries as well as
// its primary's. primaryLibraryMemberSub reads the primary edge alone: the library
// ItemView.LibraryPID shows and a change row carries, one per item.
const (
	libraryMemberHead = `SELECT lfe.item_id FROM library lfl
	JOIN file lff ON lff.library_id = lfl.id JOIN item_file lfe ON lfe.file_id = lff.id`
	libraryMemberSub        = libraryMemberHead + ` WHERE lfl.pid`
	primaryLibraryMemberSub = libraryMemberHead + ` AND lfe.role = 'primary' WHERE lfl.pid`
)

// itemFields whitelists the logical fields a query over items/tracks may
// reference, mapping each to a column expression in the items SELECT (aliases:
// pi=playable_item, t=track, bk=book, srs=series, f=primary file, ps=the current
// user's play_state). A field absent here is rejected by the compiler, which is
// what keeps untrusted names out of SQL. The map holds one entry per column; the
// alternate spellings the engine also accepts are copied in by the init below, from
// model.QueryFieldAliases.
//
// The artist/album_artist/album/genre/year columns COALESCE the track values with
// the book's author/series/year and the podcast's title, mirroring itemViewCols, so
// a filter or sort over the items entity matches a book or episode by the same
// values the row displays (e.g. `--artist Tolkien` or `--year 1937` finds an
// audiobook; `--album "My Show"` finds its episodes). The track-only entity
// excludes books/episodes via entityPredicate, so for it these still resolve to the
// track columns.
//
// artist, album_artist, genre, composer and each role behind a track (lyricist, producer and the
// rest of model.CreditRoles) show several names as one text where an item has several. A condition
// on a name is asked of each (nameColumn), under the key the catalog files it by, so `genre is
// Rock` finds "Rock; Dub" and not "Punk Rock", and `artist is Queen` finds "Queen feat. David
// Bowie". A value naming several asks for all of them, or for the text as it stands, and one naming
// nothing, an empty one or a filler, for the text alone. contains, startsWith and endsWith look
// within one genre or composer at a time; of a credit they read the text beside the names, which
// holds more than those ("feat."). Sorting, presence and the ordered operators read the text.
//
// The user-state fields (starred, rating, play_count, and the rest) read the ps
// alias and carry NeedsUser. When a query references one, the compiler sets
// Compiled.NeedsUser and the store binds the current user's play_state with a LEFT
// JOIN (see userStateJoin). The LEFT join keeps unplayed and unrated items visible,
// so `played is 0`, `rating isMissing`, and "never play disliked" all work.
//
// The two groups handle NULL differently, which changes how you query them.
//
// play_count, played, finished, starred, and position_ms coalesce a missing
// play_state row to 0 (unplayed). That is what lets `played is 0`, `play_count is 0`,
// and `starred is 0` match an item with no row, which is how you ask for "unplayed".
// The tradeoff is that these expressions are never NULL, so isMissing and isPresent
// are useless on them (isMissing never matches, isPresent always does). Use `is 0`
// or `gt 0`.
//
// position_ms is the in-progress predicate: `position_ms gt 0` with `finished is 0`,
// which excludes a finished item whose position was never reset. It reads on the clock the
// item plays by, so one ahead of a trimmed track's start is 0.
//
// rating, last_played, and last_progress stay raw NULL, so isMissing and isPresent do
// work there: an unrated, never-played, or never-touched item reads NULL. Write "never
// play disliked" as `rating isMissing OR rating gt N`. A plain `rating lte N` drops
// unrated items, since a comparison against NULL is never true. The relative-time
// operators follow the same contract: `last_played notInTheLast <window>` matches NULL
// ("not played in 30 days" includes never-played), while `inTheLast` never matches NULL.
//
// last_progress is the wider of the two playback stamps: a play moves both, while a
// progress checkpoint moves only this one, so a checkpointed-but-never-played item
// reads NULL for last_played and non-NULL here. A star or a rating moves neither (they
// move updated_at), which is what makes last_progress the ordering key for "where was I".
//
// The entity-handle fields filter by normalized-entity identity instead of display
// text, so a facet drilldown can query by the bucket's EntityPID. There are thirteen,
// and they split three ways: artist_pid, album_artist_pid, album_pid,
// release_group_pid, podcast_pid, and series_pid are scalar columns lowered on the
// value side; genre_pid, credit_artist_pid, author_pid, narrator_pid, and
// playlist_pid are set fields, over item_genre, item_contributor (one role each, see
// contributorPIDColumn), and playlist_item, because those dimensions hold many rows
// per item (the paragraphs below say why they stay set fields); and library and
// primary_library are member columns (query.MemberColumn) over the file edges, the
// first through every edge, since an item with a copy in another library belongs to
// that library too, and the second through the primary edge alone.
//
// The two library fields answer different questions, and the view and the change log
// side with the second. `library is B` is what is in B: an item whose primary sits in A
// matches through its copy in B, which is what a host serving B to a device wants,
// since it can play the copy. `primary_library is B` is what is placed in B: that item
// does not match, because ItemView.LibraryPID and Change.LibraryPID both read the
// primary file's library and say A. A host that shows each item once under its
// library, or grants a reader one library, filters by primary_library, so that its
// facet buckets, scoped counts and listing pages agree with the LibraryPID it checks
// per item. The primaryLibrary facet is the matching dimension. Organize and delete,
// whose unit is the whole item, take primary_library alone and refuse library
// (Library.PlanOrganize, Library.PlanDelete).
//
// The artist exprs share itemArtistIDExpr/itemAlbumArtistIDExpr with the facet specs,
// so a facet bucket's EntityPID and a pid filter can never disagree (a book matches by
// its author, like the artist facet). album_pid and release_group_pid are track-only
// (NULL for books/episodes), podcast_pid is episode-only, series_pid is NULL but for a
// book in a series, and library matches the library of any of the item's files (none
// for a fileless item, so `library isMissing` matches undownloaded episodes, and so
// does `primary_library isMissing`: an item with any file has a primary, see
// model.ItemFileRef.Role). release_group_pid reads the album joined by itemJoins, so
// it is additionally NULL for a track whose album carries no release group:
// isMissing there covers all three of no album, no release group, and not a track.
//
// Value-side lowering (query.Column.ValueSub) means the compiled column is the item
// row's internal id and the caller's pid is resolved by a subquery on the other side
// of the comparison. Doing it the other way round, a per-row correlated subquery
// projecting each item's pid, forced a full scan and one pid lookup per row.
// Lowering resolves the pid once per query and lets the planner
// use the id column's index where one exists: podcast_pid seeks episode_podcast,
// album_pid seeks track_album_id and series_pid book_series, so they narrow the outer
// loop and cost O(matches).
// library and primary_library get the same from their member form: the subquery seeks
// file_library once and the items are reached by rowid. The lowered scalar form the
// primary field could have taken (f.library_id against the pid's id) scans
// playable_item instead, since the primary edge is reached from the item side.
//
// artist_pid, album_artist_pid, and release_group_pid still scan playable_item; what
// they gain from lowering is N pid lookups collapsing to one, not an indexed seek.
// The artist pair scan because their COALESCE across track and book has no single
// index. release_group_pid scans despite the joined alb alias looking indexed: the
// plan is SCAN pi with a per-row alb probe, and a plan line naming album_rg is that
// probe, not a narrowing drive. Only
// is/isNot/in/notIn/isPresent/isMissing are accepted on a lowered field, sorting by one
// is rejected, and isNot against a pid no entity holds matches nothing, because the
// lowered value is NULL. See Column.ValueSub.
//
// The indexed seeks above are `is` and `in` only. `in` seeks the same index `is` does
// at every arity, including one, and an empty list matches nothing. notIn is an
// anti-join and scans at any arity, on every one of these, so a deny-list costs
// O(catalog) even on podcast_pid and the library pair.
//
// in and notIn are not complements over an item with no handle at all. notIn keeps
// such a row, so `library notIn [every root]` returns every fileless item (an
// undownloaded episode) while `library in [every root]` returns none, and
// primary_library behaves the same. That is the deny-list contract a stale entry needs;
// see query.Column.ValueSub. A caller scoping visibility by library has to decide what a
// fileless item means to it.
//
// genre_pid, the three contributor fields, and playlist_pid stay set fields
// (set-field semantics: isNot is a deny-list, ordered operators are rejected) and are
// deliberately not converted. Their EXISTS correlates on pi.id whatever side the
// value sits, so lowering would save the per-row join but not the scan, and it would
// need a second lowering mechanism on SetColumn for no plan change. playlist_pid has
// no scalar form to lower to at all: an item carries no playlist id column.
//
// playlist_pid matches static playlist membership only. A smart playlist stores no
// playlist_item rows, so its pid never matches, which is also what keeps the field
// non-recursive: a smart rule can reference a playlist without a rule ever evaluating
// a rule. Matching nothing for a wrong-kind pid is this family's existing contract,
// the same one stated above for a pid no entity holds. A compiler check is not
// available, since query.Compile is storage-agnostic by design (see query/query.go)
// and the value is an untyped any, so checking would mean a database round trip
// inside the query layer. There is no CLI flag to check in either: like album_mbid,
// this reaches users through --rule and smart playlists. A consumer building a rule
// editor should offer only static playlists in its picker.
//
// isNot and notIn are the deny-list here, inherited from set-field semantics, so an
// item in no playlist matches `playlist_pid isNot P`. That is exactly the shape
// "tracks not in my Archive list" needs.
//
// isPresent and isMissing are catalog-wide, not caller-scoped. They compile to
// EXISTS/NOT EXISTS over the whole playlist_item table, so on a multi-user catalog
// `playlist_pid isPresent` is true for an item sitting only in another user's private
// playlist, and isMissing excludes it. The usability trap is the sharper edge: "tracks
// I have not filed anywhere" is a natural rule and this is not it. The owner-scoped
// form is `playlist_pid notIn [the caller's playlist pids]`, which already works and
// puts the visibility decision where the caller's grants live.
//
// The field is not owner-scoped where the playlist facet is. Scoping it would need the
// user at query.Compile time, but fieldMapFor takes no user and all four callers
// compile before resolving one; threading it in would make every compiled query
// user-dependent and break faceting on a read-only catalog that never ran
// ensureDefaultUser (store.go). A pid is an unguessable ULID, so a pid-targeted filter
// leaks nothing a caller does not already hold.
//
// A rule referencing playlist_pid changes membership when the *referenced* playlist
// changes, which bumps that playlist's updated_at and emits its delta, never the smart
// playlist's. A consumer memoizing a smart playlist's membership on its own UpdatedAt
// was already unsound (a `starred is 1` rule changes membership on a star with no
// playlist write at all); this is one more way.
//
// has_art and has_lyrics are presence probes: EXISTS lowered to 0/1, never NULL,
// so like play_count the presence ops are useless on them; use `is 0` / `is 1`.
// has_art covers only the item's own front cover, through the kind-switched art
// slot (itemArtSlotExpr). Chain-inherited album/artist art reads 0 on purpose,
// since the field exists to find items missing their own cover.
//
// explicit and podcast_explicit are advisory-flag probes, the item's own (a track's or an
// episode's) and its show's. Both COALESCE to 0, so a book reads 0; use `is 0` / `is 1`.
// advisory is the item's own as text, 'explicit', 'clean' or empty, and agrees with explicit.
// They stay separate because the feed parser reads the channel and item
// <itunes:explicit> independently with no inheritance, and a show routinely marks
// itself once and leaves every episode unmarked. A restricted browse is therefore
// `explicit is 0 AND podcast_explicit is 0`.
var itemFields = query.FieldMap{
	"pid":          {Expr: "pi.pid", Kind: query.KindText},
	"kind":         {Expr: "pi.kind", Kind: query.KindText},
	"state":        {Expr: "pi.state", Kind: query.KindText},
	"title":        {Expr: "pi.title", Kind: query.KindText},
	"sort_key":     {Expr: "pi.sort_key", Kind: query.KindText},
	"added":        {Expr: "pi.created_at", Kind: query.KindTime},
	"updated_at":   {Expr: "pi.updated_at", Kind: query.KindTime},
	"artist":       nameColumn("COALESCE(NULLIF(t.artist,''), bk.author, pod.title, '')", creditWays, true, creditRows("artist")),
	"album_artist": nameColumn("COALESCE(NULLIF(t.album_artist,''), bk.author, pod.title, '')", creditWays, true, creditRows("album_artist"), filedRows),
	"album":        {Expr: "COALESCE(NULLIF(t.album,''), srs.name, pod.title, '')", Kind: query.KindText},
	"podcast":      {Expr: "COALESCE(pod.title, '')", Kind: query.KindText},
	"genre":        nameColumn("COALESCE(NULLIF(t.genre,''), bk.genre, '')", oneWay(identity.SplitGenres, identity.MatchKey), false, genreRows),
	// What archived an item (model.ArchiveReason), '' unless it is archived.
	"archive_reason": {Expr: archiveReasonExpr, Kind: query.KindText},
	// composer_sort and author_sort read the keys beside the spellings the item view
	// shows, so a sorted list collates (and an item with no spelling sorts by its name);
	// never NULL, '' for the kinds that lack them. album_sort reads the key of the album
	// the album field names (a book's series, an episode's show), and title_sort is the
	// sort_key alias (model.QueryFieldAliases).
	"album_sort":    {Expr: "COALESCE(alb.sort_key, srs.sort_key, pod.sort_key, '')", Kind: query.KindText},
	"composer":      nameColumn("COALESCE(t.composer,'')", oneWay(identity.SplitCredits, identity.NameKey), false, composerRows),
	"composer_sort": {Expr: "COALESCE(t.composer_sort_key,'')", Kind: query.KindText},
	"author_sort":   {Expr: "COALESCE(bk.author_sort_key,'')", Kind: query.KindText},
	// A book's author and narrator displays as its row shows them, '' for every other
	// kind: author is the book's own column where artist reads it behind a track's
	// performer, and narrator has no other field. Each joins several names into one
	// display, so contains reaches one of them and the pid fields are the exact way.
	"author":   {Expr: "COALESCE(bk.author,'')", Kind: query.KindText},
	"narrator": {Expr: "COALESCE(bk.narrator,'')", Kind: query.KindText},
	// A book's series, its place in it as the tag states it, and that place's key, which
	// orders 2 before 10 as the series listing does; '' outside a series.
	"series":          {Expr: "COALESCE(srs.name,'')", Kind: query.KindText},
	"series_seq":      {Expr: "COALESCE(bk.series_seq,'')", Kind: query.KindText},
	"series_seq_sort": {Expr: "COALESCE(bk.series_seq_sort,'')", Kind: query.KindText},
	"year":            {Expr: itemYearExpr, Kind: query.KindInt},
	"date":            {Expr: itemDatedExpr, Kind: query.KindText},
	// When the item's release group first came out, its own date standing in where nothing
	// says. A date is text, a year, a month or a day, which sorts as it reads; the year is
	// for comparing years. Either is NULL where there is none.
	"original_date": {Expr: "COALESCE(NULLIF(rg.original_date,''), " + itemDatedExpr + ", CASE WHEN ep.year > 0 THEN printf('%04d', ep.year) END)", Kind: query.KindText},
	"original_year": {Expr: "COALESCE(CAST(substr(NULLIF(rg.original_date,''), 1, 4) AS INTEGER), " + itemYearExpr + ")", Kind: query.KindInt},
	"track_no":      {Expr: "t.track_no", Kind: query.KindInt},
	"disc_no":       {Expr: "t.disc_no", Kind: query.KindInt},
	// The column is read straight, like track_no and unlike the identifiers below: a
	// track that states no tempo is genuinely missing one, so `bpm isMissing` should
	// select it rather than a COALESCE turning it into a track at 0 bpm.
	"bpm":         {Expr: "t.bpm", Kind: query.KindInt},
	"season":      {Expr: "ep.season", Kind: query.KindInt},
	"published":   {Expr: "ep.pub_date", Kind: query.KindTime},
	"source":      {Expr: "COALESCE(acq.source_type, pod.source_type, 'local')", Kind: query.KindText},
	"duration_ms": {Expr: "COALESCE(bk.total_duration_ms, " + itemEffectiveDurationExpr + ", ep.duration_ms)", Kind: query.KindInt},
	"codec":       {Expr: "f.codec", Kind: query.KindText},
	"container":   {Expr: "f.container", Kind: query.KindText},
	"path":        {Expr: "f.display_path", Kind: query.KindText},
	// The path under the item's library root with forward slashes whatever the platform,
	// which is what Navidrome's filepath holds, so a substring cannot reach into the root.
	"rel_path": {Expr: relPathExpr, Kind: query.KindText},

	// Entity handles (see the header block): the item's internal id column compared
	// against a subquery that resolves the caller's pid once, followed by the two library
	// member columns and the set fields over their own tables. Kind describes the Expr,
	// which since the lowering is an integer id column and not the pid text the caller
	// passes. Nothing reads it today (compileValueSubCond handles every operator these
	// fields accept), but declaring KindText would leave a live trap: routed back
	// through the generic path, `library isMissing` would compile the text presence
	// check and test an integer column against ''.
	"artist_pid":       {Expr: itemArtistIDExpr, ValueSub: artistIDByPIDSub, Kind: query.KindInt},
	"album_artist_pid": {Expr: itemAlbumArtistIDExpr, ValueSub: artistIDByPIDSub, Kind: query.KindInt},
	// album_pid stays t.album_id, not alb.id: track_album_id is the better seek and
	// TestLoweredIdentityFieldPlans pins it.
	"album_pid":         {Expr: "t.album_id", ValueSub: albumIDByPIDSub, Kind: query.KindInt},
	"release_group_pid": {Expr: "alb.release_group_id", ValueSub: releaseGroupIDByPIDSub, Kind: query.KindInt},
	"podcast_pid":       {Expr: "ep.podcast_id", ValueSub: podcastIDByPIDSub, Kind: query.KindInt},
	"series_pid":        {Expr: "bk.series_id", ValueSub: seriesIDByPIDSub, Kind: query.KindInt},
	"library":           {Member: &query.MemberColumn{IDExpr: "pi.id", Sub: libraryMemberSub}},
	"primary_library":   {Member: &query.MemberColumn{IDExpr: "pi.id", Sub: primaryLibraryMemberSub}},
	"genre_pid": {Set: &query.SetColumn{
		Sub:       "SELECT 1 FROM item_genre igq JOIN genre gq ON gq.id = igq.genre_id WHERE igq.item_id = pi.id",
		ValueExpr: "gq.pid",
	}},
	"credit_artist_pid": contributorPIDColumn(model.RoleArtist),
	"author_pid":        contributorPIDColumn(model.RoleAuthor),
	"narrator_pid":      contributorPIDColumn(model.RoleNarrator),
	"playlist_pid": {Set: &query.SetColumn{
		Sub: "SELECT 1 FROM playlist_item pliq JOIN playlist plq ON plq.id = pliq.playlist_id" +
			" WHERE pliq.item_id = pi.id",
		ValueExpr: "plq.pid",
	}},

	// External identifiers. Each COALESCEs to '' so isPresent and isMissing read as
	// "the catalog knows this id" rather than tripping over the nullable columns behind
	// them, and each shares its expression with itemViewCols so a filter and a displayed
	// value cannot disagree. Only ids reachable from a bound alias are here: an artist
	// MBID would need a correlated subquery in the WHERE, which
	// TestLoweredIdentityFieldPlans rejects anywhere in a compiled item plan. Filter by
	// release_group_pid, which lowers to an indexed id, and read the artist MBIDs off
	// the projected item view.
	//
	// release_group_mbid completes the chain audit's missing_mbid walks. Without it that
	// check is inexpressible as a query on an enriched-but-untagged library, where
	// enrichment resolved release groups and no release id exists to match. The three
	// together still need `kind in (track, book)` to match the audit: an episode is
	// missing all of them and always will be, so the audit excludes it by kind.
	"mbid": {Expr: "COALESCE(NULLIF(t.mbid,''), bk.mbid, '')", Kind: query.KindText},
	// A track's recording id alone: mbid also carries a book's release id, which is no
	// recording, so this is the field for the recording vocabulary. It has no view column.
	"recording_mbid":     {Expr: "COALESCE(t.mbid,'')", Kind: query.KindText},
	"isrc":               {Expr: "COALESCE(t.isrc,'')", Kind: query.KindText},
	"album_mbid":         {Expr: "COALESCE(NULLIF(alb.mbid,''), bk.mbid, '')", Kind: query.KindText},
	"release_group_mbid": {Expr: "COALESCE(rg.mbid,'')", Kind: query.KindText},

	// The album entity's remaining release columns, off the alb alias itemJoins binds.
	// They compare raw text, which is the trap: a scan stores whatever the tag said while
	// an entity edit normalizes, so `album_country is "US"` misses albums scanned "USA".
	// album_media has no normalizer at all, so "CD", "2xCD", and "CD, Album, Reissue" are
	// three values. Prefer `contains` unless the catalog is uniformly tagged; the
	// enrichment matcher folds separately and shares nothing with these. The label, the
	// catalog number and the media of an album can be several, which a rule asks one by one
	// (eachEditionValue). media is the one the item's own disc is on.
	//
	// Deliberately not mirrored into itemViewCols: rows.go documents a per-column cost
	// budget there, and these are entity-scoped values `entity info album` already serves.
	// No CLI flags either, like album_mbid; they reach users through --rule and smart
	// playlists.
	"album_barcode":        {Expr: "COALESCE(alb.barcode,'')", Kind: query.KindText},
	"album_label":          eachEditionValue("COALESCE(alb.label,'')"),
	"album_catalog_number": eachEditionValue("COALESCE(alb.catalog_number,'')"),
	"album_media":          eachEditionValue("COALESCE(alb.media,'')"),
	"album_country":        {Expr: "COALESCE(alb.country,'')", Kind: query.KindText},
	"media":                {Expr: "COALESCE(t.media,'')", Kind: query.KindText},

	// Presence probes (0/1, never NULL; use `is 0`/`is 1`, not presence ops).
	"has_art": {Expr: "CASE WHEN EXISTS(SELECT 1 FROM art_map amq WHERE amq.entity_type = " + itemArtSlotExpr +
		" AND amq.entity_id = pi.id AND amq.role = 'front') THEN 1 ELSE 0 END", Kind: query.KindInt},
	"has_lyrics": {Expr: "CASE WHEN EXISTS(SELECT 1 FROM lyrics lyq WHERE lyq.item_id = pi.id) THEN 1 ELSE 0 END", Kind: query.KindInt},

	// Where the item's own front cover came from, '' when it has none, on has_art's slot
	// switch and own-art-only rule. It returns tag, sidecar, user, feed, or '': enrichment
	// writes covers to the release_group and album rungs alone, so `art_source is
	// enrichment` matches nothing by construction, not for want of data. generated is
	// reachable here, unlike enrichment: `art set --source generated` on a track writes
	// exactly this row.
	"art_source": {Expr: "COALESCE((SELECT asq.source FROM art_map asq WHERE asq.entity_type = " + itemArtSlotExpr +
		" AND asq.entity_id = pi.id AND asq.role = 'front'), '')", Kind: query.KindText},
	// 1 when the item's own front cover is a picture marked as standing in for a cover
	// (SetArtPlaceholder), on has_art's own-art-only rule. The mark is read in the track
	// slot alone, so an episode reads 0.
	"art_placeholder": {Expr: "CASE WHEN EXISTS(SELECT 1 FROM art_map apq WHERE apq.entity_type = 'track'" +
		" AND apq.entity_id = pi.id AND apq.role = 'front' AND " + placeholderOf + "apq.source_hash)) THEN 1 ELSE 0 END", Kind: query.KindInt},

	// Advisory flags (see the header). The COALESCE covers the LEFT JOINs' NULLs; without
	// it `explicit is 0` would skip every book.
	"explicit":         {Expr: "COALESCE(ep.explicit, t.advisory = 'explicit', 0)", Kind: query.KindInt},
	"advisory":         {Expr: "CASE WHEN ep.explicit = 1 THEN 'explicit' ELSE COALESCE(t.advisory, '') END", Kind: query.KindText},
	"podcast_explicit": {Expr: "COALESCE(pod.explicit, 0)", Kind: query.KindInt},

	// Per-user playback state (bound via userStateJoin when referenced).
	"starred":     {Expr: "CASE WHEN ps.starred_at IS NOT NULL THEN 1 ELSE 0 END", Kind: query.KindInt, NeedsUser: true},
	"starred_at":  {Expr: "ps.starred_at", Kind: query.KindTime, NeedsUser: true},
	"rating":      {Expr: "ps.rating", Kind: query.KindInt, NeedsUser: true},
	"play_count":  {Expr: "COALESCE(ps.play_count, 0)", Kind: query.KindInt, NeedsUser: true},
	"position_ms": {Expr: "COALESCE(" + placeExpr("ps.position_ms") + ", 0)", Kind: query.KindInt, NeedsUser: true},
	"played":      {Expr: "COALESCE(ps.played, 0)", Kind: query.KindInt, NeedsUser: true},
	"finished":    {Expr: "COALESCE(ps.finished, 0)", Kind: query.KindInt, NeedsUser: true},
	"last_played": {Expr: "ps.last_played_at", Kind: query.KindTime, NeedsUser: true},
	// The ps alias joins on play_state's primary key, so a filter or sort here cannot
	// use play_state_progress; that index serves the in-progress browse list alone.
	"last_progress": {Expr: "ps.last_progress_at", Kind: query.KindTime, NeedsUser: true},
}

// contributorPIDColumn is the set field over the artists credited on an item in one
// role, keyed by artist pid: the drilldown twin of the contributor facet dimension
// binding the same role (contributorFacetSpec), so a bucket's EntityPID filters to
// exactly the bucket's items. The role binds through Args, as a tag key does, so the
// statement text holds no role at all.
func contributorPIDColumn(role model.ContributorRole) query.Column {
	return query.Column{Set: &query.SetColumn{
		Sub: "SELECT 1 FROM item_contributor icq JOIN artist caq ON caq.id = icq.artist_id" +
			" WHERE icq.item_id = pi.id AND icq.role = ?",
		ValueExpr: "caq.pid",
		Args:      []any{string(role)},
	}}
}

// relPathExpr reads file.rel_path as text. The column holds the platform's separators,
// so on Windows they turn into forward slashes; elsewhere a backslash is a legal filename
// character and stays.
var relPathExpr = func() string {
	if filepath.Separator == '\\' {
		return `REPLACE(CAST(f.rel_path AS TEXT), '\', '/')`
	}
	return "CAST(f.rel_path AS TEXT)"
}()

// The engine accepts an alias and its canonical spelling as the same column. The
// entries are copied rather than written twice so the two cannot drift apart in Expr or
// Kind; model.QueryFieldAliases is the one declaration, and TestNoUndeclaredFieldAliases
// refuses a new shared-Expr pair that skips it.
func init() {
	for _, role := range model.CreditRoles() {
		itemFields[string(role)] = crewColumn(role)
	}
	for alias, canon := range model.QueryFieldAliases() {
		col, ok := itemFields[canon]
		if !ok {
			// A zero Column compiles: the whitelist would admit the alias and emit
			// " = ?" for it, so a rename on the map side would surface as an opaque
			// SQLite syntax error out of every item query rather than here.
			panic("sqlite: query field alias " + alias + " names missing column " + canon)
		}
		itemFields[alias] = col
	}
}

// QueryNeedsUser reports whether q references a per-user field in its filter or its sort
// (Compiled.NeedsUser), which is when its results depend on the user they are read for.
// A rule that does not compile is refused with the compiler's error.
func (s *Store) QueryNeedsUser(q query.Query) (bool, error) {
	fm, ok := fieldMapFor(q.Entity)
	if !ok {
		return false, waxerr.New(waxerr.CodeInvalid, "store.QueryNeedsUser", "unsupported query entity: "+string(q.Entity))
	}
	c, err := query.Compile(q, fm)
	if err != nil {
		return false, err
	}
	return c.NeedsUser, nil
}

// userStateJoinClause binds the current user's play_state as the ps alias. The user
// predicate belongs in the JOIN ON clause, not in WHERE. Putting it in WHERE would
// quietly turn the LEFT join into an INNER join, dropping unplayed items, and would
// also let one user match another user's row. In the ON clause each item matches
// only this user's row or NULL. The join uses play_state's (user_id, item_id)
// primary key, so it resolves by index seek and needs no extra index.
const userStateJoinClause = " LEFT JOIN play_state ps ON ps.item_id = pi.id AND ps.user_id = ?"

// userStateJoin returns the play_state LEFT JOIN clause and the leading bind args
// (the resolved user id) for a caller to prepend to its own query args. It produces
// a join only when the compiled query references a user-state field. An empty
// userPID means the default user, matching the rest of the API.
//
// A caller builds its full arg list with append(leadArgs, c.Args...). Because the
// join's ON clause comes before WHERE in the statement, the user id has to bind
// first, so it goes at the front. Keeping that ordering in one place stops the four
// callers (QueryItems, CountItems, Facet, QueryPage) from each getting it wrong.
//
// A query with no user-state field needs no join, but a non-empty userPID is still
// looked up so a typo returns "no such user" rather than silently falling back to
// default-scoped results. The default user ("") is always valid and skips the lookup.
func (s *Store) userStateJoin(ctx context.Context, c *query.Compiled, userPID model.PID, op string) (clause string, leadArgs []any, err error) {
	if !c.NeedsUser {
		if userPID != "" {
			if _, err := userIDByPID(ctx, s.rdb(), userPID, op); err != nil {
				return "", nil, err
			}
		}
		return "", nil, nil
	}
	uid, err := userIDByPID(ctx, s.rdb(), userPID, op)
	if err != nil {
		return "", nil, err
	}
	return userStateJoinClause, []any{uid}, nil
}

// tagFields is the query field resolver for the item/track entities. It resolves the
// static itemFields plus dynamic tag.<KEY> custom-tag fields, which compile to a
// correlated EXISTS over item_tag. It is the injection barrier for tag queries: an
// unknown static field, or a tag key that is not canonical or is reserved (owned by a
// scalar/credit/identifier surface), is rejected by returning false. The canonical key
// is bound as a positional arg, never inlined, precisely because model.CanonicalTagKey
// legally permits SQL metacharacters (quote, semicolon, --) in a key.
//
// The correlated subquery keys on pi.id, which is valid for both tracks and books, so a
// tag.<KEY> filter works on either kind. On the tracks alias entityPredicate still adds
// pi.kind='track', so a book carrying the tag is excluded there, consistent with every
// other field on that alias. The CLI defaults to EntityItems (all kinds), so --tag on the
// CLI matches tracks, books, and episodes alike.
type tagFields struct{ static query.FieldMap }

func (f tagFields) Column(field string) (query.Column, bool) {
	if c, ok := f.static[field]; ok {
		return c, true
	}
	raw, ok := model.CutTagPrefix(field)
	if !ok {
		return query.Column{}, false
	}
	canon, ok := model.CanonicalTagKey(raw)
	if !ok || model.IsReservedTagKey(canon) {
		return query.Column{}, false
	}
	return query.Column{Set: &query.SetColumn{
		Sub:       "SELECT 1 FROM item_tag itq WHERE itq.item_id = pi.id AND itq.key = ?",
		ValueExpr: "itq.value",
		Args:      []any{canon}, // bound, never inlined: a canonical key may hold SQL metacharacters
	}}, true
}

// fieldMapFor returns the query field resolver for an entity and whether it is
// supported. items and tracks share the item view (and gain tag.<KEY> fields). Other
// entities are not queryable here and report false so callers can reject them rather
// than silently return item rows.
func fieldMapFor(e query.Entity) (query.Fields, bool) {
	switch e {
	case query.EntityItems, query.EntityTracks:
		return tagFields{static: itemFields}, true
	default:
		return nil, false
	}
}

// walksOrder reports whether a query's rows come off an index in its order, so that a capped one can
// stop early: by the sort key, which is the default, or by when they were added.
func walksOrder(q query.Query, fm query.Fields) bool {
	if len(q.Sorts) == 0 {
		return true
	}
	c, _ := fm.Column(q.Sorts[0].Field)
	return c.Expr == "pi.sort_key" || c.Expr == "pi.created_at"
}

// walkedFields is the fields for a statement that walks an order and stops at its limit: a page, a
// browse list, a capped sort (walksOrder). A name's items are tested as the walk meets them there (the "+" keeps
// SQLite off the id), since starting from the name would read and sort all of them for one page.
type walkedFields struct{ query.Fields }

func (f walkedFields) Column(field string) (query.Column, bool) {
	c, ok := f.Fields.Column(field)
	if c.List != nil {
		list := *c.List
		list.IDExpr = "+" + list.IDExpr
		c.List = &list
	}
	return c, ok
}

// hasFilePredicate scopes a compiled item query to the items with a file, through the
// primary edge itemJoins binds (an item with any file has a primary, see
// model.ItemFileRef.Role).
const hasFilePredicate = "pf.file_id IS NOT NULL"

// entityPredicate returns an extra WHERE predicate scoping a compiled item query to
// its entity's kind, or "" for the kind-agnostic items entity. The tracks entity is
// the music alias: now that the shared item view LEFT JOINs the book subtype, a
// bare query would otherwise return book rows with NULL track columns, so tracks is
// constrained to kind='track'.
func entityPredicate(e query.Entity) string {
	if e == query.EntityTracks {
		return "pi.kind = 'track'"
	}
	return ""
}

// andWhere combines two SQL boolean expressions with AND, tolerating an empty one.
func andWhere(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return "(" + a + ") AND " + b
	}
}
