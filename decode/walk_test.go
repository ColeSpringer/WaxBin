package decode

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/waxerr"
)

// walked is Walk over data written under name.
func walked(t *testing.T, name string, data []byte) *Extent {
	t.Helper()
	ext, err := Walk(context.Background(), writeBytes(t, name, data))
	if err != nil {
		t.Fatalf("Walk(%s): %v", name, err)
	}
	return ext
}

// near reports whether got is within 100 ms of want: raw AAC cannot state its priming and
// padding, so each stream of it plays up to two frames more than it was encoded from.
func near(got, want int64) bool { return got >= want-100 && got <= want+100 }

// TestWalkListsJoinedStreams: files joined end to end list where each starts on the whole's
// timeline and which bytes are its own, tags and all, for chapters joined into one MP3 or
// AAC and the links of a chained Ogg rip.
func TestWalkListsJoinedStreams(t *testing.T) {
	t.Parallel()
	const rate = 44100
	encode := func(format, container string, secs int, seed int64) []byte {
		return testaudio.EncodeAs(t, format, container, rate, testaudio.RichSignal(rate, float64(secs), testaudio.MusicalPartials, seed))
	}
	tag := testaudio.BuildMP3WithAudio("Chapter", "Author", "Book", 1, nil)
	mp3s := [][]byte{encode("mp3", "", 1, 1), encode("mp3", "", 2, 2), encode("mp3", "", 1, 3)}
	aacs := [][]byte{encode("aac", "adts", 1, 1), encode("aac", "adts", 2, 2)}
	tagged := func(parts [][]byte) [][]byte {
		out := make([][]byte, len(parts))
		for i, p := range parts {
			out[i] = slices.Concat(tag, p)
		}
		return out
	}
	for _, c := range []struct {
		name    string
		parts   [][]byte
		starts  []int64
		playsMS int64
	}{
		{"untagged.mp3", mp3s, []int64{0, 1000, 3000}, 4000},
		{"tagged.mp3", tagged(mp3s), []int64{0, 1000, 3000}, 4000},
		{"tagged.aac", tagged(aacs), []int64{0, 1000}, 3000},
	} {
		ext := walked(t, c.name, bytes.Join(c.parts, nil))
		if !near(ext.DurationMS, c.playsMS) || ext.UnplayedBytes != 0 {
			t.Errorf("%s: plays %d ms with %d bytes unplayed, want about %d and 0", c.name, ext.DurationMS, ext.UnplayedBytes, c.playsMS)
		}
		if len(ext.Joined) != len(c.parts) {
			t.Errorf("%s: %d joined streams, want %d", c.name, len(ext.Joined), len(c.parts))
			continue
		}
		var at int64
		for i, j := range ext.Joined {
			// A reader of the file takes the tag it opens with, so the first's is not its own.
			own := i > 0 && strings.HasPrefix(c.name, "tagged")
			if !near(j.StartMS, c.starts[i]) || j.Offset != at || j.Size != int64(len(c.parts[i])) || j.Tagged != own {
				t.Errorf("%s: stream %d = %+v, want one from about %d ms at bytes [%d, +%d), its own tags %v", c.name, i, j,
					c.starts[i], at, len(c.parts[i]), own)
			}
			at += int64(len(c.parts[i]))
		}
	}

	ext := walked(t, "rip.ogg", testaudio.Fixture(t, "chained-2link.ogg"))
	if len(ext.Joined) != 2 || ext.Joined[0].StartMS != 0 || !near(ext.Joined[1].StartMS, 1000) || !near(ext.DurationMS, 1500) {
		t.Errorf("chained Ogg = %+v, want its two links at 0 and 1 s of 1.5 s", ext)
	}
	if ext := walked(t, "one.mp3", mp3s[1]); ext.Joined != nil || !near(ext.DurationMS, 2000) {
		t.Errorf("one stream = %+v, want 2 s and nothing joined", ext)
	}
}

// TestWalkCountsAudioThatDoesNotPlay: an Ogg rip of a station that changed its codec plays
// to where the other codec begins, and the walk says how many bytes lie behind that.
func TestWalkCountsAudioThatDoesNotPlay(t *testing.T) {
	t.Parallel()
	vorbis := testaudio.Fixture(t, "chained-2link.ogg")
	opus := testaudio.EncodeAs(t, "opus", "", 48000, testaudio.ReferenceSignal(48000, time.Second))
	ext := walked(t, "rip.ogg", slices.Concat(vorbis, opus))
	if !near(ext.DurationMS, 1500) || ext.UnplayedBytes != int64(len(opus)) {
		t.Errorf("extent = %+v, want 1.5 s played and the %d bytes of Opus not", ext, len(opus))
	}
}

// TestWalkStopsWithItsContext: a walk reads most of a file, so a scan that ends stops it.
func TestWalkStopsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := writeBytes(t, "a.mp3", testaudio.BuildMP3("T", "A", "Al", 1))
	if _, err := Walk(ctx, p); !waxerr.Is(err, waxerr.CodeCanceled) {
		t.Errorf("Walk under an ended context = %v, want canceled", err)
	}
	if _, err := Walk(context.Background(), writeBytes(t, "x.wv", []byte("not a container at all"))); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Walk of no audio = %v, want ErrUnsupported", err)
	}
}
