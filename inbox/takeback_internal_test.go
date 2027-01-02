package inbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
)

// takeBackStore holds one file and records what a take-back of it writes.
type takeBackStore struct {
	Store
	file              model.File
	detachErr         error
	onDetach          func()
	recorded, dropped int
	ended             model.PID
}

func (s *takeBackStore) FileByPID(context.Context, model.PID) (*model.File, error) {
	return &s.file, nil
}
func (s *takeBackStore) FileOwner(context.Context, model.PID) (model.PID, model.ItemFileRef, error) {
	return "item", model.ItemFileRef{}, nil
}
func (s *takeBackStore) RipTracks(context.Context, model.PID) ([]model.ItemRef, error) {
	return nil, nil
}
func (s *takeBackStore) RecordPending(_ context.Context, in model.FilePending) error {
	if in.Kind != model.PendingTakeBack || in.Reason != string(model.ArchiveTakenBack) || in.JobPID != "job" || len(in.Dst) == 0 {
		return fmt.Errorf("recorded as %+v", in)
	}
	s.recorded++
	return nil
}
func (s *takeBackStore) DropPending(ctx context.Context, _ model.PID) error {
	s.dropped++
	return ctx.Err()
}
func (s *takeBackStore) DetachFile(ctx context.Context, _ model.PID, reason model.ArchiveReason, pending model.PID) (*model.DetachResult, error) {
	if s.onDetach != nil {
		s.onDetach()
	}
	if err := errors.Join(ctx.Err(), s.detachErr); err != nil {
		return nil, err
	}
	s.ended = pending
	return &model.DetachResult{Archived: reason == model.ArchiveTakenBack}, nil
}

// TestATakeBackThatFailsLeavesTheFileKnown: whatever goes wrong with a move out of the library,
// the file is in one place, the report says why, and its record stays only where the disk is
// left for the next open to settle.
func TestATakeBackThatFailsLeavesTheFileKnown(t *testing.T) {
	t.Parallel()
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// copied is a move to another volume, which copies the file and asks before the source goes.
	copied := func(meanwhile func(src string)) func(src, dst string, still func() error) error {
		return func(src, dst string, still func() error) error {
			b, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			write(dst, string(b))
			meanwhile(src)
			if err := still(); err != nil {
				return errors.Join(err, os.Remove(dst))
			}
			return os.Remove(src)
		}
	}
	for _, c := range []struct {
		name          string
		move          func(src, dst string, still func() error) error
		detachErr     error
		retaken       bool // another file takes the library path before the catalog write fails
		cancel        bool
		code          TakeBackCode
		inLibrary     bool
		atDestination bool
		kept          bool // the record stays
	}{
		{name: "taken", atDestination: true},
		{name: "taken to another volume", move: copied(func(string) {}), atDestination: true},
		{name: "a cancel once the file has gone", move: copied(func(string) {}), cancel: true, atDestination: true},
		{name: "written to while it was copied", move: copied(func(src string) { write(src, "tagged audio") }), code: TakeBackChanged, inLibrary: true},
		{name: "a disk that is full", move: func(string, string, func() error) error { return errors.New("no space left") }, code: TakeBackFailed, inLibrary: true},
		{name: "a destination taken meanwhile", move: func(string, string, func() error) error { return fsx.ErrExist }, code: TakeBackExists, inLibrary: true},
		{name: "a copy that will not go", move: func(src, dst string, _ func() error) error {
			write(dst, "audio")
			return fmt.Errorf("held open (%w)", fsx.ErrCopyLeft)
		}, code: TakeBackFailed, inLibrary: true, atDestination: true, kept: true},
		{name: "the catalog refuses", detachErr: errors.New("disk I/O error"), code: TakeBackFailed, inLibrary: true},
		{name: "the catalog refuses and the file cannot go back", detachErr: errors.New("disk I/O error"), retaken: true, code: TakeBackFailed, inLibrary: true, atDestination: true, kept: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, host := t.TempDir(), t.TempDir()
			src, dst := filepath.Join(root, "A", "R", "song.mp3"), filepath.Join(host, "song.mp3")
			write(src, "audio")
			info, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			st := &takeBackStore{detachErr: c.detachErr, file: model.File{LibraryID: 1, Path: []byte(src), DisplayPath: src, Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}}
			if c.retaken {
				st.onDetach = func() { write(src, "another") }
			}
			s := New(st, nil, nil, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if move := c.move; move != nil {
				s.move = func(src, dst string, still func() error) error {
					if c.cancel {
						cancel()
					}
					return move(src, dst, still)
				}
			}
			lib := &model.Library{ID: 1, Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged}
			rep, err := s.TakeBack(ctx, []*model.Library{lib}, func(string) *model.Library { return nil }, []TakeBackFile{{FilePID: "f", Dst: dst}}, "job")
			if err != nil || len(rep.Files) != 1 {
				t.Fatalf("report = %+v (err %v), want the file answered for", rep, err)
			}
			got := rep.Files[0]
			if got.Code != c.code || (got.Reason != "") != (c.code != "") || got.Archived != (c.code == "") {
				t.Errorf("file = %+v, want code %q", got, c.code)
			}
			if pathExists(src) != c.inLibrary || pathExists(dst) != c.atDestination {
				t.Errorf("in the library %v, at the destination %v; want %v and %v", pathExists(src), pathExists(dst), c.inLibrary, c.atDestination)
			}
			if st.recorded != 1 || (st.dropped == 0 && st.ended == "") != c.kept {
				t.Errorf("recorded %d, dropped %d, ended %q; want the record kept %v", st.recorded, st.dropped, st.ended, c.kept)
			}
			if gone := !pathExists(filepath.Join(root, "A")); gone != (c.code == "") {
				t.Errorf("its folders gone %v, want them gone only with the file", gone)
			}
		})
	}
}

// TestACanceledTakeBackStopsBetweenFiles: a cancel leaves the files not reached where they are and
// settles the folders of those that went.
func TestACanceledTakeBackStopsBetweenFiles(t *testing.T) {
	t.Parallel()
	root, host := t.TempDir(), t.TempDir()
	src := filepath.Join(root, "A", "song.mp3")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &takeBackStore{onDetach: cancel, file: model.File{LibraryID: 1, Path: []byte(src), Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}}
	lib := &model.Library{ID: 1, Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged}
	rep, err := New(st, nil, nil, nil).TakeBack(ctx, []*model.Library{lib}, func(string) *model.Library { return nil },
		[]TakeBackFile{{FilePID: "f", Dst: filepath.Join(host, "1.mp3")}, {FilePID: "g", Dst: filepath.Join(host, "2.mp3")}}, "job")
	if !errors.Is(err, context.Canceled) || rep.Taken != 1 || len(rep.Files) != 1 || rep.DirsPruned != 1 {
		t.Errorf("report = %+v (err %v), want the first taken, its folder gone and the rest not reached", rep, err)
	}
}

// canceledStore cancels the import as it records its first file, as a cancel does that arrives
// while the write waits its turn.
type canceledStore struct {
	Store
	cancel  context.CancelFunc
	refused bool
}

func (s *canceledStore) CreateImportBatch(context.Context, *model.ImportBatch) error { return nil }
func (s *canceledStore) UpdateImportBatch(context.Context, *model.ImportBatch) error { return nil }
func (s *canceledStore) RespellFolder(context.Context, string, string) (int, error)  { return 0, nil }
func (s *canceledStore) ImportLanded(ctx context.Context, _, _ model.PID, _ string) error {
	return ctx.Err()
}
func (s *canceledStore) RecordImport(ctx context.Context, _ model.ImportPending) error {
	s.cancel()
	s.refused = ctx.Err() != nil
	return ctx.Err()
}

type quietCataloger struct{ Cataloger }

func (quietCataloger) ScanFileWith(ctx context.Context, _ *model.Library, _ string, _ scan.FileOptions) (*scan.Result, *model.ScanItemResult, error) {
	return &scan.Result{}, &model.ScanItemResult{ItemPID: "item", ItemCreated: true}, ctx.Err()
}
func (quietCataloger) SettleFolderCovers(context.Context, *model.Library, []scan.PlacedFile) int {
	return 0
}
func (quietCataloger) SettleArtistArt(context.Context, *model.Library, []string) int { return 0 }

// TestACanceledImportFailsNoFile: a cancel that comes as a file is taken up lets that one in and
// stops before the next, neither of them a failure.
func TestACanceledImportFailsNoFile(t *testing.T) {
	t.Parallel()
	root, staging := t.TempDir(), t.TempDir()
	lib := &model.Library{ID: 1, Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged}
	plan := &Plan{Source: staging, Library: lib, Acquired: true}
	for _, name := range []string{"1.mp3", "2.mp3"} {
		src := filepath.Join(staging, name)
		if err := os.WriteFile(src, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		plan.Actions = append(plan.Actions, Action{Src: src, Dst: filepath.Join(root, name), Outcome: OutcomeImport, Library: lib, Kind: model.KindTrack})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &canceledStore{cancel: cancel}
	rep, err := New(st, nil, quietCataloger{}, nil).Execute(ctx, plan)
	if !errors.Is(err, context.Canceled) || rep.Errored != 0 || len(rep.Failures) != 0 || rep.Imported != 1 || st.refused {
		t.Errorf("report = %+v (err %v), want one file in, the other not reached and no failure", rep, err)
	}
	if !pathExists(filepath.Join(staging, "2.mp3")) || !pathExists(filepath.Join(root, "1.mp3")) {
		t.Error("the first file has to be in the library and the second staged")
	}
}
