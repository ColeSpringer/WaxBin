package inbox_test

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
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
