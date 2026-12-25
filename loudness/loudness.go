// Package loudness models EBU R128 / ReplayGain 2.0 loudness for the catalog:
// the Result a track's measurement is stored as, the reference level its gain is
// computed against, and the conversion from a measured dB domain into that
// Result.
//
// The measurement itself belongs to WaxFlow, whose BS.1770 meter rides the
// analyze pass's single decode. This package deliberately owns no BS.1770
// implementation of its own: two implementations that can disagree is a
// liability, and the measuring one is conformance-tested.
package loudness

import "math"

// ReferenceLUFS is the ReplayGain 2.0 / EBU R128 reference loudness. Track gain
// is the dB adjustment that would bring a track's integrated loudness to it.
const ReferenceLUFS = -18.0

// AnalysisVersion identifies the loudness algorithm. The analyze pass keys its
// per-file stamp on the combined analyze version; bumping this is one reason to
// force re-analysis.
//
// Version 2 is the first bump made because the decoder's output changed rather
// than anything in this package. HE-AAC files measured under version 1 were
// decoded from their LC core alone, at half the bandwidth and in mono where the
// file is parametric stereo, so their loudness and peaks are off by dB. The same
// WaxFlow bump added WavPack, Monkey's Audio and WMA decoding, and fpcalc hosts
// had already stamped those files with a fingerprint and no measurement at all.
// AAC-LC and Vorbis moved too, but only within WaxFlow's MDCT tolerance, which
// its own test gates hold at around 1e-9.
//
// Version 3 names two more. Ogg Opus measurements under version 2 include the
// OpusHead output gain, which the ReplayGain write-back now sets, so they are taken
// again without it. And the same WaxFlow bump added WMA Lossless, Pro and Voice,
// G.711 and both ADPCM families, which fpcalc hosts had stamped with a fingerprint
// and no measurement, as version 2 found for WavPack, Monkey's Audio and WMA.
//
// Version 4 is for what the WaxFlow bump to c9d9659 reads differently. A FLAC with
// a bad frame within 16 MiB of its end was measured up to that frame and stamped as
// measured (further back the read failed, and the file was retried), and one in Ogg
// was measured with the damaged page's audio closed up. Both now read to their full
// length, with silence where audio is lost. An Ogg Opus or Vorbis stream that starts
// at a granule other than 0 changed in its length and its first samples, and nothing
// stored marks those files, so no narrower re-selection would find them.
//
// Version 5 is for what the WaxFlow bump to 6ddab60 reads whole. A chained Ogg file, a
// stream rip of one link per song, was measured to the end of its first link, and an MP3
// of streams joined end to end, as concatenated chapters are, to the end of the first
// stream's Xing count, and both were stamped as measured. MP3 in Matroska and free-format
// MP3 had no decoder, so fpcalc hosts stamped them with a fingerprint and no measurement.
// A WMA file cut short now reads the superframes its last packet holds whole.
//
// Version 6 is for what the WaxFlow bump to a9e2596 decodes differently. The noise bands of
// AAC, which ffmpeg's encoder codes unless told not to and fdk's at low bit rates, played at
// the wrong energy: a file from fdk measured 0.9 LU quiet. An MP3 of joined chapters whose
// files each end in an mp3gain tag, or in an ID3v1 tag Debian's id3v2 wrote, was measured to
// the end of the first and stamped. And a FLAC of 2.1, 3.1 or 4.0 that names its speakers was
// weighed as the layout FLAC assumes for its channel count, up to 0.4 LU off.
//
// It is not a cheap way to re-measure. The analyze pass has no measure-only path
// and PutAnalysis rewrites the fingerprint and its index terms on every store, so
// any bump here re-runs the whole pipeline. It is bumped because it names what
// went stale.
const AnalysisVersion = 6

// Result is a track's measured loudness.
type Result struct {
	IntegratedLUFS float64 // EBU R128 integrated loudness (LUFS)
	SamplePeak     float64 // linear peak amplitude (1.0 == full scale)
	Valid          bool    // false when the track is silent/too short to gate
}

// TrackGainDB returns the ReplayGain track gain in dB for an integrated loudness:
// the adjustment that brings the track to the reference loudness.
func TrackGainDB(integratedLUFS float64) float64 { return ReferenceLUFS - integratedLUFS }

// FromMeasurement builds a Result from a whole-file measurement in the dB
// domain: integrated loudness in LUFS and the maximum sample magnitude in dBFS.
// It takes plain floats rather than a decoder type so this package stays
// independent of the one that produces them.
//
// Material that never passes the absolute gate (silence, or a track too short to
// form one) measures as math.Inf(-1), which reads as unmeasured: Valid stays
// false and the caller stores nothing. The peak is converted independently of
// the gate, so it is still present on an invalid Result.
//
// Note this is a sample peak, not a true peak. The distinction is why the
// conversion lives here rather than at the call site: an oversampled true peak
// exceeds full scale on material a sample peak reports at 1.0, and the catalog's
// track_peak column means the latter.
func FromMeasurement(integratedLUFS, samplePeakDB float64) Result {
	r := Result{SamplePeak: peakFromDB(samplePeakDB)}
	// A non-finite loudness of any kind has no usable gain: -Inf is the gate
	// reporting silence, and +Inf/NaN would poison TrackGainDB and every value
	// derived from it downstream. Both read as unmeasured rather than stored.
	if math.IsInf(integratedLUFS, 0) || math.IsNaN(integratedLUFS) {
		return r
	}
	r.IntegratedLUFS = integratedLUFS
	r.Valid = true
	return r
}

// peakFromDB converts a dBFS peak to the linear amplitude the catalog stores. Any
// non-finite input maps to 0: silence reports -Inf (zero amplitude, which dbToLin
// would also yield), while +Inf and NaN are nonsensical for a sample peak and would
// otherwise store a value (notably +Inf) that breaks JSON marshaling downstream.
func peakFromDB(db float64) float64 {
	if math.IsInf(db, 0) || math.IsNaN(db) {
		return 0
	}
	return dbToLin(db)
}

// dbToLin converts dBFS to a linear amplitude.
func dbToLin(db float64) float64 { return math.Pow(10, db/20) }
