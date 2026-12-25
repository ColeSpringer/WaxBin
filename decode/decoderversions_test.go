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
// The a9e2596 bump moved AAC's two. aac-dec-4 and aac-hedec-3 play noise bands at the energy
// the stream states, which moved every AAC file tried that codes them (ffmpeg's encoder does
// unless told not to), an fdk one by 0.9 LU, and play on past a damaged frame that ended the
// decode. loudness.AnalysisVersion moved to 6 for them and for the demuxers.
var decoderVersions = map[string]string{
	"pcm":         "pcm-1",
	"flac":        "flac-dec-2",
	"mp3":         "mp3-dec-1",
	"alac":        "alac-dec-1",
	"aac-lc":      "aac-dec-4",
	"he-aac":      "aac-hedec-3",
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
// decoder pins cannot see that. The a9e2596 bump moved five, and two stale a measurement:
// mpa-demux-7 reads joined MP3s whose parts end in an mp3gain tag or an odd ID3v1 tag past
// the first of them, and flacn-demux-4 gives a FLAC with a speaker mask its own layout,
// which loudness weighs channels by. The Matroska, Ogg and MP4 moves (exact Vorbis seeks,
// links listed, sound track tags) left every whole file tried as it was.
var demuxerVersions = map[string]string{
	"flac":     "flacn-demux-4",
	"wav":      "riff-demux-2",
	"aiff":     "aiff-demux-2",
	"ogg":      "ogg-demux-7",
	"mp4":      "mp4-demux-7",
	"mka":      "mka-demux-7",
	"adts":     "adts-demux-3",
	"ape":      "apen-demux-3",
	"wavpack":  "wv-demux-4",
	"wma":      "asf-demux-6",
	"musepack": "mpc-demux-4",
	"mp3":      "mpa-demux-7",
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
