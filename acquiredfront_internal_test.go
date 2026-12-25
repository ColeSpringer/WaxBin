package waxbin

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
)

// tagsOnlyReader serves ReadTags and fails the test on Read, the read that takes the audio.
type tagsOnlyReader struct {
	t    *testing.T
	read *meta.Adapter
}

func (r tagsOnlyReader) Read(_ context.Context, path string) (*meta.FileMeta, error) {
	r.t.Errorf("Read(%s): the tags-only front read the audio", filepath.Base(path))
	return nil, errors.New("the audio is not to be read")
}

func (r tagsOnlyReader) ReadTags(ctx context.Context, path string) (*meta.FileMeta, error) {
	return r.read.ReadTags(ctx, path)
}

// TestAUnitsFrontFromItsTagsReadsNoAudio: AcquiredUnitFront reads each file of an album or a
// book through ReadTags alone, never through Read, which reads the audio.
func TestAUnitsFrontFromItsTagsReadsNoAudio(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, err := openSeeded(t, ctx, Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	lib.importer = inbox.New(lib.store, tagsOnlyReader{t: t, read: meta.NewReader()}, lib.scanner, lib.log)
	dir := t.TempDir()
	stage := func(name string, spec testaudio.MP3Spec, picture []byte) AcquiredFile {
		path := filepath.Join(dir, name)
		writeRaw(t, path, testaudio.BuildMP3FromSpec(spec))
		if _, err := meta.NewWriter().ApplyPicture(ctx, path, meta.PictureEdit{Data: picture}); err != nil {
			t.Fatal(err)
		}
		return AcquiredFile{Path: path}
	}
	cover := testimage.TexturedPNG(t, 6, 6, 3)
	for _, kind := range []model.Kind{model.KindTrack, model.KindBook} {
		files := []AcquiredFile{
			stage(string(kind)+"1.mp3", testaudio.MP3Spec{Artist: "Band", Album: "Record", Track: 1, Audio: testaudio.AudioWithSeed(1)}, cover),
			stage(string(kind)+"2.mp3", testaudio.MP3Spec{Artist: "Band", Album: "Record", Track: 2, Audio: testaudio.AudioWithSeed(2)},
				testimage.TexturedPNG(t, 6, 6, 4)),
		}
		front, err := lib.AcquiredUnitFront(ctx, files, kind, AcquiredMeta{})
		if err != nil || front.Art == nil || front.Art.Hash != art.Hash(cover) || front.Path != files[0].Path {
			t.Errorf("%s front = %+v (err %v), want the first file's picture", kind, front, err)
		}
	}
}

// countingReader reads through the real reader and counts the reads of each kind.
type countingReader struct {
	read            *meta.Adapter
	reads, tagReads int
}

func (r *countingReader) Read(ctx context.Context, path string) (*meta.FileMeta, error) {
	r.reads++
	return r.read.Read(ctx, path)
}

func (r *countingReader) ReadTags(ctx context.Context, path string) (*meta.FileMeta, error) {
	r.tagReads++
	return r.read.ReadTags(ctx, path)
}

// TestAOneFileImportReadsItsFileOnce: ImportAcquired, whose answer carries no front, reads
// its file once, as it did before a unit's plan worked out the front.
func TestAOneFileImportReadsItsFileOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, err := openSeeded(t, ctx, Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots: []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	r := &countingReader{read: meta.NewReader()}
	lib.importer = inbox.New(lib.store, r, lib.scanner, lib.log)
	path := filepath.Join(t.TempDir(), "song.mp3")
	writeRaw(t, path, testaudio.BuildMP3("Song", "Band", "Record", 1))
	if _, err := meta.NewWriter().ApplyPicture(ctx, path, meta.PictureEdit{Data: testimage.TexturedPNG(t, 6, 6, 5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ImportAcquired(ctx, AcquiredFile{Path: path}, model.KindTrack, AcquiredMeta{}); err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if r.reads != 1 || r.tagReads != 0 {
		t.Errorf("ImportAcquired read the file %d times and its tags alone %d times, want one read", r.reads, r.tagReads)
	}
}
