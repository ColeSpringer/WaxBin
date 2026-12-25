package decode

import (
	"context"

	"github.com/colespringer/waxflow/format"
)

// Extent is what a walk of a file's frame headers settles about its audio.
type Extent struct {
	// DurationMS is how long the file plays, 0 when the walk settles no length. The decoder can
	// stop ahead of audio other players go on to, as at a joined MP3's stream of another sample
	// rate or channel count. Nothing here tells of that: hold it against the parser's length.
	DurationMS int64
	// Joined lists the streams joined end to end into the file in the order they play, as
	// chapters concatenated into one MP3 or the songs of a chained Ogg rip are. It is nil
	// for a file of one stream.
	Joined []JoinedStream
	// UnplayedBytes is what the file goes on for past the audio that plays, in a stream of
	// another codec or format, as a rip of a station that changed its encoder does.
	UnplayedBytes int64
}

// JoinedStream is one of the streams joined into a file. Its bytes, tags and all, are a
// file of their own, which a tag reader can read its title from.
type JoinedStream struct {
	StartMS      int64 // where it starts on the file's timeline
	Offset, Size int64 // its bytes in the file
	// Tagged says it holds tags about a recording that a reader of the whole file does not
	// take: a joined chapter's, and not an encoder's stamp or a bare timestamp.
	Tagged bool
}

// Walk settles how path's audio runs by reading its frame headers to the end, which reads
// most of the file and decodes no PCM. It is for a file whose tag parser found joined
// streams or stopped short of the end; for any other the parser's own length will do.
//
// ErrUnsupported means this build cannot decode the input.
func Walk(ctx context.Context, path string) (*Extent, error) {
	f, med, err := probeEngine().open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	defer med.Close()
	if err := format.WalkMedia(ctx, med); err != nil {
		return nil, mapErr("decode.Walk", err)
	}
	info := med.Info()
	t := info.Default()
	ext := &Extent{UnplayedBytes: info.Unplayed}
	if !t.SamplesAdvisory {
		ext.DurationMS = probeDuration(t.Samples, t.Fmt.Rate)
	}
	for _, j := range info.Joined {
		ext.Joined = append(ext.Joined, JoinedStream{
			StartMS: probeDuration(j.Start, t.Fmt.Rate), Offset: j.Offset, Size: max(j.End-j.Offset, 0), Tagged: j.Unread,
		})
	}
	return ext, nil
}
