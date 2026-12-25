package inbox_test

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// TestPlanPassesOverAppleDoubleFiles: a staging folder a Mac filled on an exFAT stick or
// an SMB share holds a "._" resource fork beside each song, and a netatalk share an
// .AppleDouble folder of them under the songs' own names. They carry an audio name and
// no audio, so the plan holds the songs alone.
func TestPlanPassesOverAppleDoubleFiles(t *testing.T) {
	t.Parallel()
	staging := t.TempDir()
	stage(t, filepath.Join(staging, "one.mp3"), testaudio.MP3Spec{Title: "One", Artist: "A", Album: "L", Track: 1, Audio: testaudio.AudioWithSeed(1)})
	fork := make([]byte, 4096)
	binary.BigEndian.PutUint32(fork, 0x00051607) // AppleDouble magic
	copy(fork[8:], "Mac OS X        ")
	for _, p := range []string{filepath.Join(staging, "._one.mp3"), filepath.Join(staging, ".AppleDouble", "one.mp3")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, fork, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := inbox.New(emptyStore{}, nil, nil, nil).Plan(context.Background(), importRequest(t, staging))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Actions) != 1 || filepath.Base(plan.Actions[0].Src) != "one.mp3" || filepath.Dir(plan.Actions[0].Src) != staging {
		t.Errorf("plan = %+v, want the song alone", plan.Actions)
	}
}

// TestPlanPassesOverABin: a staging folder on a NAS share holds the share's #recycle bin
// and Syncthing's .stversions, where deleted and replaced downloads go, and an import of
// it takes the songs alone.
func TestPlanPassesOverABin(t *testing.T) {
	t.Parallel()
	staging := t.TempDir()
	for i, p := range []string{"one.mp3", filepath.Join("#recycle", "old.mp3"), filepath.Join(".stversions", "one~20261201-101500.mp3")} {
		stage(t, filepath.Join(staging, p), testaudio.MP3Spec{Title: "Song " + string(rune('A'+i)), Artist: "A", Album: "L", Track: i + 1, Audio: testaudio.AudioWithSeed(byte(i + 1))})
	}
	plan, err := inbox.New(emptyStore{}, nil, nil, nil).Plan(context.Background(), importRequest(t, staging))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].Src != filepath.Join(staging, "one.mp3") {
		t.Errorf("plan = %+v, want the song alone", plan.Actions)
	}
}

// TestPlanPassesOverAWaxBinTrash: a staging folder that was a WaxBin library holds what was
// deleted from it in its trash folder, and importing it again does not bring that back.
func TestPlanPassesOverAWaxBinTrash(t *testing.T) {
	t.Parallel()
	staging := t.TempDir()
	for i, p := range []string{filepath.Join("Artist", "one.mp3"), filepath.Join(model.TrashDirName, "01JTRASHED", "old.mp3")} {
		stage(t, filepath.Join(staging, p), testaudio.MP3Spec{Title: "Song " + string(rune('A'+i)), Artist: "A", Album: "L", Track: i + 1, Audio: testaudio.AudioWithSeed(byte(i + 1))})
	}
	plan, err := inbox.New(emptyStore{}, nil, nil, nil).Plan(context.Background(), importRequest(t, staging))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].Src != filepath.Join(staging, "Artist", "one.mp3") {
		t.Errorf("plan = %+v, want the song still in the library alone", plan.Actions)
	}
}
