package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/colespringer/waxbin/model"
)

// trashOneFile catalogs a track and journals its file into the trash, returning
// the entry.
func trashOneFile(t *testing.T, st *Store, libID int64, path, essence string) model.TrashEntry {
	t.Helper()
	ctx := context.Background()
	putTrack(t, st, libID, trackSpec{path: path, essence: essence, content: essence + "c", title: path, artist: "A"})
	var filePID model.PID
	if err := st.rdb().QueryRowContext(ctx, "SELECT pid FROM file WHERE path=?", []byte(path)).Scan(&filePID); err != nil {
		t.Fatalf("file pid: %v", err)
	}
	tpidres, err := st.TrashFile(ctx, model.TrashFileInput{
		FilePID: filePID, TrashPath: []byte(path + ".trash"), TrashDisplay: path + ".trash",
	})
	if err != nil {
		t.Fatalf("TrashFile: %v", err)
	}
	tpid := tpidres.TrashPID
	entry, err := st.ActiveTrashByPID(ctx, tpid)
	if err != nil {
		t.Fatalf("ActiveTrashByPID: %v", err)
	}
	return *entry
}

// hasItemUpdate reports whether the change set carries an item update for pid. The
// same-named helper beside the archive tests lives in the external test package and
// is not reachable from here.
func hasItemUpdate(changes []model.Change, pid model.PID) bool {
	for _, c := range changes {
		if c.EntityType == "item" && c.EntityPID == pid && c.Op == model.OpUpdate {
			return true
		}
	}
	return false
}

func trashRowCount(t *testing.T, st *Store, pid model.PID) int {
	t.Helper()
	var n int
	if err := st.rdb().QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM trash WHERE pid = ?", string(pid)).Scan(&n); err != nil {
		t.Fatalf("trash row count: %v", err)
	}
	return n
}

// TestTrashRecordsBookPartItem pins that trashing a non-primary book part journals
// the book it belonged to. Only the first part carries the primary edge, so the
// journal used to land with a blank item for every other part, which both blanked
// the ITEM column in `trash list` and left a later purge with nothing to announce.
func TestTrashRecordsBookPartItem(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	book := putBookPart(t, st, lib.ID, "/lib/book/p1.m4b", "bk1", "e1", 0)
	part2 := putBookPart(t, st, lib.ID, "/lib/book/p2.m4b", "bk1", "e2", 1)

	tpidres, err := st.TrashFile(ctx, model.TrashFileInput{
		FilePID: part2.FilePID, TrashPath: []byte("/lib/t/p2.m4b"), TrashDisplay: "/lib/t/p2.m4b",
	})
	if err != nil {
		t.Fatalf("TrashFile: %v", err)
	}
	tpid := tpidres.TrashPID
	entry, err := st.ActiveTrashByPID(ctx, tpid)
	if err != nil {
		t.Fatalf("ActiveTrashByPID: %v", err)
	}
	if entry.ItemPID != book.ItemPID {
		t.Errorf("trashed part recorded item %q, want the book %q", entry.ItemPID, book.ItemPID)
	}
}

// TestATrashEntryHoldsItsEssenceAndItems: an entry answers the audio its file's row carried
// and the items the file backed, a whole-file item with no window, and keeps both once
// restored.
func TestATrashEntryHoldsItsEssenceAndItems(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	trashed := func(file model.PID, dst string) *model.TrashEntry {
		t.Helper()
		res, err := st.TrashFile(ctx, model.TrashFileInput{FilePID: file, TrashPath: []byte(dst), TrashDisplay: dst})
		if err != nil {
			t.Fatalf("TrashFile: %v", err)
		}
		e, err := st.ActiveTrashByPID(ctx, res.TrashPID)
		if err != nil {
			t.Fatalf("ActiveTrashByPID: %v", err)
		}
		return e
	}
	check := func(name string, e *model.TrashEntry, essence string, item model.PID) {
		t.Helper()
		if e.EssenceHash != essence || len(e.Items) != 1 || e.Items[0] != (model.TrashItem{ItemPID: item}) {
			t.Errorf("%s: essence %q items %+v, want %q and %s with no window", name, e.EssenceHash, e.Items, essence, item)
		}
	}

	track := trashOneFile(t, st, lib.ID, "/lib/a.mp3", "ei1")
	check("track", &track, "ei1", track.ItemPID)

	book := putBookPart(t, st, lib.ID, "/lib/book/p1.m4b", "bk1", "e1", 0)
	part2 := putBookPart(t, st, lib.ID, "/lib/book/p2.m4b", "bk1", "e2", 1)
	check("book part", trashed(part2.FilePID, "/lib/t/p2.m4b"), "e2", book.ItemPID)

	in := trackSpecInput(lib.ID, trackSpec{path: "/lib/bare.mp3", essence: "ei2", content: "c2", title: "Bare", artist: "A"})
	in.File.EssenceHash = ""
	bare, err := st.PutScannedTrack(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	check("no essence", trashed(bare.FilePID, "/lib/t/bare.mp3"), "", bare.ItemPID)

	if err := st.MarkTrashRestored(ctx, track.PID); err != nil {
		t.Fatal(err)
	}
	all, err := st.TrashEntries(ctx, true, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range all {
		if all[i].PID == track.PID {
			check("restored", &all[i], "ei1", track.ItemPID)
			found = true
		}
	}
	if !found {
		t.Errorf("the restored entry is not listed: %+v", all)
	}

	// The journal alone is the same rows in the same order, without their items.
	journal, err := st.TrashJournal(ctx, true, 0, 0)
	if err != nil || len(journal) != len(all) {
		t.Fatalf("journal = %d rows (err %v), want %d", len(journal), err, len(all))
	}
	for i, e := range journal {
		if e.PID != all[i].PID || e.EssenceHash != all[i].EssenceHash || e.TrashDisplay != all[i].TrashDisplay || e.Items != nil {
			t.Errorf("journal row %d = %+v, want %s without items", i, e, all[i].PID)
		}
	}
	if active, err := st.TrashJournal(ctx, false, 0, 1); err != nil || len(active) != 1 || active[0].RestoredAt != 0 {
		t.Errorf("one active journal row = %+v (err %v)", active, err)
	}
}

// TestPurgeEmitsItemDelta pins that dropping a trash row announces itself, including
// for an item whose own columns do not move, and stays quiet where there is nothing
// to announce. A dropped row is dropped in every case: the quiet paths are guards on
// the delta, not on the delete.
func TestPurgeEmitsItemDelta(t *testing.T) {
	t.Parallel()
	t.Run("archived item", func(t *testing.T) {
		st, lib := entityFixture(t)
		ctx := context.Background()
		entry := trashOneFile(t, st, lib.ID, "/lib/a.mp3", "pd1")

		before := latestSeq(t, st)
		if err := st.DeleteTrashRow(ctx, entry.PID); err != nil {
			t.Fatalf("DeleteTrashRow: %v", err)
		}
		changes, err := st.ChangesSince(ctx, before)
		if err != nil {
			t.Fatalf("changes: %v", err)
		}
		if !hasItemUpdate(changes, entry.ItemPID) {
			t.Errorf("no item delta for the purge: %+v", changes)
		}
		if n := trashRowCount(t, st, entry.PID); n != 0 {
			t.Errorf("trash rows left = %d, want 0", n)
		}
		if r := archiveReason(t, st, entry.ItemPID); r != "purge" {
			t.Errorf("archive reason = %q, want purge", r)
		}
	})

	// The book keeps a present part, so its state does not change; the delta is still
	// owed, because that one part's bytes are now unrecoverable.
	t.Run("still-present multi-file book", func(t *testing.T) {
		st, lib := entityFixture(t)
		ctx := context.Background()
		book := putBookPart(t, st, lib.ID, realFile(t, filepath.Join(t.TempDir(), "p1.m4b")), "bk1", "e1", 0)
		part2 := putBookPart(t, st, lib.ID, "/lib/book/p2.m4b", "bk1", "e2", 1)
		tpidres, err := st.TrashFile(ctx, model.TrashFileInput{
			FilePID: part2.FilePID, TrashPath: []byte("/lib/t/p2.m4b"), TrashDisplay: "/lib/t/p2.m4b",
		})
		if err != nil {
			t.Fatalf("TrashFile: %v", err)
		}
		tpid := tpidres.TrashPID
		if s := itemState(t, st, book.ItemPID); s != string(model.StatePresent) {
			t.Fatalf("book state = %q, want present (a surviving part keeps it present)", s)
		}

		before := latestSeq(t, st)
		if err := st.DeleteTrashRow(ctx, tpid); err != nil {
			t.Fatalf("DeleteTrashRow: %v", err)
		}
		changes, err := st.ChangesSince(ctx, before)
		if err != nil {
			t.Fatalf("changes: %v", err)
		}
		if !hasItemUpdate(changes, book.ItemPID) {
			t.Errorf("no item delta for the purged part: %+v", changes)
		}
		if s, r := itemState(t, st, book.ItemPID), archiveReason(t, st, book.ItemPID); s != string(model.StatePresent) || r != "" {
			t.Errorf("book = %q (%q), want present with no reason (the delta carries no column change)", s, r)
		}
	})

	t.Run("tombstoned item", func(t *testing.T) {
		st, lib := entityFixture(t)
		ctx := context.Background()
		entry := trashOneFile(t, st, lib.ID, "/lib/a.mp3", "pd2")
		if _, err := st.wdb().ExecContext(ctx,
			"DELETE FROM playable_item WHERE pid = ?", string(entry.ItemPID)); err != nil {
			t.Fatalf("tombstone the item: %v", err)
		}

		before := latestSeq(t, st)
		if err := st.DeleteTrashRow(ctx, entry.PID); err != nil {
			t.Fatalf("DeleteTrashRow: %v", err)
		}
		if latestSeq(t, st) != before {
			t.Error("a pid with no playable_item row must not earn a delta")
		}
		if n := trashRowCount(t, st, entry.PID); n != 0 {
			t.Errorf("trash rows left = %d, want 0 (the guard is on the delta, not the delete)", n)
		}
	})

	// A row written before the journal recorded book parts correctly, or one for an
	// edge-less file: nothing to name, so nothing is emitted.
	t.Run("empty item pid", func(t *testing.T) {
		st, _ := entityFixture(t)
		ctx := context.Background()
		tpid := model.NewPID()
		if _, err := st.wdb().ExecContext(ctx,
			`INSERT INTO trash (pid, item_pid, orig_path, orig_display, trash_path, trash_display,
				reason, size, trashed_at) VALUES (?,'',?,?,?,?,'user',1,1)`,
			string(tpid), []byte("/lib/x.mp3"), "/lib/x.mp3", []byte("/lib/t/x.mp3"), "/lib/t/x.mp3"); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}

		before := latestSeq(t, st)
		if err := st.DeleteTrashRow(ctx, tpid); err != nil {
			t.Fatalf("DeleteTrashRow: %v", err)
		}
		if latestSeq(t, st) != before {
			t.Error("an itemless row must not earn a delta")
		}
		if n := trashRowCount(t, st, tpid); n != 0 {
			t.Errorf("trash rows left = %d, want 0", n)
		}
	})

	t.Run("missing row", func(t *testing.T) {
		st, _ := entityFixture(t)
		ctx := context.Background()
		before := latestSeq(t, st)
		if err := st.DeleteTrashRow(ctx, "nope"); err != nil {
			t.Fatalf("an unknown pid must stay a silent no-op: %v", err)
		}
		if latestSeq(t, st) != before {
			t.Error("an unknown pid must not emit a delta")
		}
	})
}

func TestTrashEntriesCutoffIsStrict(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	entry := trashOneFile(t, st, lib.ID, "/lib/a.mp3", "te1")

	// The cutoff is strictly before: a row trashed exactly AT the cutoff is kept.
	kept, err := st.TrashEntries(ctx, false, entry.TrashedAt, 0)
	if err != nil {
		t.Fatalf("TrashEntries: %v", err)
	}
	if len(kept) != 0 {
		t.Fatalf("row at the cutoff instant returned (%d rows); strict < violated", len(kept))
	}
	hit, err := st.TrashEntries(ctx, false, entry.TrashedAt+1, 0)
	if err != nil || len(hit) != 1 || hit[0].PID != entry.PID {
		t.Fatalf("row older than the cutoff missing: %v (err %v)", hit, err)
	}
	// Zero cutoff means no age filter.
	all, err := st.TrashEntries(ctx, false, 0, 0)
	if err != nil || len(all) != 1 {
		t.Fatalf("unfiltered = %v (err %v), want the row", all, err)
	}
}

func TestTrashEntriesCutoffExcludesRestored(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	entry := trashOneFile(t, st, lib.ID, "/lib/b.mp3", "te2")
	if err := st.MarkTrashRestored(ctx, entry.PID); err != nil {
		t.Fatalf("mark restored: %v", err)
	}
	// The restored row stays out of an active listing whatever the cutoff, and
	// shows up again with includeRestored.
	got, err := st.TrashEntries(ctx, false, entry.TrashedAt+1, 0)
	if err != nil || len(got) != 0 {
		t.Fatalf("restored row leaked into an active cutoff listing: %v (err %v)", got, err)
	}
	all, err := st.TrashEntries(ctx, true, entry.TrashedAt+1, 0)
	if err != nil || len(all) != 1 {
		t.Fatalf("includeRestored with cutoff = %v (err %v), want the row", all, err)
	}
}

// TestRecoverTrashTakesNoWriteWhenNothingSettles: a pending row waiting on a root that does
// not answer settles nothing, so recovery takes no write transaction, as an open with
// nothing to recover takes none; a write there would wait on the write connection at
// every open and reopen.
func TestRecoverTrashTakesNoWriteWhenNothingSettles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	away := filepath.Join(t.TempDir(), "unplugged")
	lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(away), DisplayRoot: away, Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	r := putTrack(t, st, lib.ID, trackSpec{path: filepath.Join(away, "a.flac"), essence: "ea", content: "ca", title: "A", artist: "X", album: "A"})
	trashed := filepath.Join(away, model.TrashDirName, "X", "a.flac")
	if err := st.RecordPending(ctx, model.FilePending{PID: model.NewPID(), Kind: model.PendingTrash, FilePID: r.FilePID, Reason: "dedup",
		Dst: []byte(trashed), DstDisplay: trashed}); err != nil {
		t.Fatal(err)
	}
	st.wmu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := st.recoverPending(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		st.wmu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		st.wmu.Unlock()
		<-done
		t.Fatal("recovery waited on the write connection with nothing to settle")
	}
}
