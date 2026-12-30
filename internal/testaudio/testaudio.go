// Package testaudio synthesizes minimal tagged audio files for tests. It is not
// part of the public API; it lives under internal/ so identity, store, and
// facade tests can share one MP3 builder.
package testaudio

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
)

// mp3BitrateIndex is the MPEG-1 Layer III header's index of each bit rate in kb/s.
var mp3BitrateIndex = map[int]byte{32: 1, 40: 2, 48: 3, 56: 4, 64: 5, 80: 6, 96: 7, 112: 8, 128: 9,
	160: 10, 192: 11, 224: 12, 256: 13, 320: 14}

// mp3Frame builds one valid MPEG-1 Layer III frame: a real 4-byte frame header
// (sync, MPEG1/L3, kbps, 44100 Hz, stereo) followed by main-data filled with fill,
// 144 * kbps * 1000 / 44100 bytes in all (417 at 128 kb/s). A real header matters
// because WaxLabel's essence hash covers the decoded frames, so a fake sync word alone
// yields "no audio essence". main-data is part of the hashed region, so two frames with
// different fill have different essence.
func mp3Frame(kbps int, fill byte) []byte {
	f := make([]byte, 144*kbps*1000/44100)
	f[0], f[1], f[2], f[3] = 0xFF, 0xFB, mp3BitrateIndex[kbps]<<4, 0x00
	for i := 4; i < len(f); i++ {
		f[i] = fill
	}
	return f
}

// frames concatenates n 128 kb/s MPEG frames whose fill bytes derive from seed, so a
// distinct seed yields distinct (but deterministic) audio essence.
func frames(n int, seed byte) []byte { return FramesAt(128, n, seed) }

// FramesAt is frames at another bit rate (a key of mp3BitrateIndex). Every frame plays
// 1152 samples, so n frames run as long at any rate: one part in two encodings.
func FramesAt(kbps, n int, seed byte) []byte {
	var out []byte
	for i := range n {
		out = append(out, mp3Frame(kbps, seed+byte(i*7+3))...)
	}
	return out
}

const defaultFrames = 20

// DefaultAudio returns a fixed, deterministic run of valid MPEG-1 Layer III
// frames standing in for MP3 audio. Because the frames are real, a tag reader
// can compute a genuine tag-independent essence hash over them, and two files
// built with this payload share essence (they dedup to one item).
func DefaultAudio() []byte { return frames(defaultFrames, 0) }

// AudioWithSeed is DefaultAudio with seed-varied main-data, for when a test needs
// two files with distinct essence (distinct items) rather than the shared payload.
func AudioWithSeed(seed byte) []byte { return frames(defaultFrames, seed) }

// BuildMP3 builds an MP3 with an ID3v2.3 tag (TIT2/TPE1/TPE2/TALB/TRCK) over the
// default audio payload.
func BuildMP3(title, artist, album string, track int) []byte {
	return BuildMP3WithAudio(title, artist, album, track, DefaultAudio())
}

// BuildMP3WithAudio is BuildMP3 with a caller-supplied audio essence payload, so
// a test can vary tags while holding the essence constant (or vice versa).
func BuildMP3WithAudio(title, artist, album string, track int, audio []byte) []byte {
	var frames []byte
	frames = append(frames, id3v23TextFrame("TIT2", title)...)
	frames = append(frames, id3v23TextFrame("TPE1", artist)...)
	frames = append(frames, id3v23TextFrame("TPE2", artist)...) // album artist
	frames = append(frames, id3v23TextFrame("TALB", album)...)
	frames = append(frames, id3v23TextFrame("TRCK", strconv.Itoa(track))...)

	size := len(frames)
	out := []byte{'I', 'D', '3', 3, 0, 0,
		byte((size >> 21) & 0x7f), byte((size >> 14) & 0x7f),
		byte((size >> 7) & 0x7f), byte(size & 0x7f)}
	out = append(out, frames...)
	out = append(out, audio...)
	return out
}

// TXXXFrame is one ID3v2 user-defined text frame. WaxLabel canonicalizes a TXXX
// description to a tag key, so this is how a fixture sets a key with no dedicated
// ID3 frame (NARRATOR, MEDIATYPE, SOURCE_URL). The description is normalized on
// read but the value is not, which is what makes an untrimmed value testable.
type TXXXFrame struct{ Desc, Value string }

// MP3Spec describes the tags to stamp into a richer fixture for exercising the
// full music model (composer, genre, disc, year, compilation). Zero-valued
// fields are omitted so the resulting file carries only the frames a test sets.
type MP3Spec struct {
	Title, Artist, AlbumArtist, Album string
	Genre, Composer                   string
	// Label is the release label, which ID3 carries in TPUB rather than a TXXX. Its
	// two siblings, BARCODE and CATALOGNUMBER, have no dedicated frame and go through
	// TXXX instead.
	Label string
	// Subtitle is written to TIT3, the ID3 subtitle frame Mp3tag and Picard write for a
	// SUBTITLE field, which the tag library reads as a custom key of that frame id.
	Subtitle          string
	Track, Disc, Year int
	// TrackTotal and DiscTotal ride their number's frame as "n/total" when set.
	TrackTotal, DiscTotal int
	Compilation           bool
	// BPM is written verbatim into TBPM. It is a string because ID3 stores the text a
	// tagger wrote, so a DJ tool's fractional "174.6" is a real fixture case.
	BPM   string
	TXXX  []TXXXFrame // user-defined frames, in order
	Audio []byte      // nil uses DefaultAudio
}

// BuildMP3FromSpec builds an ID3v2.3-tagged MP3 from spec over valid MPEG frames.
func BuildMP3FromSpec(s MP3Spec) []byte {
	audio := s.Audio
	if audio == nil {
		audio = DefaultAudio()
	}
	var frames []byte
	add := func(id, text string) {
		if text != "" {
			frames = append(frames, id3v23TextFrame(id, text)...)
		}
	}
	add("TIT2", s.Title)
	add("TPE1", s.Artist)
	add("TPE2", s.AlbumArtist)
	add("TALB", s.Album)
	add("TCON", s.Genre)
	add("TPUB", s.Label)
	add("TCOM", s.Composer)
	add("TIT3", s.Subtitle)
	add("TBPM", s.BPM)
	numbered := func(n, total int) string {
		if total > 0 {
			return strconv.Itoa(n) + "/" + strconv.Itoa(total)
		}
		return strconv.Itoa(n)
	}
	if s.Track > 0 {
		add("TRCK", numbered(s.Track, s.TrackTotal))
	}
	if s.Disc > 0 {
		add("TPOS", numbered(s.Disc, s.DiscTotal))
	}
	if s.Year > 0 {
		add("TYER", strconv.Itoa(s.Year))
	}
	if s.Compilation {
		add("TCMP", "1") // iTunes compilation flag
	}
	for _, x := range s.TXXX {
		frames = append(frames, id3v23TXXXFrame(x.Desc, x.Value)...)
	}

	size := len(frames)
	out := []byte{'I', 'D', '3', 3, 0, 0,
		byte((size >> 21) & 0x7f), byte((size >> 14) & 0x7f),
		byte((size >> 7) & 0x7f), byte(size & 0x7f)}
	out = append(out, frames...)
	return append(out, audio...)
}

// ListFrame is one ID3v2 text frame with its values, a NUL between them: the people of a TIPL, a
// TMCL or an ID3v2.3 IPLS by turns with what each did, or a TXXX's description and its value.
type ListFrame struct {
	ID     string
	Values []string
}

// BuildMP3Lists builds an MP3 of audio with an ID3v2.3 or 2.4 tag of frames, as Picard writes one.
func BuildMP3Lists(version byte, audio []byte, frames ...ListFrame) []byte {
	syncsafe := func(n int) []byte {
		return []byte{byte((n >> 21) & 0x7f), byte((n >> 14) & 0x7f), byte((n >> 7) & 0x7f), byte(n & 0x7f)}
	}
	encoding, size := byte(0x03), syncsafe // UTF-8
	if version == 3 {
		encoding, size = 0, func(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }
	}
	var body []byte
	for _, f := range frames {
		text := append([]byte{encoding}, strings.Join(f.Values, "\x00")...)
		body = append(append(append(body, f.ID...), size(len(text))...), 0, 0)
		body = append(body, text...)
	}
	out := append([]byte{'I', 'D', '3', version, 0, 0}, syncsafe(len(body))...)
	return append(append(out, body...), audio...)
}

// id3v23TextFrame builds a UTF-8 text frame (ID3v2.3 uses a plain big-endian
// 32-bit size, not synchsafe).
func id3v23TextFrame(id, text string) []byte {
	body := append([]byte{0x03}, []byte(text)...) // 0x03 == UTF-8
	size := len(body)
	frame := append([]byte(id),
		byte(size>>24), byte(size>>16), byte(size>>8), byte(size),
		0, 0) // flags
	return append(frame, body...)
}

// id3v23TXXXFrame builds a user-defined text frame: encoding byte, then a
// NUL-terminated description followed by the value.
func id3v23TXXXFrame(desc, value string) []byte {
	body := []byte{0x03} // 0x03 == UTF-8
	body = append(body, []byte(desc)...)
	body = append(body, 0x00)
	body = append(body, []byte(value)...)
	size := len(body)
	frame := append([]byte("TXXX"),
		byte(size>>24), byte(size>>16), byte(size>>8), byte(size),
		0, 0) // flags
	return append(frame, body...)
}

// id3v1Field renders s into an ID3v1 fixed-width slot, truncating to n bytes and
// NUL-padding. The silent truncation is inherent to the format and is why WaxBin
// ranks ID3v1 last among legacy containers.
func id3v1Field(s string, n int) []byte {
	b := make([]byte, n)
	copy(b, s)
	return b
}

// APEv2Tag builds an APEv2 tag with a header and a footer around items (APEv2Item), the
// tag foobar2000 and Mp3tag write to an MP3 when told to use APEv2.
func APEv2Tag(items ...[]byte) []byte {
	body := bytes.Join(items, nil)
	header := func(flags uint32) []byte {
		b := binary.LittleEndian.AppendUint32([]byte("APETAGEX"), 2000)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)+32))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(items)))
		b = binary.LittleEndian.AppendUint32(b, flags)
		return append(b, make([]byte, 8)...)
	}
	return slices.Concat(header(0xA0000000), body, header(0x80000000))
}

// APEv2Item builds one APEv2 item; bin marks a binary value, as a cover's
// ("Cover Art (Front)", a file name, a NUL, then the image).
func APEv2Item(key string, bin bool, value []byte) []byte {
	var flags uint32
	if bin {
		flags = 2
	}
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(value)))
	b = binary.LittleEndian.AppendUint32(b, flags)
	return slices.Concat(b, []byte(key), []byte{0}, value)
}

// ID3v23PictureTag builds an ID3v2.3 tag holding one front-cover PNG, which a tagger can
// leave ahead of a FLAC.
func ID3v23PictureTag(png []byte) []byte {
	body := slices.Concat([]byte{0}, []byte("image/png"), []byte{0, 3, 0}, png)
	n := len(body)
	frame := slices.Concat([]byte("APIC"), []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 0, 0}, body)
	n = len(frame)
	return slices.Concat([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}, frame)
}

// AppendID3v1 appends a 128-byte ID3v1 trailer to an MP3 payload. Pass a bare
// audio payload (DefaultAudio) to build the ID3v1-only file that has no
// authoritative tag set at all, which is the case where every canonical value has to
// come from the legacy container.
func AppendID3v1(mp3 []byte, title, artist, album string) []byte {
	out := append([]byte(nil), mp3...)
	out = append(out, 'T', 'A', 'G')
	out = append(out, id3v1Field(title, 30)...)
	out = append(out, id3v1Field(artist, 30)...)
	out = append(out, id3v1Field(album, 30)...)
	out = append(out, id3v1Field("", 4)...)  // year
	out = append(out, id3v1Field("", 30)...) // comment
	out = append(out, 0xFF)                  // genre: 0xFF == unset
	return out
}
