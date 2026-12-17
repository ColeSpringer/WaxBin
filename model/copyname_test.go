package model

import (
	"path/filepath"
	"testing"
)

func TestCopyNamed(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("Frank Herbert", "Dune")
	in := func(name string) string { return filepath.Join(dir, name) }
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{in("Dune - 01.mp3"), in("Dune - 01 (2).mp3"), true},
		{in("Dune - 01 (2).mp3"), in("Dune - 01 (3).mp3"), true},
		{in("Dune - 01 (12).mp3"), in("Dune - 01.mp3"), true},
		{in("Dune.mp3"), in("Dune.m4b"), true},
		{in("Dune - 1-01 (2).MP3"), in("dune - 1-01.flac"), true},
		{in("Alien (1979).mp3"), in("Alien (1979) (2).mp3"), true},
		{in("Book (2005).m4b"), in("Book (2005).mp3"), true},
		{in("Mistborn (2).mp3"), in("Mistborn (2) (2).mp3"), true},
		{in("Alien (1979).mp3"), in("Alien.mp3"), false},
		{in("Alien (1979).mp3"), in("Alien (1980).mp3"), false},
		{in("Dune - 01.mp3"), in("Dune - 02 (2).mp3"), false},
		{in("Dune - 01.mp3"), in("Dune - 01 (1).mp3"), false},
		{in("Dune - 01.mp3"), in("Dune - 01(2).mp3"), false},
		{in("Dune - 01.mp3"), filepath.Join("Frank Herbert", "Dune Messiah", "Dune - 01 (2).mp3"), false},
	} {
		if got := CopyNamed(c.a, c.b); got != c.want {
			t.Errorf("CopyNamed(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := CopyNamed(c.b, c.a); got != c.want {
			t.Errorf("CopyNamed(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}
