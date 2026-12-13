package decode

import (
	"testing"

	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container/adts"
	"github.com/colespringer/waxflow/container/aiff"
	"github.com/colespringer/waxflow/container/apen"
	"github.com/colespringer/waxflow/container/asf"
	"github.com/colespringer/waxflow/container/flacn"
	"github.com/colespringer/waxflow/container/mka"
	"github.com/colespringer/waxflow/container/mp4"
	"github.com/colespringer/waxflow/container/mpa"
	"github.com/colespringer/waxflow/container/mpc"
	"github.com/colespringer/waxflow/container/ogg"
	"github.com/colespringer/waxflow/container/riff"
	"github.com/colespringer/waxflow/container/wv"
	"github.com/colespringer/waxflow/format"
)

// decoderVersions pins WaxFlow's per-codec decoder versions as of the pinned module.
// When a WaxFlow bump moves one, TestWaxFlowDecoderVersionsPinned fails so the question
// analyze.effectiveVersion's comment asks (does loudness.AnalysisVersion move?) is asked
// rather than skipped; update the table once it is answered.
//
// The 6ddab60 bump moved two. wmalossless-dec-2 and wmavoice-dec-2 end a file cut short
// at its last whole frame or superframe where they failed, and wmavoice-dec-2 resumes
// after a damaged packet; the whole files tried decode to the same samples. Files that failed
// were never stamped and are retried anyway, so neither move stales a measurement;
// loudness.AnalysisVersion moved to 5 for the demuxers (see there).
var decoderVersions = map[string]string{
	"pcm":         "pcm-1",
	"flac":        "flac-dec-2",
	"mp3":         "mp3-dec-1",
	"alac":        "alac-dec-1",
	"aac-lc":      "aac-dec-3",
	"he-aac":      "aac-hedec-2",
	"wavpack":     "wavpack-dec-1",
	"ape":         "ape-dec-1",
	"wma":         "wma-dec-3",
	"wmalossless": "wmalossless-dec-2",
	"wmapro":      "wmapro-dec-2",
	"wmavoice":    "wmavoice-dec-2",
	"musepack":    "musepack-dec-1",
	"vorbis":      "vorbis-dec-3",
	"opus":        "opus-dec-3",
	"alaw":        "g711-alaw-dec-1",
	"mulaw":       "g711-mulaw-dec-1",
	"ima-adpcm":   "ima-adpcm-dec-1",
	"ms-adpcm":    "ms-adpcm-dec-1",
}

func TestWaxFlowDecoderVersionsPinned(t *testing.T) {
	t.Parallel()
	for _, id := range format.Decoders() {
		want, ok := decoderVersions[string(id)]
		got := format.DecoderVersion(id)
		switch {
		case !ok:
			t.Errorf("WaxFlow decodes %q, which is not pinned here; decide whether loudness.AnalysisVersion moves, then pin it", id)
		case got != want:
			t.Errorf("WaxFlow's %q decoder moved from %q to %q; decide whether loudness.AnalysisVersion moves, then update the pin", id, want, got)
		}
	}
	for id := range decoderVersions {
		if format.DecoderVersion(codec.ID(id)) == "" {
			t.Errorf("%q is pinned here but WaxFlow no longer decodes it", id)
		}
	}
}

// demuxerVersions pins each WaxFlow input's demuxer version, which a demuxer bumps when
// it delivers other samples for an unchanged file (another trim, another track). The
// decoder pins cannot see that: the 6ddab60 bump's stale measurements, a chained Ogg
// file read to its first link and an MP3 of joined streams to its first, were the Ogg
// and MPEG demuxers'. Demuxers carry a version from that bump on.
var demuxerVersions = map[string]string{
	"flac":     "flacn-demux-3",
	"wav":      "riff-demux-2",
	"aiff":     "aiff-demux-2",
	"ogg":      "ogg-demux-6",
	"mp4":      "mp4-demux-6",
	"mka":      "mka-demux-4",
	"adts":     "adts-demux-3",
	"ape":      "apen-demux-3",
	"wavpack":  "wv-demux-4",
	"wma":      "asf-demux-6",
	"musepack": "mpc-demux-4",
	"mp3":      "mpa-demux-5",
}

func TestWaxFlowDemuxerVersionsPinned(t *testing.T) {
	t.Parallel()
	current := map[string]string{
		"flac": flacn.DemuxerVersion, "wav": riff.DemuxerVersion, "aiff": aiff.DemuxerVersion,
		"ogg": ogg.DemuxerVersion, "mp4": mp4.DemuxerVersion, "mka": mka.DemuxerVersion,
		"adts": adts.DemuxerVersion, "ape": apen.DemuxerVersion, "wavpack": wv.DemuxerVersion,
		"wma": asf.DemuxerVersion, "musepack": mpc.DemuxerVersion, "mp3": mpa.DemuxerVersion,
	}
	for _, in := range format.Inputs() {
		want, pinned := demuxerVersions[in]
		got, known := current[in]
		switch {
		case !pinned || !known:
			t.Errorf("WaxFlow reads %q, which is not pinned here; decide whether loudness.AnalysisVersion moves, then pin it", in)
		case got != want:
			t.Errorf("WaxFlow's %q demuxer moved from %q to %q; decide whether loudness.AnalysisVersion moves, then update the pin", in, want, got)
		}
	}
	if len(format.Inputs()) != len(demuxerVersions) {
		t.Errorf("WaxFlow reads %v, and %d inputs are pinned here", format.Inputs(), len(demuxerVersions))
	}
}
