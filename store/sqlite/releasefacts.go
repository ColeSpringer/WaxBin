package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds what an album or a book takes from the release its MusicBrainz id names: an
// album's fill, and the taking back of either's once it holds another id or none. A tag write puts
// these values in the files, which go on stating them when the id goes, and is recorded with the
// release it wrote by (file_release_value). So a file holding one of another release than its
// album's or its book's owes its strip, and until that is paid what it states of it counts for
// nothing (withoutStrip).

// albumLacksAValue is true of an album al that lacks one of the values its release says.
var albumLacksAValue = func() string {
	terms := make([]string, len(albumValueFields))
	for i, f := range albumValueFields {
		terms[i] = "COALESCE(al." + f + ", '') = ''"
	}
	return strings.Join(terms, " OR ")
}()

// writtenValueFields are the albumValueFields a tag write puts in the files (valueTagKeys).
var writtenValueFields = slices.DeleteFunc(slices.Clone(albumValueFields), func(f string) bool { return valueTagKeys[f] == "" })

// albumValueKeys are the keys a file owes and is settled for them under.
var albumValueKeys = func() []string {
	keys := make([]string, len(writtenValueFields))
	for i, f := range writtenValueFields {
		keys[i] = model.AlbumValueOwed(f)
	}
	return keys
}()

// quotedList is names as the inside of an SQL list.
func quotedList(names []string) string { return "'" + strings.Join(names, "','") + "'" }

// ofMusicBrainz is true of a curation row ec holding what the pass found by the id of its entity.
const ofMusicBrainz = `ec.found = 1 AND ec.locked = 0 AND ec.provider IN ('` + enrichProviderMusicBrainz + `', '` + model.EnrichProviderMBEdition + `')`

// ApplyAlbumFacts fills an album's empty, unlocked values from the release its id names, each
// credited to whoever gave the album the id: MusicBrainz, or the edition tier where that guessed
// it. A value that fails its format check is left out, as a book's is. The lookup is recorded
// whatever it found, unless the album has come to hold another id since it asked.
func (s *Store) ApplyAlbumFacts(ctx context.Context, in model.AlbumFacts) error {
	const op = "store.ApplyAlbumFacts"
	return s.writeAliveTx(ctx, op, "album", in.AlbumID, func(tx *sql.Tx) error {
		held, err := idHeldTx(ctx, tx, model.MergeAlbum, in.AlbumID)
		if err != nil || held != normMBID(in.MBID) {
			return err
		}
		_, err = s.applyAlbumFactsTx(ctx, tx, in, true)
		return err
	})
}

// GiveAlbumFacts is ApplyAlbumFacts for a host that has the release in hand. An album that holds
// another id, or none, refuses it, and the lookup is recorded only for the whole release.
func (s *Store) GiveAlbumFacts(ctx context.Context, pid model.PID, facts model.ReleaseFacts) (model.FactsReport, error) {
	const op = "store.GiveAlbumFacts"
	var rep model.FactsReport
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		id, err := namedByFactsTx(ctx, tx, model.MergeAlbum, pid, facts.MBID, op)
		if err != nil {
			return err
		}
		rep, err = s.applyAlbumFactsTx(ctx, tx, model.AlbumFacts{AlbumID: id, PID: pid, MBID: facts.MBID, Matched: true,
			Labels: facts.Labels, CatalogNumbers: facts.CatalogNumbers, Barcode: facts.Barcode, Country: facts.Country, Media: facts.Media}, facts.Whole)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
	if err != nil {
		return model.FactsReport{}, err // what the transaction took back is not reported
	}
	return rep, nil
}

// GiveReleaseGroupFacts gives a release group the original date of the one its id names, by the rules
// of a date the pass finds (findOriginalDateTx). The group's lookup stays to be made, since it brings
// more than the date.
func (s *Store) GiveReleaseGroupFacts(ctx context.Context, pid model.PID, facts model.ReleaseGroupFacts) (model.FactsReport, error) {
	const op = "store.GiveReleaseGroupFacts"
	var rep model.FactsReport
	date, ok := model.NormalizeIdentifierField(originalDateField, strings.TrimSpace(facts.OriginalDate))
	if !ok {
		return rep, waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf("invalid original date %q", facts.OriginalDate))
	}
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		id, err := namedByFactsTx(ctx, tx, model.MergeReleaseGroup, pid, facts.MBID, op)
		if err != nil {
			return err
		}
		took, err := findOriginalDateTx(ctx, tx, id, date)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if took {
			rep.Filled = []string{originalDateField}
		}
		return nil
	})
	if err != nil {
		return model.FactsReport{}, err // what the transaction took back is not reported
	}
	return rep, nil
}

// namedByFactsTx resolves the album or release group facts are given to, which has to hold the id
// they are of.
func namedByFactsTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, pid model.PID, mbid, op string) (int64, error) {
	if mbid = normMBID(mbid); !model.IsMBID(mbid) {
		return 0, waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf("%q is not a MusicBrainz id", mbid))
	}
	id, err := entityIDByPID(ctx, tx, string(et), pid, op)
	if err != nil {
		return 0, err
	}
	held, err := idHeldTx(ctx, tx, et, id)
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if held != mbid {
		has := "no MusicBrainz id"
		if held != "" {
			has = "the MusicBrainz id " + held
		}
		return 0, waxerr.New(waxerr.CodeConflict, op, fmt.Sprintf("%s %s holds %s, and the facts are of %s",
			strings.ReplaceAll(string(et), "_", " "), pid, has, mbid)).WithReason(model.ReasonFactsOtherID)
	}
	return id, nil
}

// idHeldTx is the MusicBrainz id an album or a release group holds, "" for none.
func idHeldTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64) (string, error) {
	var held string
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(mbid, '') FROM "+string(et)+" WHERE id = ?", id).Scan(&held)
	return normMBID(held), err
}

// applyAlbumFactsTx is the write of both, once the album is known to hold in.MBID. looked records
// the release as looked up.
func (s *Store) applyAlbumFactsTx(ctx context.Context, tx *sql.Tx, in model.AlbumFacts, looked bool) (model.FactsReport, error) {
	var rep model.FactsReport
	var guessed bool
	if err := tx.QueryRowContext(ctx, "SELECT "+idGuessed("?1"), in.AlbumID).Scan(&guessed); err != nil {
		return rep, err
	}
	provider := enrichProviderMusicBrainz
	if guessed {
		provider = model.EnrichProviderMBEdition
	}
	if in.Matched {
		var err error
		if rep, err = s.fillAlbumFactsTx(ctx, tx, in, provider); err != nil {
			return rep, err
		}
	}
	if !looked {
		return rep, nil
	}
	return rep, s.markEnrichedTx(ctx, tx, enrichEntityAlbumFacts, in.AlbumID, provider, in.Matched, in.MBID)
}

func (s *Store) fillAlbumFactsTx(ctx context.Context, tx *sql.Tx, in model.AlbumFacts, provider string) (rep model.FactsReport, err error) {
	says := map[string]string{
		"label": model.JoinEditionValues(model.ReleaseLabels(in.Labels)), "catalog_number": model.JoinEditionValues(model.ReleaseNumbers(in.CatalogNumbers)),
		"barcode": in.Barcode, "country": in.Country, "media": in.Media,
	}
	by, at := model.Attribution{Source: model.SourceEnrichment, Provider: provider}, nowNS()
	for _, field := range albumValueFields {
		value := strings.TrimSpace(says[field])
		if value == "" {
			continue
		}
		norm, ok := model.NormalizeIdentifierField(field, value)
		if !ok {
			s.log.Warn("enrichment: skipping a malformed value of a release", "field", field, "value", value, "album", in.PID)
			rep.Malformed = append(rep.Malformed, field)
			continue
		}
		var free bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(`+field+`, '') = '' AND NOT EXISTS (SELECT 1 FROM entity_curation ec
				WHERE ec.entity_type = 'album' AND ec.entity_id = album.id AND ec.field = ?2 AND ec.locked = 1)
			FROM album WHERE id = ?1`, in.AlbumID, field).Scan(&free); err != nil {
			return rep, err
		}
		if !free {
			continue
		}
		if err := upsertEntityCurationTx(ctx, tx, "album", in.AlbumID, field, by, norm, model.LockUnchanged.By(nil), at, true); err != nil {
			return rep, err
		}
		rep.Filled = append(rep.Filled, field)
	}
	_, err = settleAlbumsTx(ctx, tx, []int64{in.AlbumID})
	return rep, err
}

// idGuessed is true where the edition tier's guess is what gave the album id its release id.
func idGuessed(id string) string {
	return `EXISTS (SELECT 1 FROM entity_curation gc WHERE gc.entity_type = 'album' AND gc.entity_id = ` + id + ` AND gc.field = 'mbid'
		AND gc.provider = '` + model.EnrichProviderMBEdition + `')`
}

// confirmFactsTx credits what a guessed release brought an album to MusicBrainz once another hand
// holds the id, so the next tag write carries it.
func confirmFactsTx(ctx context.Context, tx *sql.Tx, albumID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE entity_curation SET provider = ?2, updated_at = ?3
		WHERE entity_type = 'album' AND entity_id = ?1 AND found = 1 AND provider = ?4 AND field IN (`+quotedList(albumValueFields)+`)
			AND NOT `+idGuessed("?1"), albumID, enrichProviderMusicBrainz, nowNS(), model.EnrichProviderMBEdition)
	return err
}

// dropFoundTx takes back what the pass found of an album or a release group by the id it is
// losing for now, less what a lock holds: an album's values and the marker of their lookup, a
// group's original date. The files a tag write put a value in owe its strip, set by attr.
func dropFoundTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, now string, attr model.Attribution) error {
	fields := []string{originalDateField}
	if et == model.MergeAlbum {
		fields = albumValueFields
		if err := clearEntityMarkerTx(ctx, tx, enrichEntityAlbumFacts, id); err != nil {
			return err
		}
		if err := oweAlbumStripsTx(ctx, tx, id, now, attr); err != nil {
			return err
		}
	}
	found := map[string]string{}
	if err := queryEach(ctx, tx, `SELECT ec.field, COALESCE(ec.value, '') FROM entity_curation ec WHERE ec.entity_type = ? AND ec.entity_id = ?
		AND `+ofMusicBrainz+` AND ec.field IN (`+quotedList(fields)+`)`, []any{string(et), id}, func(scan func(...any) error) error {
		var field, value string
		err := scan(&field, &value)
		found[field] = value
		return err
	}); err != nil || len(found) == 0 {
		return err
	}
	for field, value := range found {
		if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ?", string(et), id, field); err != nil {
			return err
		}
		// Files that have no say leave the column what it holds (statedField.aside), which is this.
		if _, err := tx.ExecContext(ctx, "UPDATE "+string(et)+" SET "+field+" = NULL WHERE id = ? AND "+field+" = ?", id, value); err != nil {
			return err
		}
		if err := emptyUnlockedTx(ctx, tx, string(et), id, field); err != nil {
			return err
		}
	}
	if et == model.MergeReleaseGroup {
		if _, err := settleGroupsTx(ctx, tx, []int64{id}); err != nil {
			return err
		}
		return groupMovedTx(ctx, tx, id)
	}
	if _, err := settleAlbumsTx(ctx, tx, []int64{id}); err != nil {
		return err
	}
	return entityMovedTx(ctx, tx, "album", id)
}

// entityMovedTx announces an update of the row of table that id names.
func entityMovedTx(ctx context.Context, tx *sql.Tx, table string, id int64) error {
	var pid model.PID
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM "+table+" WHERE id = ?", id).Scan(&pid); err != nil {
		return err
	}
	return appendChange(ctx, tx, table, pid, model.OpUpdate)
}

// oweStripsTx owes the files of the tracks a query part picks (t the track, jf an edge of its, f the
// file) the strip of each value a tag write put in them by another release than now, the one their
// album is ("" for none). A file that states another by now keeps it, as one does whose track was
// given the value or locked to it. A copy's tags are not in the catalog, and a strip takes
// nothing off that is not there.
func oweStripsTx(ctx context.Context, tx *sql.Tx, from string, args []any, now string, attr model.Attribution) error {
	type owed struct{ key, strip string }
	files := map[owed][]int64{}
	err := queryEach(ctx, tx, `SELECT f.id, fv.field, fv.value, jf.role = 'alternate',
			CASE fv.field WHEN 'album.label' THEN t.label WHEN 'album.barcode' THEN t.barcode WHEN 'album.catalog_number' THEN t.catalog_number ELSE t.country END
		FROM `+from+` JOIN file_release_value fv ON fv.file_id = f.id AND fv.release_mbid NOT IN ('', ?) AND fv.field IN (`+quotedList(albumValueKeys)+`)
		WHERE NOT `+fileSharedOrVirtualExpr+`
			AND NOT EXISTS (SELECT 1 FROM field_provenance ow WHERE ow.item_id = t.item_id AND 'album.' || ow.field = fv.field)
		ORDER BY f.id`, append(args, normMBID(now)), func(scan func(...any) error) error {
		var file int64
		var key, value, stated string
		var unread bool
		if err := scan(&file, &key, &value, &unread, &stated); err != nil {
			return err
		}
		field := strings.TrimPrefix(key, "album.")
		if strip := statedValues(field, value); unread || withoutStrip(field, stated, strip) != stated {
			o := owed{key, formatOwedStrip(model.OwedStrip{Values: strip})}
			files[o] = append(files[o], file)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for o, ids := range files {
		if err := noteOwedStripTx(ctx, tx, ids, o.key, parseOwedStrip(o.strip), attr); err != nil {
			return err
		}
	}
	return nil
}

const trackFiles = `item_file jf ON jf.item_id = t.item_id AND jf.role IN ('primary', 'alternate') JOIN file f ON f.id = jf.file_id`

// oweAlbumStripsTx is oweStripsTx for the songs of an album that is to be now.
func oweAlbumStripsTx(ctx context.Context, tx *sql.Tx, albumID int64, now string, attr model.Attribution) error {
	return oweStripsTx(ctx, tx, "track t JOIN "+trackFiles+" AND t.album_id = ?", []any{albumID}, now, attr)
}

// oweItemStripsTx is oweStripsTx for a track that has come to the album it is on, or for its file back
// that has a row again and no edge yet, 0 for none.
func oweItemStripsTx(ctx context.Context, tx *sql.Tx, itemID, back int64) error {
	var now string
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(al.mbid, '') FROM track t LEFT JOIN album al ON al.id = t.album_id WHERE t.item_id = ?", itemID).Scan(&now)
	if err != nil {
		return err
	}
	user := model.Attribution{Source: model.SourceUser}
	if back != 0 {
		return oweStripsTx(ctx, tx, "track t JOIN (SELECT 'primary' AS role) jf JOIN file f ON t.item_id = ? AND f.id = ?", []any{itemID, back}, now, user)
	}
	return oweStripsTx(ctx, tx, "track t JOIN "+trackFiles+" AND t.item_id = ?", []any{itemID}, now, user)
}

// ownValuesTx has a file keep what it states under keys as its own, once a tagger has written the set
// over: nothing in it is the pass's any more.
func ownValuesTx(ctx context.Context, tx *sql.Tx, fileID int64, keys []string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE file_release_value SET release_mbid = '' WHERE file_id = ? AND field IN ("+quotedList(keys)+")", fileID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND strip <> '' AND tag_key IN ("+quotedList(keys)+")",
		fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	return err
}

// rewrittenTx reports whether a tagger has written the release's values in a track's file over, which
// a read found to state the values fields otherwise than it did: it names another release now, and
// gives one of them a value no tag write put there. One taken off, or put right by hand, leaves the
// rest what they were.
func rewrittenTx(ctx context.Context, tx *sql.Tx, fileID int64, fields []string, tr model.Track, was *namedBefore) (bool, error) {
	if release := normMBID(tr.MBReleaseID); len(fields) == 0 || was == nil || release == "" || release == was.ids.Release {
		return false, nil
	}
	written := map[string]string{}
	if err := queryEach(ctx, tx, "SELECT field, value FROM file_release_value WHERE file_id = ?", []any{fileID}, func(scan func(...any) error) error {
		var key, value string
		err := scan(&key, &value)
		written[key] = value
		return err
	}); err != nil {
		return false, err
	}
	return slices.ContainsFunc(fields, func(f string) bool {
		states := scanFieldValue(f, itemTitle{}, tr)
		return states != "" && states != written[model.AlbumValueOwed(f)]
	}), nil
}

// reopenLostValuesTx is reopenLostFillsTx for the values of its album a scan found gone from a
// track's file, as from one replaced by an encode without tags.
func reopenLostValuesTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM file_release_value WHERE file_id = ?1 AND field IN (`+quotedList(albumValueKeys)+`)
		AND (SELECT CASE file_release_value.field WHEN 'album.label' THEN t.label WHEN 'album.barcode' THEN t.barcode WHEN 'album.catalog_number' THEN t.catalog_number ELSE t.country END
			FROM track t WHERE t.item_id = ?2) = ''
		AND NOT EXISTS (SELECT 1 FROM file_diagnostic WHERE file_id = ?1 AND origin = ?3 AND code = ?4)`,
		fileID, itemID, string(model.OriginEnrichment), string(model.DiagTagWriteLost))
	return err
}

// valuesGoneTx keeps, by its audio, what a tag write put in a file whose row is about to go with the
// item it backs, and valuesBackTx gives them to a row the audio takes again.
func valuesGoneTx(ctx context.Context, tx *sql.Tx, fileID int64, item model.PID) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO gone_release_value(essence_hash, field, value, release_mbid, item_id)
		SELECT f.essence_hash, fv.field, fv.value, fv.release_mbid, pi.id FROM file_release_value fv JOIN file f ON f.id = fv.file_id
		JOIN playable_item pi ON pi.pid = ? WHERE fv.file_id = ? AND fv.release_mbid <> '' AND f.essence_hash <> ''`, string(item), fileID)
	return err
}

func valuesBackTx(ctx context.Context, tx *sql.Tx, fileID int64, essence string) error {
	r, err := tx.ExecContext(ctx, `INSERT INTO file_release_value(file_id, field, value, release_mbid)
		SELECT ?, field, value, release_mbid FROM gone_release_value WHERE essence_hash = ?`, fileID, essence)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM gone_release_value WHERE essence_hash = ?", essence)
	return err
}

// statedValues parts a value of an album's into the ones its tag holds: a label's and a catalog
// number's are lists.
func statedValues(field, value string) []string {
	if field == "label" || field == "catalog_number" {
		return model.EditionValues(value)
	}
	if value == "" {
		return nil
	}
	return []string{value}
}

// withoutStrip is what a file's statement of a value comes to less what its tag is to give up.
func withoutStrip(field, stated string, strip []string) string {
	if stated == "" || len(strip) == 0 {
		return stated
	}
	values := statedValues(field, stated)
	kept := slices.DeleteFunc(slices.Clone(values), func(v string) bool {
		return slices.ContainsFunc(strip, func(s string) bool { return strings.EqualFold(s, v) })
	})
	if len(kept) == len(values) {
		return stated
	}
	return strings.Join(kept, "; ")
}

// valueStrip is one value of its album's a member's file is to give up. copied says the file is a
// copy of the item's, whose tags the catalog does not keep, and stated is empty then.
type valueStrip struct {
	album, item, file int64
	field, stated     string
	copied            bool
	values            []string
}

// valueStripsTx reads the strips the members of albums owe.
func valueStripsTx(ctx context.Context, q queryer, albums []int64) ([]valueStrip, error) {
	var out []valueStrip
	err := queryEach(ctx, q, `SELECT t.album_id, t.item_id, jf.file_id, d.tag_key, jf.role = 'alternate',
			CASE d.tag_key WHEN 'album.label' THEN t.label WHEN 'album.barcode' THEN t.barcode WHEN 'album.catalog_number' THEN t.catalog_number ELSE t.country END, d.strip
		FROM track t JOIN item_file jf ON jf.item_id = t.item_id
		JOIN file_diagnostic d ON d.file_id = jf.file_id AND d.origin = ? AND d.code = ? AND d.tag_key IN (`+quotedList(albumValueKeys)+`) AND d.strip <> ''
		WHERE t.album_id IN `+inArray+` ORDER BY jf.file_id`, []any{string(model.OriginEdit), string(model.DiagTagWriteOwed), idArray(albums)}, func(scan func(...any) error) error {
		var v valueStrip
		var key, strip string
		if err := scan(&v.album, &v.item, &v.file, &key, &v.copied, &v.stated, &strip); err != nil {
			return err
		}
		v.field, v.values = strings.TrimPrefix(key, "album."), parseOwedStrip(strip).Values
		if v.copied {
			v.stated = ""
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// settleValueStripsTx takes off what the files of albums are to give up whatever their tags no
// longer hold, and all of it where that is what the album has come to have again.
func settleValueStripsTx(ctx context.Context, tx *sql.Tx, albums []int64) error {
	strips, err := valueStripsTx(ctx, tx, albums)
	if err != nil {
		return err
	}
	for _, s := range strips {
		var has string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE("+s.field+", '') FROM album WHERE id = ?", s.album).Scan(&has); err != nil {
			return err
		}
		left := s.values
		if !s.copied {
			left = slices.DeleteFunc(statedValues(s.field, s.stated), func(v string) bool { return withoutStrip(s.field, v, s.values) == v })
		}
		if strings.EqualFold(strings.Join(left, "; "), has) {
			left = nil
		}
		if slices.Equal(left, s.values) {
			continue
		}
		key := []string{model.AlbumValueOwed(s.field)}
		if len(left) == 0 {
			// One that owes a value somebody gave as well is noted again by settleOwedValuesTx.
			if err := deleteOwedTx(ctx, tx, "file_id = ?", s.file, key); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, "UPDATE file_diagnostic SET strip = ? WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ?",
			formatOwedStrip(model.OwedStrip{Values: left}), s.file, string(model.OriginEdit), string(model.DiagTagWriteOwed), key[0]); err != nil {
			return err
		}
	}
	return nil
}

// dropBookFactsTx takes from b, a book about to be stored under another release id than the one it
// has, what the pass filled by that id (model.BookReleaseFields), less the fields in given. The
// parts a tag write put one in owe its strip. read is what the file fileID states where a read of it
// brings the other id, nil for an edit: what it states is the file's own unless a tag write put it
// there, and where one of the fields came with the id, so did the others.
func dropBookFactsTx(ctx context.Context, tx *sql.Tx, itemID int64, b *model.Book, given []string, read *model.Book, fileID int64) error {
	was, _, err := loadBookForEditTx(ctx, tx, itemID)
	if err != nil || was.MBID == "" || strings.EqualFold(was.MBID, b.MBID) {
		return err
	}
	found, err := bookFoundTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	retagged := read != nil && slices.ContainsFunc(model.BookReleaseFields(), func(f string) bool { return bookFieldValue(f, *read) != bookFieldValue(f, was) })
	dropped := false
	for _, f := range model.BookReleaseFields() {
		value := bookFieldValue(f, was)
		if value == "" || value != bookFieldValue(f, *b) || slices.Contains(given, f) || !slices.Contains(found, f) {
			continue
		}
		files, err := queryInt64sTx(ctx, tx, `SELECT f.id FROM item_file jf JOIN file f ON f.id = jf.file_id
			JOIN file_release_value fv ON fv.file_id = f.id AND fv.field = ? AND fv.value = ? AND fv.release_mbid <> ''
			WHERE jf.item_id = ? AND NOT `+fileSharedOrVirtualExpr, f, value, itemID)
		if err != nil {
			return err
		}
		if read != nil && bookFieldValue(f, *read) != "" && (retagged || !slices.Contains(files, fileID)) {
			continue
		}
		if err := noteOwedStripTx(ctx, tx, files, f, model.OwedStrip{Values: []string{value}}, model.Attribution{Source: model.SourceUser}); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM field_provenance WHERE item_id = ? AND field = ?", itemID, f); err != nil {
			return err
		}
		copyBookField(b, model.Book{}, f)
		dropped = true
	}
	if !dropped {
		return nil
	}
	return clearEntityMarkerTx(ctx, tx, enrichEntityFields, itemID)
}

// bookFoundTx lists the fields of a book that hold what the pass found by its release id.
func bookFoundTx(ctx context.Context, tx *sql.Tx, itemID int64) ([]string, error) {
	var out []string
	err := queryEach(ctx, tx, `SELECT field FROM field_provenance WHERE item_id = ? AND source = 'enrichment' AND provider = ? AND locked = 0
		AND field IN (`+quotedList(model.BookReleaseFields())+`)`, []any{itemID, enrichProviderMusicBrainz}, func(scan func(...any) error) error {
		var f string
		err := scan(&f)
		out = append(out, f)
		return err
	})
	return out, err
}

// dropUnchangedFactsTx takes from an edit of a book that gives it another release id the values found
// by the one it has that come along as they stand, as from a form sent back whole. They say nothing,
// unless the edit locks them.
func dropUnchangedFactsTx(ctx context.Context, tx *sql.Tx, e *editEntry, lock model.LockWrite) error {
	mbid, moves := e.norm["mbid"]
	if e.kind != string(model.KindBook) || !moves || lock.Change == model.LockOn {
		return nil
	}
	was, _, err := loadBookForEditTx(ctx, tx, e.itemID)
	if err != nil || was.MBID == "" || strings.EqualFold(was.MBID, mbid) {
		return err
	}
	found, err := bookFoundTx(ctx, tx, e.itemID)
	e.fields = slices.DeleteFunc(slices.Clone(e.fields), func(f string) bool { return slices.Contains(found, f) && e.norm[f] == bookFieldValue(f, was) })
	return err
}

// settlePartValuesTx settles what a read of a book's part, b as its file states it, says of the values
// a tag write put in it, before the book takes any of it. A tagger that has written them over, with an
// ASIN or an ISBN that is neither the one the file is to give up nor the book's, leaves the file all
// it states. A part that
// has come back owes the strip of another release's than its book's (itemID, 0 for a new one). And b
// is left without what the file is to give up.
func settlePartValuesTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64, b *model.Book, back, changed bool) error {
	if back && itemID != 0 {
		strips, err := queryStrips(ctx, tx, `SELECT fv.field, fv.value FROM file_release_value fv JOIN book bk ON bk.item_id = ?
			WHERE fv.file_id = ? AND fv.release_mbid NOT IN ('', lower(COALESCE(bk.mbid, ''))) AND fv.field IN (`+quotedList(model.BookReleaseFields())+`)`, itemID, fileID)
		if err != nil {
			return err
		}
		for field, value := range strips {
			if !strings.EqualFold(value, bookFieldValue(field, *b)) {
				continue
			}
			if err := noteOwedStripTx(ctx, tx, []int64{fileID}, field, model.OwedStrip{Values: []string{value}}, model.Attribution{Source: model.SourceUser}); err != nil {
				return err
			}
		}
	}
	strips, err := queryStrips(ctx, tx, `SELECT tag_key, strip FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ?
		AND tag_key IN (`+quotedList(model.BookReleaseFields())+`) AND strip <> ''`, fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	if err != nil || len(strips) == 0 {
		return err
	}
	if changed && itemID != 0 {
		was, _, err := loadBookForEditTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc([]string{"asin", "isbn"}, func(f string) bool {
			states := bookFieldValue(f, *b)
			return states != "" && !strings.EqualFold(states, strips[f]) && !strings.EqualFold(states, bookFieldValue(f, was))
		}) {
			return ownValuesTx(ctx, tx, fileID, model.BookReleaseFields())
		}
	}
	for field, strip := range strips {
		if strings.EqualFold(strip, bookFieldValue(field, *b)) {
			copyBookField(b, model.Book{}, field)
		}
	}
	return nil
}

// queryStrips reads rows of a field and the value a file is to give up of it.
func queryStrips(ctx context.Context, tx *sql.Tx, q string, args ...any) (map[string]string, error) {
	out := map[string]string{}
	err := queryEach(ctx, tx, q, args, func(scan func(...any) error) error {
		var field, value string
		err := scan(&field, &value)
		out[field] = value
		return err
	})
	return out, err
}

// partKeyTx is the key a book's part goes by: the one its tags make, or where that is an identifier a
// tag write put in the file and no book has it any more, the one they make without. A part a
// corrected id could not be written to, or one that was in the trash then, says the old one still.
func partKeyTx(ctx context.Context, tx *sql.Tx, log logger, in model.PutScannedBookInput) (string, *resolvedItem, error) {
	adopt := bookAdoptKey{author: in.Book.Author, title: in.Item.Title, path: in.File.Path, position: in.Position, placed: !in.PlaceUnstated, libraryID: in.LibraryID}
	key := in.Item.IdentityKey
	found, err := resolveItemTx(ctx, tx, log, model.KindBook, key, adopt)
	if err != nil || found.id != 0 || in.Assigned != nil || in.Adopted || !strings.HasPrefix(key, bookASINKeyPrefix) && !strings.HasPrefix(key, bookISBNKeyPrefix) {
		return key, found, err
	}
	written, err := queryStrips(ctx, tx, `SELECT field, value FROM gone_release_value WHERE essence_hash = ?1 AND NOT EXISTS (SELECT 1 FROM file WHERE path = ?2)
		UNION ALL SELECT fv.field, fv.value FROM file_release_value fv JOIN file f ON f.id = fv.file_id WHERE f.path = ?2 AND fv.release_mbid <> ''`,
		in.File.EssenceHash, in.File.Path)
	if err != nil {
		return key, found, err
	}
	bare := in.Book
	for _, f := range []string{"asin", "isbn"} {
		if v := written[f]; v != "" && strings.EqualFold(v, bookFieldValue(f, bare)) {
			copyBookField(&bare, model.Book{}, f)
		}
	}
	without := identity.BookKey(bare.ASIN, bare.ISBN, bare.Author, in.Item.Title, bare.Edition)
	if without == key || without == "" {
		return key, found, nil
	}
	of, err := resolveItemTx(ctx, tx, log, model.KindBook, without, adopt)
	if err != nil || of.id == 0 {
		return key, found, err
	}
	return without, of, nil
}

// settleBookStripsTx drops the strips a book's parts owe of a value the book has come to have again.
func settleBookStripsTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE file_id IN (SELECT file_id FROM item_file WHERE item_id = ?1) AND origin = ?2 AND code = ?3
		AND tag_key IN (`+quotedList(model.BookReleaseFields())+`) AND strip <> '' AND strip = (SELECT CASE tag_key WHEN 'asin' THEN asin WHEN 'isbn' THEN isbn ELSE publisher END
			FROM book WHERE item_id = ?1) COLLATE NOCASE`, itemID, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	return err
}
