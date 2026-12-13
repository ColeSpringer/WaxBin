package waxbin

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/colespringer/waxbin/decode"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
)

// TestAuditProbeDecodesEveryContainer: the corrupt-audio probe was a WaxLabel parse,
// with a decode only for a container WaxLabel could not read. WaxLabel reads WavPack
// and Monkey's Audio, and a parse reads headers, tag blocks and how many blocks or
// frames the file holds whole, never the coded audio inside them, so rot inside a
// WavPack block or a Monkey's Audio frame sails through it. Decoding is the only read
// that fails on that damage, so the probe decodes whatever the decoder opens, parsed or
// not. A file cut short is the parse's to name (TestAuditProbeFailsOnParseTimeTruncation).
//
// The two damage forms are chosen from what WaxFlow's tolerant demuxers actually
// report. Rot inside a WavPack block fails that block's CRC; rot inside a Monkey's Audio
// frame derails its range coder.
func TestAuditProbeDecodesEveryContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	const rate = 8000
	sig := testaudio.ReferenceSignal(rate, 4*time.Second)

	wv := testaudio.EncodeAs(t, "wavpack", "", rate, sig)
	rotted := append([]byte(nil), wv...)
	for i := len(rotted) / 2; i < len(rotted)/2+64; i++ {
		rotted[i] ^= 0xFF
	}
	ape := testaudio.EncodeAs(t, "ape", "", rate, sig)
	rottedAPE := append([]byte(nil), ape...)
	for i := len(rottedAPE) / 2; i < len(rottedAPE)/2+64; i++ {
		rottedAPE[i] ^= 0xFF
	}

	files := []struct {
		name    string
		data    []byte
		corrupt bool
	}{
		{"good.wv", wv, false},
		{"rotted.wv", rotted, true},
		{"good.ape", ape, false},
		{"rotted.ape", rottedAPE, true},
	}

	// The parse on its own passes every one of these. That is the blind spot the
	// decode closes, and it has to stay one for the test to mean anything.
	reader := meta.NewReader()
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		writeRaw(t, p, f.data)
		fm, err := reader.Read(ctx, p)
		if err != nil {
			t.Fatalf("parse of %s: %v", f.name, err)
		}
		if hasDiag(fm.Diagnostics, model.DiagUnsupportedFormat) {
			t.Fatalf("%s did not parse; this test needs a container WaxLabel reads", f.name)
		}
		if hasDiag(fm.Diagnostics, model.DiagCorruptAudio) {
			t.Fatalf("%s: the parse flagged it; this test needs damage only a decode finds", f.name)
		}
	}

	probe := auditProbe(reader, decode.New(slog.New(slog.DiscardHandler)))
	for _, f := range files {
		_, err := probe(ctx, filepath.Join(dir, f.name))
		if f.corrupt && err == nil {
			t.Errorf("%s passed the corrupt-audio probe", f.name)
		}
		if !f.corrupt && err != nil {
			t.Errorf("intact %s failed the corrupt-audio probe: %v", f.name, err)
		}
	}
}

// TestAuditProbeFailsOnParseTimeTruncation: a file cut short, as an interrupted download
// leaves it, is named by the parse, which counts the frames or blocks the file holds
// whole against the total its header declares, whether or not the decoder objects to
// the partial last one. The probe reads the parse's verdict as well as the decoder's.
func TestAuditProbeFailsOnParseTimeTruncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	const rate = 8000
	sig := testaudio.ReferenceSignal(rate, 4*time.Second)
	probe := auditProbe(meta.NewReader(), decode.New(slog.New(slog.DiscardHandler)))
	for _, c := range []struct{ format, ext string }{{"flac", "flac"}, {"wavpack", "wv"}, {"ape", "ape"}} {
		enc := testaudio.EncodeAs(t, c.format, "", rate, sig)
		good := filepath.Join(dir, "good."+c.ext)
		cut := filepath.Join(dir, "cut."+c.ext)
		writeRaw(t, good, enc)
		writeRaw(t, cut, enc[:len(enc)*60/100])
		if _, err := probe(ctx, good); err != nil {
			t.Errorf("intact %s failed the corrupt-audio probe: %v", c.ext, err)
		}
		if _, err := probe(ctx, cut); err == nil {
			t.Errorf("a %s cut short passed the corrupt-audio probe", c.ext)
		}
	}
}

// TestAuditProbeIgnoresUndecodableInput: a container neither the parser nor the
// decoder covers says nothing about the bytes, so the probe must not call it
// corrupt. Only a file that opens and then fails is damaged.
func TestAuditProbeIgnoresUndecodableInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "mystery.wv")
	writeRaw(t, p, []byte("no container here, just bytes nothing can open"))

	probe := auditProbe(meta.NewReader(), decode.New(slog.New(slog.DiscardHandler)))
	if _, err := probe(ctx, p); err != nil {
		t.Errorf("an unreadable container is not evidence of corruption: %v", err)
	}
}

// TestAuditProbeReportsToleratedDamage: an MP3 with a sector of zeros in its frames
// passes the parse, which reads no frame's coded audio, and the decoder skips the bytes
// it cannot parse and decodes the rest. WaxFlow says what it worked around, and the
// probe returns that rather than raising it, because the file still plays: the auditor
// reports it at warn where an error would have read as "corrupt or undecodable".
func TestAuditProbeReportsToleratedDamage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	const rate = 8000
	mp3 := testaudio.EncodeAs(t, "mp3", "", rate, testaudio.ReferenceSignal(rate, 4*time.Second))
	zeroed := append([]byte(nil), mp3...)
	off := len(zeroed) * 40 / 100
	clear(zeroed[off : off+4096])
	good := filepath.Join(dir, "good.mp3")
	bad := filepath.Join(dir, "zeroed.mp3")
	writeRaw(t, good, mp3)
	writeRaw(t, bad, zeroed)

	// The parse passes it, which is what makes the decoder's report the only evidence
	// there is.
	fm, err := meta.NewReader().Read(ctx, bad)
	if err != nil {
		t.Fatalf("parse of the zeroed file: %v", err)
	}
	if hasDiag(fm.Diagnostics, model.DiagCorruptAudio) {
		t.Fatal("the parse flagged the zeroed file; this test needs damage only the decode sees")
	}

	probe := auditProbe(meta.NewReader(), decode.New(slog.New(slog.DiscardHandler)))
	damage, err := probe(ctx, bad)
	if err != nil {
		t.Fatalf("a zeroed mp3 must not fail the probe; it decodes: %v", err)
	}
	if damage == "" {
		t.Error("damage is empty for an mp3 with a sector of zeros; the decoder skipped it")
	}
	if damage, err = probe(ctx, good); err != nil || damage != "" {
		t.Errorf("intact mp3 = damage %q, err %v; want neither", damage, err)
	}
}

// hasDiag reports whether the set carries a diagnostic with this code.
func hasDiag(diags []model.FileDiagnostic, code model.DiagnosticCode) bool {
	for _, d := range diags {
		if d.Code == code {
			return true
		}
	}
	return false
}
