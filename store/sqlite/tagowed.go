package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// noteOwedItemTx records, inside the edit that changed them, that an item's files lag the
// catalog on keys (model.DiagTagWriteOwed), set by attr. An episode, whose tags are its
// feed's, and a file several items share or one carrying a cue window are left out: no
// write-back can ever pay those.
func noteOwedItemTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string, keys []string, attr model.Attribution) error {
	if len(keys) == 0 || (kind != string(model.KindTrack) && kind != string(model.KindBook)) {
		return nil
	}
	ids, err := owableItemFilesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	return noteOwedTx(ctx, tx, ids, keys, attr)
}

// owableItemFilesTx lists the files of an item a write-back can reach.
func owableItemFilesTx(ctx context.Context, tx *sql.Tx, itemID int64) ([]int64, error) {
	return queryInt64sTx(ctx, tx, `SELECT f.id FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND NOT `+fileSharedOrVirtualExpr, itemID)
}

// noteOwedMembersTx is noteOwedItemTx over the member files an entity's values are
// written to: an id's in every one, and another's where they take it (takingValues).
func noteOwedMembersTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, entityID int64, keys []string, attr model.Attribution) error {
	var ids, values []string
	for _, k := range keys {
		if strings.HasSuffix(k, ".mbid") {
			ids = append(ids, k)
		} else {
			values = append(values, k)
		}
	}
	for _, of := range []struct {
		keys []string
		list func(context.Context, *sql.Tx, model.MergeEntity, int64) ([]int64, error)
	}{{ids, owableMemberFilesTx}, {values, owableValueFilesTx}} {
		if len(of.keys) == 0 {
			continue
		}
		files, err := of.list(ctx, tx, et, entityID)
		if err != nil {
			return err
		}
		if err := noteOwedTx(ctx, tx, files, of.keys, attr); err != nil {
			return err
		}
	}
	return nil
}

// noteOwedCopiesTx owes copies of an entity's tracks a value it was given, but for those of a track
// that speaks for itself in it.
func noteOwedCopiesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, copies []int64, field string, attr model.Attribution) error {
	if et == model.MergeAlbum && slices.Contains(writtenValueFields, field) {
		own, err := ownValueFilesTx(ctx, tx, field, copies)
		if err != nil {
			return err
		}
		copies = slices.DeleteFunc(slices.Clone(copies), func(f int64) bool { return slices.Contains(own, f) })
	}
	return noteOwedTx(ctx, tx, copies, []string{string(et) + "." + field}, attr)
}

// owableMemberFilesTx lists the member files of an entity a write-back can reach.
func owableMemberFilesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, entityID int64) ([]int64, error) {
	return queryInt64sTx(ctx, tx, "SELECT DISTINCT f.id "+entityMemberFilesFrom(et)+
		" AND NOT "+fileSharedOrVirtualExpr, entityID)
}

// owableValueFilesTx is owableMemberFilesTx for a value of the entity's other than its id.
func owableValueFilesTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, entityID int64) ([]int64, error) {
	return queryInt64sTx(ctx, tx, "SELECT DISTINCT f.id "+entityMemberFilesFrom(et)+takingValues(et)+
		" AND NOT "+fileSharedOrVirtualExpr, entityID)
}

// noteOwedTx writes the owed rows, naming attr as the setter of each value; a key owed
// already takes the new setter, and keeps what its payment strips.
func noteOwedTx(ctx context.Context, tx *sql.Tx, fileIDs []int64, keys []string, attr model.Attribution) error {
	now := nowNS()
	for _, id := range fileIDs {
		for _, k := range keys {
			if err := upsertFileDiagnosticTx(ctx, tx, id, model.OriginEdit, "", model.FileDiagnostic{
				Code: model.DiagTagWriteOwed, Severity: model.SeverityInfo, TagKey: k,
				Detail: owedDetail(k, true), Source: attr.Source, Provider: attr.Provider, Writes: true,
			}, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// owedDetail is an owed row's detail, for one whose payment writes the catalog's value and for one that
// only takes off what the catalog gave up.
func owedDetail(key string, writes bool) string {
	switch {
	case writes:
		return key + " was edited in the catalog and not written to the file"
	case strings.HasSuffix(key, ".mbid"):
		return key + ": the file still names an id the catalog gave up"
	}
	return key + gaveUpValue
}

const gaveUpValue = ": the file still holds a value of a release the catalog gave up"

// owedStripAll is the strip column's spelling of every value the tag holds.
const owedStripAll = "*"

func parseOwedStrip(s string) model.OwedStrip {
	if s == owedStripAll {
		return model.OwedStrip{All: true}
	}
	var out model.OwedStrip
	for id := range strings.SplitSeq(s, "\n") {
		if id != "" {
			out.Values = append(out.Values, id)
		}
	}
	return out
}

func formatOwedStrip(s model.OwedStrip) string {
	if s.All {
		return owedStripAll
	}
	return strings.Join(s.Values, "\n")
}

// noteOwedStripTx owes key (an Owed id) on the files as noteOwedTx does, and adds
// strip to what each row's payment takes off the file. The row writes nothing then, until a later
// plain note (a set, a merge owing the survivor's id) has it write the value too and keeps the strip.
func noteOwedStripTx(ctx context.Context, tx *sql.Tx, fileIDs []int64, key string, strip model.OwedStrip, attr model.Attribution) error {
	if strip.Empty() {
		return nil
	}
	if err := noteOwedTx(ctx, tx, fileIDs, []string{key}, attr); err != nil {
		return err
	}
	for _, id := range fileIDs {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT strip FROM file_diagnostic
			WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ?`,
			id, string(model.OriginEdit), string(model.DiagTagWriteOwed), key).Scan(&cur); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE file_diagnostic SET strip = ?, writes = 0, detail = ?
			WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ?`,
			formatOwedStrip(parseOwedStrip(cur).Merge(strip)), owedDetail(key, false),
			id, string(model.OriginEdit), string(model.DiagTagWriteOwed), key); err != nil {
			return err
		}
	}
	return nil
}

// owedStripTx is what a file's owed row of key takes off it, nothing where it has none.
func owedStripTx(ctx context.Context, tx *sql.Tx, fileID int64, key string) (model.OwedStrip, error) {
	var strip string
	err := tx.QueryRowContext(ctx, "SELECT strip FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ?",
		fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), key).Scan(&strip)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return parseOwedStrip(strip), err
}

// idsNamedTx lists, for each of files that names one, the ids an album or a release group holds
// that the file's tags name (file.release_mbid), so a clear owes a strip only there.
func idsNamedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, held heldIDs, files []int64) (map[int64][]string, error) {
	named := make(map[int64][]string, len(files))
	for _, id := range held.ids() {
		naming, err := filesNamingTx(ctx, tx, et, id, files)
		if err != nil {
			return nil, err
		}
		for _, f := range naming {
			named[f] = append(named[f], id)
		}
	}
	return named, nil
}

// filesNamingTx lists those of files whose tags name id as the release or, for a release
// group, as its id.
func filesNamingTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id string, files []int64) ([]int64, error) {
	col := "release_mbid"
	if et == model.MergeReleaseGroup {
		col = "release_group_mbid"
	}
	return queryInt64sTx(ctx, tx, `SELECT id FROM file WHERE id IN `+inArray+` AND `+col+` = ? ORDER BY id`, idArray(files), id)
}

// keepIDReachTx carries over where the id an album or a release group holds reached, for an
// edit that keeps the id under attr, read before the edit's curation row replaces the one it
// had. Kept by another hand, an id enrichment set is owed on the member files that do not name
// it, as owed rows track a hand's id. Kept as enrichment's, the files that do are returned, for
// the caller to stamp at the new row's time, as stamps track enrichment's. An id the key holds
// came from member tags and needs neither.
func keepIDReachTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, entityID int64, id string, attr model.Attribution) ([]int64, error) {
	held, err := heldIDsTx(ctx, tx, table, entityID)
	if err != nil || held.key == id {
		return nil, err
	}
	files, err := owableMemberFilesTx(ctx, tx, et, entityID)
	if err != nil {
		return nil, err
	}
	naming, err := filesNamingTx(ctx, tx, et, id, files)
	if err != nil || attr.Source == model.SourceEnrichment {
		return naming, err
	}
	var source string
	err = tx.QueryRowContext(ctx, `SELECT source FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = 'mbid' AND value = ? COLLATE NOCASE`,
		string(et), entityID, id).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) || err == nil && source != string(model.SourceEnrichment) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lacking := slices.DeleteFunc(slices.Clone(files), func(f int64) bool { return slices.Contains(naming, f) })
	return nil, noteOwedTx(ctx, tx, lacking, []string{string(et) + ".mbid"}, attr)
}

// idStampColumn is the file column that records enrichment's id of the album or the release
// group et names reaching the file (SettleEnrichmentWrite), "" for another entity.
func idStampColumn(et model.MergeEntity) string {
	switch et {
	case model.MergeAlbum:
		return "enrich_album_id_settled_at"
	case model.MergeReleaseGroup:
		return "enrich_group_id_settled_at"
	}
	return ""
}

// stampIDTx stamps the files at, for an enrichment id of the entity type et they name.
func stampIDTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, files []int64, at int64) error {
	col := idStampColumn(et)
	if col == "" || len(files) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE file SET `+col+` = ? WHERE id IN `+inArray+` AND `+col+` < ?`, at, idArray(files), at)
	return err
}

// SettleEntityIDWrite records that a write-back put the id an album or a release group holds
// on files, stamping them as enrichment's own tag write does when the id is enrichment's, so
// that none owes it again. The owed rows a hand's id is tracked by are paid by the write itself
// (SettleTagWriteOwed).
func (s *Store) SettleEntityIDWrite(ctx context.Context, et model.MergeEntity, entityPID model.PID, files []model.PID) error {
	const op = "store.SettleEntityIDWrite"
	table, ok := entityTableFor(et)
	if !ok || idStampColumn(et) == "" || len(files) == 0 {
		return nil
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var at int64
		err := tx.QueryRowContext(ctx, `SELECT `+enrichedIDAt(table, "e")+` FROM `+table+` e WHERE e.pid = ?`, string(entityPID)).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) || err == nil && at == 0 {
			return nil
		}
		var ids []int64
		if err == nil {
			ids, err = queryInt64sTx(ctx, tx, `SELECT id FROM file WHERE pid IN `+inArray, pidArray(files))
		}
		if err == nil {
			err = stampIDTx(ctx, tx, et, ids, at)
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// noteNamedStripsTx owes key's strip on each of files of the ids named holds for it, the
// ids it can name of an entity a clear took them from or a detach left, or the tag whole.
// A file naming none has nothing to strip and agrees with the entity, which holds no id
// for it any more: its row owing a set alone goes, and one carrying an earlier strip keeps
// that alone.
func noteNamedStripsTx(ctx context.Context, tx *sql.Tx, files []int64, named map[int64][]string, key string, whole bool, attr model.Attribution) error {
	var none, order []int64
	same := map[string][]int64{}
	sigOf := func(ids []string) string {
		if whole {
			return owedStripAll
		}
		return strings.Join(ids, "\n")
	}
	for _, f := range files {
		ids := named[f]
		if len(ids) == 0 {
			none = append(none, f)
			continue
		}
		sig := sigOf(ids)
		if same[sig] == nil {
			order = append(order, f)
		}
		same[sig] = append(same[sig], f)
	}
	for _, first := range order {
		strip := model.OwedStrip{All: whole}
		if !whole {
			strip.Values = named[first]
		}
		if err := noteOwedStripTx(ctx, tx, same[sigOf(named[first])], key, strip, attr); err != nil {
			return err
		}
	}
	if len(none) == 0 {
		return nil
	}
	where := `file_id IN ` + inArray + ` AND origin = ? AND code = ? AND tag_key = ?`
	args := []any{idArray(none), string(model.OriginEdit), string(model.DiagTagWriteOwed), key}
	if _, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE `+where+` AND strip = ''`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE file_diagnostic SET writes = 0, detail = ? WHERE `+where+` AND strip <> ''`,
		append([]any{owedDetail(key, false)}, args...)...)
	return err
}

// OwedStrips returns, for each of files whose owed row for key carries one, what paying
// the row takes off the file.
func (s *Store) OwedStrips(ctx context.Context, key string, files []model.PID) (map[model.PID]model.OwedStrip, error) {
	const op = "store.OwedStrips"
	out := map[model.PID]model.OwedStrip{}
	err := chunkSlice(uniquePIDs(files), idBatchSize, func(chunk []model.PID) error {
		rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, d.strip FROM file f
			JOIN file_diagnostic d ON d.file_id = f.id AND d.origin = ? AND d.code = ? AND d.tag_key = ?
			WHERE f.pid IN `+inArray+` AND d.strip <> ''`,
			string(model.OriginEdit), string(model.DiagTagWriteOwed), key, pidArray(chunk))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pid, strip string
			if err := rows.Scan(&pid, &strip); err != nil {
				return err
			}
			out[model.PID(pid)] = parseOwedStrip(strip)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// SettleOwedStrips records that a write took off a file what its owed rows for keys said
// to strip. Each row goes, unless the album or release group the file's item sits under
// holds an id a user set, which the file still lacks: that row stays, owing the set.
func (s *Store) SettleOwedStrips(ctx context.Context, filePID model.PID, keys []string) error {
	const op = "store.SettleOwedStrips"
	if len(keys) == 0 {
		return nil
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		fileID, err := idByPIDTx(ctx, tx, "file", filePID, op)
		if err != nil {
			return err
		}
		return waxerr.Wrap(waxerr.CodeIO, op, settleOwedStripsTx(ctx, tx, fileID, keys))
	})
}

func settleOwedStripsTx(ctx context.Context, tx *sql.Tx, fileID int64, keys []string) error {
	if err := settleStripsTx(ctx, tx, fileID, keys, "strip <> ''"); err != nil {
		return err
	}
	return overwrittenTx(ctx, tx, fileID, keys)
}

// overwrittenTx forgets what the enrichment tag write put in a file under keys, once another write has
// taken it off or put another value in its place.
func overwrittenTx(ctx context.Context, tx *sql.Tx, fileID int64, keys []string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM file_release_value WHERE file_id = ? AND field IN (SELECT value FROM json_each(?))", fileID, jsonOf(keys))
	return err
}

// settleStripsTx settles the strips a file owes on keys that cond, over the strip column, holds
// for: a row goes, but for one that owes an id or a value somebody set as well, which goes on
// owing that.
func settleStripsTx(ctx context.Context, tx *sql.Tx, fileID int64, keys []string, cond string) error {
	if len(keys) == 0 {
		return nil
	}
	var albumSet, groupSet bool
	err := tx.QueryRowContext(ctx, `SELECT `+userIDSetOn("album", "al")+` AND COALESCE(al.mbid, '') <> '', COALESCE(`+userIDSetOn("release_group", "rg")+` AND COALESCE(rg.mbid, '') <> '', 0)
		FROM item_file itf JOIN track t ON t.item_id = itf.item_id JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE itf.file_id = ? LIMIT 1`, fileID).Scan(&albumSet, &groupSet)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, key := range keys {
		held := key == model.OwedAlbumMBID && albumSet || key == model.OwedReleaseGroupMBID && groupSet
		if field, of := strings.CutPrefix(key, "album."); of && field != "mbid" {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM item_file itf JOIN track t ON t.item_id = itf.item_id
				JOIN entity_curation ec ON ec.entity_type = 'album' AND ec.entity_id = t.album_id AND ec.field = ?2 AND `+somebodyGave+`
				WHERE itf.file_id = ?1)`, fileID, field).Scan(&held); err != nil {
				return err
			}
		} else if slices.Contains(model.BookReleaseFields(), key) {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ? AND writes = 1)`,
				fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), key).Scan(&held); err != nil {
				return err
			}
		}
		q := `DELETE FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ? AND ` + cond
		args := []any{fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed), key}
		if held {
			q = `UPDATE file_diagnostic SET strip = '', writes = 1, detail = ? WHERE file_id = ? AND origin = ? AND code = ? AND tag_key = ? AND ` + cond
			args = append([]any{owedDetail(key, true)}, args...)
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

// SettleTagWriteOwed clears a file's owed rows for fields, once a write-back landed them.
func (s *Store) SettleTagWriteOwed(ctx context.Context, filePID model.PID, fields []string) error {
	const op = "store.SettleTagWriteOwed"
	if len(fields) == 0 {
		return nil
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		fileID, err := idByPIDTx(ctx, tx, "file", filePID, op)
		if err != nil {
			return err
		}
		if err := settleTagWriteOwedTx(ctx, tx, fileID, fields); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
}

func settleTagWriteOwedTx(ctx context.Context, tx *sql.Tx, fileID int64, fields []string) error {
	if slices.Contains(fields, "date") {
		fields = append(slices.Clone(fields), "year") // which the tag says too
	}
	// A track's own label goes in the same tag as its album's.
	claimed, err := claimedTx(ctx, tx, fileID, fields)
	if err != nil {
		return err
	}
	fields = append(slices.Clone(fields), ownValueKeys(claimed)...)
	if err := deleteOwedTx(ctx, tx, "file_id = ?", fileID, withOwedTwins(fields)); err != nil {
		return err
	}
	if err := settleOwnByAlbumTx(ctx, tx, fileID, fields); err != nil {
		return err
	}
	return overwrittenTx(ctx, tx, fileID, fields)
}

// owedTwins pairs the scalar spelling of a column with its credit's, which share the tags
// a write-back writes, so one landing pays an owed row about the other. A scan settles them
// the same way, as one column.
var owedTwins = func() map[string]string {
	twins := map[string]string{}
	for col, role := range map[string]model.ContributorRole{
		"artist": model.RoleArtist, "album_artist": model.RoleAlbumArtist, "composer": model.RoleComposer,
		"author": model.RoleAuthor, "narrator": model.RoleNarrator,
	} {
		twins[col] = model.CreditField(role)
		twins[model.CreditField(role)] = col
	}
	return twins
}()

// twinOf returns the other name of the column field names: a credit's plain field and back
// (owedTwins), and an item's date for its year and back.
func twinOf(field string) (string, bool) {
	switch field {
	case "year":
		return "date", true
	case "date":
		return "year", true
	}
	twin, ok := owedTwins[field]
	return twin, ok
}

// twinOfSQL is twinOf of the field col holds, NULL for one that goes by a single name.
func twinOfSQL(col string) string {
	var b strings.Builder
	b.WriteString("CASE " + col + " WHEN 'year' THEN 'date' WHEN 'date' THEN 'year'")
	for _, f := range slices.Sorted(maps.Keys(owedTwins)) {
		b.WriteString(" WHEN '" + f + "' THEN '" + owedTwins[f] + "'")
	}
	return b.String() + " END"
}

// withOwedTwins adds the other spelling of each credit and plain field that has one.
func withOwedTwins(fields []string) []string {
	out := slices.Clone(fields)
	for _, f := range fields {
		if twin, ok := owedTwins[f]; ok && !slices.Contains(out, twin) {
			out = append(out, twin)
		}
	}
	return out
}

// deleteOwedTx deletes the owed rows naming fields on the files where picks them.
func deleteOwedTx(ctx context.Context, tx *sql.Tx, where string, arg any, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	args := make([]any, 0, len(fields)+3)
	args = append(args, arg, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	for _, f := range fields {
		args = append(args, f)
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE `+where+`
		AND origin = ? AND code = ? AND tag_key IN `+placeholders(len(fields)), args...)
	return err
}

// owedFieldsTx lists the fields a file's owed rows name.
func owedFieldsTx(ctx context.Context, tx *sql.Tx, fileID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT tag_key FROM file_diagnostic
		WHERE file_id = ? AND origin = ? AND code = ?`, fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// scanSettle is what a scan put knows that pays owed rows: what the file says, from
// before the lock overlay, and what the put did with it.
type scanSettle struct {
	isBook              bool
	fileTitle, title    itemTitle
	fileTrack, track    model.Track         // a track's values before and after the overlay
	fileBook            model.Book          // a book part's values before the overlay
	bookRederived       bool                // upsertBook rewrote the book's unlocked fields
	preserveLocks       bool                // a locked field kept its catalog value
	derived             []string            // fields the file's tags do not state (PutScannedTrackInput.Derived)
	cover               examinedArt         // the scanned cover; the file's own when Source is tag
	acquisitionRecorded bool                // the put recorded an acquisition from the tags
	fileTags            map[string][]string // the file's custom tags
	tagsReplaced        []string            // the custom tag keys the put took from this file
	copyTags            copyTags            // of a copy, whose tags are its own
}

// settleOwedByScanTx clears the owed rows a scan put pays, and has the file owe a person's locked
// edit its tags contradict by now (oweLockedEditsTx). A row goes from this file once
// the catalog holds what the file says, and from every file of the item once the put
// re-derived the value from disk, since the edit the rows were about is then gone.
//
// An item field or credit goes from this file when the file's value is the catalog's
// after the put (an unlocked track field is, once the put re-derived it rather than kept
// an enrichment fill over a silent file), and a book's from every part when upsertBook
// re-derived it unlocked from the primary part. A locked value the
// file's tags do not state stays owed even when a fallback reproduces it. The cover goes
// everywhere once the item's front came from disk, and from this file when its embedded
// picture is the catalog's; an acquisition goes when the put recorded one from the tags,
// which undoes a clear; an album or release-group id goes when the file names the one the
// item now sits under, which a re-resolving scan restores after a clear or a detach. A
// custom tag goes from this file when the file's values are the catalog's, and from
// every file once the put replaced the catalog's values with the file's. An artist's id goes
// once the file lists it and none taken back, and is owed by a file that comes to credit the
// artist without it and could list it (settleArtistIDOwedTx). A value a track keeps for its album or its release
// group goes once the file states the one they hold (statesEntityValueTx). An entity's sort and
// an album's cover are never re-derived by a scan, so only the write-back that lands them pays
// those; an item that moves off the entity drops them (dropLeftAlbumOwedTx, settleArtistSortOwedTx). A year or a date
// goes once the file says the one a write would leave it with (fileDateExpr), its original date
// giving it included.
func settleOwedByScanTx(ctx context.Context, tx *sql.Tx, fileID, itemID int64, s scanSettle) error {
	owed, err := owedFieldsTx(ctx, tx, fileID)
	if err != nil {
		return err
	}
	artistIDs := slices.Contains(owed, model.OwedArtistMBID)
	if !artistIDs {
		if err := tx.QueryRowContext(ctx, "SELECT "+editedIDCredited+" OR "+idRefused("?2"), itemID, fileID).Scan(&artistIDs); err != nil {
			return err
		}
	}
	if artistIDs {
		if err := settleArtistIDOwedTx(ctx, tx, fileID, s.copyTags); err != nil {
			return err
		}
	}
	if s.preserveLocks {
		edits, err := oweLockedEditsTx(ctx, tx, fileID, itemID, s.isBook)
		if err != nil {
			return err
		}
		owed = append(owed, edits...)
	}
	if len(owed) == 0 {
		return nil
	}
	var here, everywhere []string
	var locked map[string]bool
	lockedFields := func() (map[string]bool, error) {
		if locked == nil && s.preserveLocks {
			m, err := lockedRowsTx(ctx, tx, itemID)
			if err != nil {
				return nil, err
			}
			day := m["date"]
			withTwinLocks(m)
			m["date"] = day // which a lock on the year leaves to the file
			locked = m
		}
		return locked, nil
	}
	// lockedFallback reports a column whose value only a lock and a fallback agree on:
	// the file's tags do not state it, so agreeing with the catalog pays nothing.
	lockedFallback := func(col string) (bool, error) {
		if !slices.Contains(s.derived, col) {
			return false, nil
		}
		l, err := lockedFields()
		return l[col], err
	}
	// paid settles a field this file says, on every file once the put re-derived it from the
	// first part of a book.
	paid := func(f string) error {
		if !s.bookRederived {
			here = append(here, f)
			return nil
		}
		l, err := lockedFields()
		if l[f] {
			here = append(here, f)
		} else {
			everywhere = append(everywhere, f)
		}
		return err
	}
	var stored *model.Book
	// The item's custom tags and the file's, by canonical key, read on the first owed tag.
	var catalogTags, fileTags map[string][]string
	for _, f := range owed {
		switch {
		case f == "art":
			paidAll, paidHere, err := owedCoverPaidTx(ctx, tx, itemID, s.cover)
			if err != nil {
				return err
			}
			if paidAll {
				everywhere = append(everywhere, f)
			} else if paidHere {
				here = append(here, f)
			}
		case f == "acquisition":
			if s.acquisitionRecorded {
				everywhere = append(everywhere, f)
			}
		case f == "album.mbid" || f == "release_group.mbid":
			album, group, err := itemReleaseIDsTx(ctx, tx, itemID)
			if err != nil {
				return err
			}
			if (f == "album.mbid" && strings.EqualFold(album, s.fileTrack.MBReleaseID)) ||
				(f == "release_group.mbid" && strings.EqualFold(group, s.fileTrack.MBReleaseGroupID)) {
				here = append(here, f)
			}
		case strings.HasPrefix(f, "album.") || strings.HasPrefix(f, "artist.") || strings.HasPrefix(f, "release_group."):
			// An entity's value ("album.label", "album.art"). A scan derives none of them from
			// this file alone, but one the file states by now is no longer owed.
			agrees, err := statesEntityValueTx(ctx, tx, itemID, f, s.fileTrack)
			if err != nil {
				return err
			}
			if agrees {
				here = append(here, f)
			}
		case strings.HasPrefix(f, "tag."):
			key, _ := model.CutTagPrefix(f)
			if slices.Contains(s.tagsReplaced, key) {
				everywhere = append(everywhere, f)
				continue
			}
			if catalogTags == nil {
				if catalogTags, err = loadItemTagsTx(ctx, tx, itemID); err != nil {
					return err
				}
				fileTags = canonicalTags(s.fileTags)
			}
			if slices.Equal(fileTags[key], catalogTags[key]) {
				here = append(here, f)
			}
		case f == "title" || f == "title_sort":
			held, err := lockedFallback(f)
			if err != nil {
				return err
			}
			if scanFieldValue(f, s.fileTitle, model.Track{}) == scanFieldValue(f, s.title, model.Track{}) && !held {
				here = append(here, f)
			}
		case f == "year" || f == "date":
			// A clear leaves the original date, so a file with only that one has taken it.
			year := s.track.Year
			if s.isBook {
				if err := tx.QueryRowContext(ctx, "SELECT COALESCE(year, 0) FROM book WHERE item_id = ?", itemID).Scan(&year); err != nil {
					return err
				}
			}
			says, err := fileSaysDateTx(ctx, tx, fileID, itemID, f)
			if err == nil && (says || year == 0 && slices.Contains(s.derived, f)) {
				err = paid(f)
			}
			if err != nil {
				return err
			}
		case s.isBook:
			col := bookOwedColumn(f)
			if col == "" {
				continue
			}
			// The file is held against the book the catalog holds, since a part that does
			// not own the book's metadata never wrote it, and a fill the put kept over a
			// silent file was not re-derived from it.
			if stored == nil {
				b, _, err := loadBookForEditTx(ctx, tx, itemID)
				if err != nil {
					return err
				}
				stored = &b
			}
			if !bookFileAgrees(col, s.fileBook, *stored) {
				continue
			}
			if err := paid(f); err != nil {
				return err
			}
		default:
			col := trackColumnOf(f)
			says := slices.Contains(scanFields, col) && scanFieldValue(col, s.fileTitle, s.fileTrack) == scanFieldValue(col, s.title, s.track)
			if role, ok := creditRoleOf(col); ok && !says {
				if says, err = statesCreditTx(ctx, tx, role, s.track.Credits[role], s.fileTrack); err != nil {
					return err
				}
			}
			if !says {
				continue
			}
			held, err := lockedFallback(col)
			if err != nil {
				return err
			}
			if !held {
				here = append(here, f)
			}
		}
	}
	if err := deleteOwedTx(ctx, tx, "file_id = ?", fileID, here); err != nil {
		return err
	}
	return deleteOwedTx(ctx, tx, "file_id IN (SELECT file_id FROM item_file WHERE item_id = ?)", itemID, everywhere)
}

// oweLockedEditsTx has a file owe each value of its item that somebody gave it and locked, and that
// it does not owe already, and returns them for settleOwedByScanTx, which holds the file's tags
// against them and drops the ones it says. A lock on what the files said is no edit, and what an
// enrichment or a normalize pass gave is written by a pass of its own. Nor does a file owe again what
// a write since the edit found it cannot hold (itemTagKey).
func oweLockedEditsTx(ctx context.Context, tx *sql.Tx, fileID, itemID int64, book bool) ([]string, error) {
	var out []string
	owing := map[model.Attribution][]string{}
	err := queryEach(ctx, tx, `SELECT fp.field, fp.source, COALESCE(fp.provider, ''), COALESCE((SELECT group_concat(d.tag_key, char(10)) FROM file_diagnostic d
				WHERE d.file_id = ?1 AND d.origin = 'edit' AND d.code = 'tag_write_lost' AND d.seen_at >= fp.updated_at), '')
		FROM field_provenance fp JOIN file f ON f.id = ?1
		WHERE fp.item_id = ?2 AND fp.locked = 1 AND fp.source NOT IN ('tag', 'enrichment', 'normalize') AND NOT `+fileSharedOrVirtualExpr+`
			AND NOT EXISTS (SELECT 1 FROM file_diagnostic d WHERE d.file_id = ?1 AND d.origin = 'edit' AND d.code = 'tag_write_owed' AND d.tag_key = fp.field)
		ORDER BY fp.field`, []any{fileID, itemID}, func(scan func(...any) error) error {
		var field, lost string
		var by model.Attribution
		if err := scan(&field, &by.Source, &by.Provider, &lost); err != nil {
			return err
		}
		if slices.Contains(strings.Split(lost, "\n"), itemTagKey(field, book)) {
			return nil
		}
		key, custom := model.CutTagPrefix(field)
		if custom && !model.IsRetargetedTagKey(key) || field == "title" || field == "title_sort" || book && bookOwedColumn(field) != "" || !book && slices.Contains(scanFields, trackColumnOf(field)) {
			out, owing[by] = append(out, field), append(owing[by], field)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for by, fields := range owing {
		if err := noteOwedTx(ctx, tx, []int64{fileID}, fields, by); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// trackTagKeys and bookTagKeys are the tags a write-back puts an item's fields in where that is not
// the field's own name. A test holds them to meta's.
var (
	trackTagKeys = map[string]string{"year": "RECORDINGDATE", "date": "RECORDINGDATE", "track_no": "TRACKNUMBER", "disc_no": "DISCNUMBER", "mbid": "MUSICBRAINZ_TRACKID", "explicit": "ITUNESADVISORY", "country": "RELEASECOUNTRY"}
	bookTagKeys  = map[string]string{"title": "ALBUM", "title_sort": "ALBUMSORT", "author": "ALBUMARTIST", "author_sort": "ALBUMARTISTSORT",
		"series": "GROUPING", "year": "RECORDINGDATE", "date": "RECORDINGDATE", "publisher": "LABEL", "mbid": "MUSICBRAINZ_ALBUMID"}
)

// itemTagKey is the tag a write-back puts a field of an item in, which a value it lost is recorded
// under.
func itemTagKey(field string, book bool) string {
	if key, custom := model.CutTagPrefix(field); custom {
		return key
	}
	if role, ok := creditRoleOf(field); ok {
		return strings.ToUpper(string(role))
	}
	keys := trackTagKeys
	if book {
		field, keys = cmp.Or(bookOwedColumn(field), field), bookTagKeys
	} else {
		field = trackColumnOf(field)
	}
	return cmp.Or(keys[field], strings.ToUpper(strings.ReplaceAll(field, "_", "")))
}

// statesEntityValueTx reports whether a file's own tags state the value the album or the release
// group its track sits on holds under an owed key, one a track keeps for them (fromFiles).
func statesEntityValueTx(ctx context.Context, tx *sql.Tx, itemID int64, key string, file model.Track) (bool, error) {
	typ, field, _ := strings.Cut(key, ".")
	if !fromFiles(model.MergeEntity(typ), field) {
		return false, nil
	}
	var value string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(`+map[string]string{"album": "al", "release_group": "rg"}[typ]+`.`+field+`, '') FROM track t
		JOIN album al ON al.id = t.album_id LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE t.item_id = ?`, itemID).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && value == scanFieldValue(field, itemTitle{}, file), err
}

// canonicalTags returns a file's custom tags under their canonical keys, cleaned as the
// catalog stores them.
func canonicalTags(tags map[string][]string) map[string][]string {
	out := make(map[string][]string, len(tags))
	for k, vs := range tags {
		if canon, ok := model.CanonicalTagKey(k); ok {
			if clean := model.CleanTagValues(vs); len(clean) > 0 {
				out[canon] = clean
			}
		}
	}
	return out
}

// bookOwedColumn maps an owed key on a book to the bookScanFields value it describes, the
// author and narrator credits onto the displays they write, or "" for none.
func bookOwedColumn(f string) string {
	switch f {
	case model.CreditField(model.RoleAuthor):
		return "author"
	case model.CreditField(model.RoleNarrator):
		return "narrator"
	}
	if slices.Contains(bookScanFields, f) {
		return f
	}
	return ""
}

// bookFileAgrees reports whether a part's file states the value the catalog holds for col.
// An entity-backed name compares folded, since the entity keeps its own spelling.
func bookFileAgrees(col string, file, stored model.Book) bool {
	switch col {
	case "series":
		return identity.MatchKey(file.Series) == identity.MatchKey(stored.Series)
	case "credit.translator":
		return foldedNamesEqual(file.Translators, stored.Translators)
	case "credit.editor":
		return foldedNamesEqual(file.Editors, stored.Editors)
	}
	return bookFieldValue(col, file) == bookFieldValue(col, stored)
}

// owedCoverPaidTx reports whether a put paid an owed cover: on every file once the item's
// front came from disk (a tag or a sidecar, so the curated cover is gone), or on this
// one when its own embedded picture is the front the catalog holds. scanned is the
// picture as the catalog keeps it, examined ahead of the write, so an oversized picture
// the catalog scaled compares by its stored hash whether the file carries the stored
// bytes or the arrival they were scaled from. A cleared front and a file with no
// embedded picture agree too.
func owedCoverPaidTx(ctx context.Context, tx *sql.Tx, itemID int64, scanned examinedArt) (all, here bool, err error) {
	var hash, source string
	err = tx.QueryRowContext(ctx, `SELECT source_hash, source FROM art_map
		WHERE entity_type = 'track' AND entity_id = ? AND role = 'front'`, itemID).Scan(&hash, &source)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	if source == string(model.SourceTag) || source == string(model.SourceSidecar) {
		return true, false, nil
	}
	embedded := ""
	if scanned.present() && scanned.img.Source == model.SourceTag {
		embedded = scanned.img.Hash
	}
	return false, embedded == hash, nil
}

// itemReleaseIDsTx returns the MusicBrainz ids of the album and release group a track
// sits under, empty where there is none.
func itemReleaseIDsTx(ctx context.Context, tx *sql.Tx, itemID int64) (album, group string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(al.mbid, ''), COALESCE(rg.mbid, '') FROM track t
		LEFT JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id
		WHERE t.item_id = ?`, itemID).Scan(&album, &group)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return album, group, err
}
