package sqlite_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	_ "modernc.org/sqlite"
)

func openTestStore(t *testing.T) (*sqlite.Store, *model.Library) {
	t.Helper()
	ctx := context.Background()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db"))
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: db, Owner: "test"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	lib, err := st.EnsureLibrary(ctx, &model.Library{
		Root: []byte("/lib"), DisplayRoot: "/lib", Mode: model.ModeManaged, Profile: "waxbin-native",
	})
	if err != nil {
		t.Fatalf("ensure library: %v", err)
	}
	return st, lib
}

func input(libID int64, path, essence, content, title string) model.PutScannedTrackInput {
	return model.PutScannedTrackInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
			Kind: model.FileAudio, Size: int64(len(content)), MTimeNS: 1,
			ContentHash: content, EssenceHash: essence, ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{
			Kind: model.KindTrack, State: model.StatePresent, Title: title,
			IdentityKey: "essence:" + essence,
		},
		Track: model.Track{Artist: "Artist", Album: "Album", TrackNo: 1},
	}
}

func TestLockfileClearedOnClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "c.db")
	ownerFile := db + ".waxlock.owner"

	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: db, Owner: "owner-x"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	info, err := st.OwnerInfo()
	if err != nil || info.Owner != "owner-x" {
		t.Fatalf("owner while open = %+v (err %v), want owner-x", info, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// The owner record is a sidecar (the lockfile itself is a pure lock token,
	// unreadable while locked on Windows), and close removes it.
	if _, err := os.Stat(ownerFile); !os.IsNotExist(err) {
		t.Fatalf("owner record not removed on close: stat err = %v", err)
	}
}

func TestPutScannedTrackPreservesPIDsOnRetag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	path := "/lib/song.mp3"

	r1, err := st.PutScannedTrack(ctx, input(lib.ID, path, "sha256:ESSENCE", "sha256:CONTENT1", "Old Title"))
	if err != nil {
		t.Fatalf("put v1: %v", err)
	}
	if !r1.ItemCreated || !r1.FileCreated {
		t.Fatalf("first put should create item+file: %+v", r1)
	}

	// Retag: same path + same essence, different content + title.
	r2, err := st.PutScannedTrack(ctx, input(lib.ID, path, "sha256:ESSENCE", "sha256:CONTENT2", "New Title"))
	if err != nil {
		t.Fatalf("put v2: %v", err)
	}
	if r2.FilePID != r1.FilePID {
		t.Fatalf("file pid changed on retag: %s -> %s", r1.FilePID, r2.FilePID)
	}
	if r2.ItemPID != r1.ItemPID {
		t.Fatalf("item pid changed on retag: %s -> %s", r1.ItemPID, r2.ItemPID)
	}
	if r2.ItemCreated || r2.FileCreated {
		t.Fatalf("retag should not create new rows: %+v", r2)
	}
	if !r2.ContentChanged {
		t.Fatal("retag should report content changed")
	}

	got, err := st.ItemByPID(ctx, r1.ItemPID)
	if err != nil {
		t.Fatalf("get item: %v", err)
	}
	if got.Title != "New Title" {
		t.Fatalf("title not updated: %q", got.Title)
	}
}

func TestRescanEssenceChangeReplacesItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	path := "/lib/song.mp3"

	r1, err := st.PutScannedTrack(ctx, input(lib.ID, path, "sha256:E1", "sha256:C1", "Title"))
	if err != nil {
		t.Fatalf("put v1: %v", err)
	}
	// Same path, different essence (a re-encode, or a tag edit on a fallback
	// format): the file is re-keyed to a new item and the old item must not ghost.
	r2, err := st.PutScannedTrack(ctx, input(lib.ID, path, "sha256:E2", "sha256:C2", "Title"))
	if err != nil {
		t.Fatalf("put v2: %v", err)
	}
	if r2.ItemPID == r1.ItemPID {
		t.Fatal("an essence change should produce a new item")
	}
	if _, err := st.ItemByPID(ctx, r1.ItemPID); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("old item should be deleted (no ghost), got %v", err)
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(items) != 1 || items[0].PID != r2.ItemPID {
		t.Fatalf("expected exactly the new item, got %+v", items)
	}
}

func TestNoOpRescanEmitsNoChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	in := input(lib.ID, "/lib/song.mp3", "sha256:E", "sha256:C", "Title")

	if _, err := st.PutScannedTrack(ctx, in); err != nil {
		t.Fatalf("first put: %v", err)
	}
	seq1, _ := st.LatestChangeSeq(ctx)

	if _, err := st.PutScannedTrack(ctx, in); err != nil { // identical no-op rescan
		t.Fatalf("second put: %v", err)
	}
	seq2, _ := st.LatestChangeSeq(ctx)
	if seq2 != seq1 {
		t.Fatalf("no-op rescan emitted %d change rows (essence-first detection defeated)", seq2-seq1)
	}
}

func TestQueryItemsOffsetWithoutLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	for i := range 5 {
		s := strconv.Itoa(i)
		if _, err := st.PutScannedTrack(ctx,
			input(lib.ID, "/lib/"+s+".mp3", "sha256:E"+s, "sha256:C"+s, fmt.Sprintf("T%d", i))); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}

	all, err := st.QueryItems(ctx, query.New(query.EntityItems).OrderBy("title", false).Build(), "")
	if err != nil || len(all) != 5 {
		t.Fatalf("baseline query: %v len=%d", err, len(all))
	}
	got, err := st.QueryItems(ctx, query.New(query.EntityItems).OrderBy("title", false).Offset(2).Build(), "")
	if err != nil {
		t.Fatalf("offset query: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("offset 2 without limit should return 3 rows, got %d", len(got))
	}
	if got[0].PID != all[2].PID {
		t.Fatalf("offset returned the wrong first row")
	}
}

func TestConcurrentCloseAndReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	if _, err := st.PutScannedTrack(ctx, input(lib.ID, "/lib/a.mp3", "sha256:E", "sha256:C", "T")); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				// May error once the store is closed; must never panic or race.
				_, _ = st.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
			}
		})
	}
	_ = st.Close() // racing the readers
	wg.Wait()
}

func TestPutScannedTrackKeepsDuplicateCopies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.mp3")
	pathB := filepath.Join(dir, "b.mp3")
	// Real files on disk so the move-vs-copy check sees both as present.
	if err := os.WriteFile(pathA, []byte("audio-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte("audio-b"), 0o644); err != nil {
		t.Fatal(err)
	}

	rA, err := st.PutScannedTrack(ctx, input(lib.ID, pathA, "sha256:DUP", "sha256:CA", "Song"))
	if err != nil {
		t.Fatalf("put A: %v", err)
	}
	rB, err := st.PutScannedTrack(ctx, input(lib.ID, pathB, "sha256:DUP", "sha256:CB", "Song"))
	if err != nil {
		t.Fatalf("put B: %v", err)
	}

	if rB.Relinked {
		t.Fatal("a duplicate copy (old path still present) must not be treated as a re-link")
	}
	if !rB.FileCreated {
		t.Fatal("a duplicate copy should get its own file row")
	}
	if rA.FilePID == rB.FilePID {
		t.Fatalf("duplicate copies should have distinct file pids: %s", rA.FilePID)
	}
	if !rB.AttachedAsCopy || rB.ItemPID != rA.ItemPID {
		t.Fatalf("copy = %+v, want it attached to %s", rB, rA.ItemPID)
	}
	refs, err := st.ItemFiles(ctx, rA.ItemPID)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[model.PID]string{}
	for _, r := range refs {
		roles[r.FilePID] = r.Role
	}
	if len(roles) != 2 || roles[rA.FilePID] != "primary" || roles[rB.FilePID] != "alternate" {
		t.Fatalf("edges = %v, want the original primary and the copy alternate", roles)
	}
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "c.db")

	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: db, Owner: "a"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Stamp a newer schema version directly, simulating a newer writer/downgrade.
	raw, err := sql.Open("sqlite", "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx,
		"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, 'newer', 0)",
		sqlite.SchemaVersion+5); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = sqlite.Open(ctx, sqlite.OpenOptions{Path: db, Owner: "b"})
	if !waxerr.Is(err, waxerr.CodeUnsupported) {
		t.Fatalf("want CodeUnsupported opening a newer schema read-write, got %v (code %s)", err, waxerr.CodeOf(err))
	}
}

func TestPutScannedTrackRelinksOnMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	r1, err := st.PutScannedTrack(ctx, input(lib.ID, "/lib/old.mp3", "sha256:E", "sha256:C", "Song"))
	if err != nil {
		t.Fatalf("put A: %v", err)
	}

	// Same essence appears at a new path, which is a move, not a duplicate.
	r2, err := st.PutScannedTrack(ctx, input(lib.ID, "/lib/new.mp3", "sha256:E", "sha256:C", "Song"))
	if err != nil {
		t.Fatalf("put B: %v", err)
	}
	if !r2.Relinked {
		t.Fatalf("expected re-link, got %+v", r2)
	}
	if r2.FilePID != r1.FilePID {
		t.Fatalf("re-link should preserve file pid: %s -> %s", r1.FilePID, r2.FilePID)
	}
	// The path the row held before the relink. The scanner drops its index entry under
	// that path, which is otherwise read as a vanished file at end-of-walk.
	if r2.RelinkedFrom != "/lib/old.mp3" {
		t.Errorf("RelinkedFrom = %q, want the old path", r2.RelinkedFrom)
	}
	if r1.RelinkedFrom != "" {
		t.Errorf("RelinkedFrom on the first put = %q, want empty", r1.RelinkedFrom)
	}

	if _, err := st.FileByPath(ctx, []byte("/lib/new.mp3")); err != nil {
		t.Fatalf("new path should resolve: %v", err)
	}
	if _, err := st.FileByPath(ctx, []byte("/lib/old.mp3")); err == nil {
		t.Fatal("old path should no longer resolve after re-link")
	}
	assertStoreVerifyClean(t, st)
}

func TestLeaseExclusion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	ok, err := st.AcquireLease(ctx, "scan", "test")
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	ok, err = st.AcquireLease(ctx, "scan", "test2")
	if err != nil {
		t.Fatalf("second acquire err: %v", err)
	}
	if ok {
		t.Fatal("second acquire should fail while scope held")
	}
	if err := st.ReleaseLease(ctx, "scan", "test2"); err != nil {
		t.Fatalf("release by another holder: %v", err)
	}
	if ok, err := st.AcquireLease(ctx, "scan", "test3"); err != nil || ok {
		t.Fatalf("acquire after another holder's release: ok=%v err=%v, want the lease still held", ok, err)
	}
	if err := st.ReleaseLease(ctx, "scan", "test"); err != nil {
		t.Fatalf("release: %v", err)
	}
	ok, err = st.AcquireLease(ctx, "scan", "test2")
	if err != nil || !ok {
		t.Fatalf("re-acquire after release: ok=%v err=%v", ok, err)
	}
}

// TestFinishJobEndsARunningJobOnly: a job's end frees the scope it holds under its pid
// with its row, and the same end made again, as Close's flush and the background retry
// can both make it, leaves the row as it reads and the lease taken since.
func TestFinishJobEndsARunningJobOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	lease := func(holder string) bool {
		t.Helper()
		ok, err := st.AcquireLease(ctx, "scan", holder)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	job := &model.Job{PID: model.NewPID(), Kind: "scan", Scope: "scan", State: model.JobRunning, Owner: "test", StartedAt: 1, HeartbeatAt: 1}
	if !lease(string(job.PID)) {
		t.Fatal("scope held before the job")
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	job.State, job.FinishedAt = model.JobDone, 2
	if err := st.FinishJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if !lease("next") {
		t.Fatal("scope still held after the job's end")
	}
	job.State = model.JobFailed
	if err := st.FinishJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got, err := st.JobByPID(ctx, job.PID); err != nil || got.State != model.JobDone {
		t.Fatalf("row after the end made again = %+v (err %v), want it done", got, err)
	}
	if lease("other") {
		t.Fatal("the end made again dropped the lease taken since")
	}
}

// TestCreateJobKeepsAGivenPID: a job that arrives with a pid is stored under it, and one
// without is given one.
func TestCreateJobKeepsAGivenPID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	given := model.NewPID()
	job := &model.Job{PID: given, Kind: "scan", Scope: "scan", State: model.JobRunning, Owner: "test", StartedAt: 1, HeartbeatAt: 1}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got, err := st.JobByPID(ctx, given); err != nil || job.PID != given || got.ID != job.ID {
		t.Fatalf("job = %+v, row %+v (err %v), want it stored under %s", job, got, err, given)
	}
	minted := &model.Job{Kind: "scan", Scope: "scan", State: model.JobRunning, Owner: "test", StartedAt: 1, HeartbeatAt: 1}
	if err := st.CreateJob(ctx, minted); err != nil || minted.PID == "" || minted.PID == given {
		t.Fatalf("minted pid = %q (err %v), want a new one", minted.PID, err)
	}
}

func TestReclaimOrphans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	job := &model.Job{Kind: "scan", Scope: "scan", State: model.JobRunning, Owner: "dead", StartedAt: 1, HeartbeatAt: 1}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	if _, err := st.AcquireLease(ctx, "scan", "dead"); err != nil {
		t.Fatalf("seed lease: %v", err)
	}

	n, err := st.ReclaimOrphans(ctx, 99)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if n != 1 {
		t.Fatalf("reclaimed %d jobs, want 1", n)
	}

	got, err := st.JobByPID(ctx, job.PID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if got.State != model.JobCrashed {
		t.Fatalf("orphaned job state = %s, want crashed", got.State)
	}

	// Lease was dropped, so it can be re-acquired.
	ok, err := st.AcquireLease(ctx, "scan", "live")
	if err != nil || !ok {
		t.Fatalf("lease should be free after reclaim: ok=%v err=%v", ok, err)
	}
}
