package model

import "testing"

// TestItemStatesAreValid keeps the two halves of the state vocabulary agreeing:
// every state ItemStates offers as a choice must pass Valid, or a documented
// choice would be rejected at the boundary that validates it. It cannot catch a
// fifth constant added without touching either function, which nothing in Go can;
// the pointer in the playable_item.state schema comment is what helps there.
func TestItemStatesAreValid(t *testing.T) {
	states := ItemStates()
	if len(states) == 0 {
		t.Fatal("ItemStates is empty")
	}
	for _, st := range states {
		if !st.Valid() {
			t.Errorf("ItemStates offers %q but Valid rejects it", st)
		}
	}
	for _, bad := range []ItemState{"", "present ", "Present", "gone"} {
		if bad.Valid() {
			t.Errorf("%q must not be a valid item state", bad)
		}
	}
}

// TestOtherEncodingTakesAHostsWord: two files of one length in one codec are two parts by
// their codecs alone and one part's two encodings when a host assigned either so; other
// lengths and the same audio are never two encodings.
func TestOtherEncodingTakesAHostsWord(t *testing.T) {
	t.Parallel()
	mp3 := func(essence string, kbps int, ms int64) File {
		return File{EssenceHash: essence, Codec: "mp3", SampleRate: 44100, Bitrate: kbps, DurationMS: ms}
	}
	for _, c := range []struct {
		name     string
		a, b     File
		assigned bool
		want     bool
	}{
		{"one codec", mp3("a", 64, 60000), mp3("b", 128, 60200), false, false},
		{"one codec, assigned", mp3("a", 64, 60000), mp3("b", 128, 60200), true, true},
		{"another codec", mp3("a", 64, 60000), File{EssenceHash: "b", Codec: "flac", SampleRate: 44100, DurationMS: 60000}, false, true},
		{"another length, assigned", mp3("a", 64, 60000), mp3("b", 128, 90000), true, false},
		{"the same audio, assigned", mp3("a", 64, 60000), mp3("a", 64, 60000), true, false},
		{"no length, assigned", mp3("a", 64, 0), mp3("b", 128, 0), true, false},
	} {
		if got := OtherEncoding(c.a, c.b, c.assigned); got != c.want {
			t.Errorf("%s: OtherEncoding = %v, want %v", c.name, got, c.want)
		}
	}
}
