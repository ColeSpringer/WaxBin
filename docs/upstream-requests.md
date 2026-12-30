# Upstream requests

The standing list of things WaxBin wants from the sibling Wax repos it depends
on. Only wax-series dependencies belong here.

## WaxLabel

**An MP3 or raw AAC stream ends at the first bytes that are neither a frame nor
a known tag, though the stream goes on behind them.** Two kinds of file people
have end that way:

- Chapters LAME or ffmpeg encoded, tagged by Debian's `id3v2` (0.1.12) and joined
  with `cat`. The tool keeps the low byte of each character past Latin-1 in the
  ID3v1 title, so a curly quote or a Cyrillic capital leaves a control byte, the
  tag is taken for none, and the first chapter is all that is read. Without the
  length header those encoders write, the same files read whole.
- An AAC radio recording that lost its connection for a moment. The rest of the
  torn frame ends the stream, half way through in the one tried (6.0 s of
  11.7 s). An MP3 with the same hole reads to its end.

`Document.Properties` then gives the first part's length, and
`HashAudioEssence` the first part's digest.

Wanted: the audio read on where a run of frames of the same stream follows, as
an MP3's is past a hole.

Shipped workaround: `meta` asks `decode.Walk` for the length and the joined
streams wherever WaxLabel reports `trailing-bytes` or `chained-stream`, and where
WaxLabel did not reach the last of them it makes the file's digest from each
stream's own (`joined-mp3-frames-v2`), or a joined book would read as a copy of
its first chapter. A recording with a hole has its digest made of the two parts.

`TestReadTakesTheLengthThatPlays` (`meta/audio_test.go`) fails when WaxLabel
reads these whole.

**An MP3 joined from files of several sample rates has the length of the first
rate's alone.** The 64 kb MP3s LibriVox serves of Short Poetry Collection 001 are
at 24, 44.1 and 48 kHz, and the 128 kb ones at 44.1 and 48. Two of them joined
with `cat`, 47.8 s at 24 kHz and 37.8 s at 44.1, read as 47.8 s where ffmpeg plays
85.7. Nothing warns of the rest, which is all `MPEG audio` to `Describe`. Only
where the first file is the one of its rate and the last ends in no ID3v1 tag is
the rest `trailing-bytes`, and there `HashAudioEssence` gives the first file's
digest.

Wanted: the length of every stream added up, whatever its sample rate, as those of
another channel count are.

Shipped workaround: where the rest is `trailing-bytes`, `meta` parses it as a file
of its own (`libraryParts`) and makes the length and the digest of both. Elsewhere
the length stays short, and `analyze` alone says so, as `corrupt_audio`.

`TestReadKeepsTheLengthOfEveryChapter` (`meta/audio_test.go`) fails when WaxLabel
reads on past another sample rate.

**A joined MP3 whose first file was cut short has the length that file states.** A
download that broke off, first among the chapters of a book joined with `cat`. Of
five chapters ffmpeg encoded, the first of 60 s cut at 55%, 60 s are read where
ffmpeg plays 423, and nothing warns of the rest. With a later chapter cut instead
the file reads whole.

Wanted: the streams measured one by one where the first header's byte count ends
at no frame, as they are where it ends at another stream.

Shipped workaround: none, since the parse gives no sign of it. `analyze` reports the
torn frame as `corrupt_audio`.

`TestACutFirstChapterHidesTheRest` (`meta/audio_test.go`) fails when WaxLabel reads
these whole.

**A list of MusicBrainz ids an ID3v2.3 tag joins in one value is read as one value.**
ID3v2.3 has no separator for a frame of several values, so taggers join them with a mark
of their own: Picard with "/" unless told otherwise, "; " being what its manual suggests,
and beets with "/". A song crediting two artists then holds
`TXXX:MusicBrainz Artist Id` as `<id>/<id>`, which `MusicBrainz.ArtistID` gives as one id
that is none, beside two names. Anyone pairing ids with names by position is one id
short, or takes the two artists for one.

Wanted: the keys that list ids (`MUSICBRAINZ_ARTISTID`, `MUSICBRAINZ_ALBUMARTISTID`) read
apart at "/" and ";" from an ID3v2.3 tag, where every part is an id. No id holds either
mark.

Shipped workaround: `meta` takes the value apart itself (`splitIDList`), in its reader and
where its writer reads what a file lists.

`TestReadsArtistIDsJoinedInOneValue` (`meta/creditlists_test.go`) holds the workaround to
it. It does not fail when WaxLabel reads them apart: `splitIDList` then has nothing to do
and can go.

**Who played what on an MP3 is not under `PERFORMER`.** Picard writes the musicians of a
track in the ID3v2.4 list made for them, `TMCL`, an instrument and a name by turns, and
in a FLAC, an Ogg or an APEv2 tag as `PERFORMER`, "Ann (guitar)". WaxLabel gives the
producers and engineers of the MP3's `TIPL` under `PRODUCER` and `ENGINEER`, and the
musicians as one run of `TMCL` values ("guitar", "Ann", "drums", "Bob"). An ID3v2.3 tag has
one list for both, `IPLS`: its production credits are given and its musicians are dropped,
with nothing to say that the file names any.

Wanted: both lists read and written under `PERFORMER`, as the production credits of the
same frames are, a value for each instrument.

Shipped workaround: `meta` takes `TMCL` in pairs where a file holds no `PERFORMER`, and
writes an edit of the performers back into it (`creditValues`, `putCredit`). The musicians
of an ID3v2.3 tag stay unknown, and performers named by hand go beside them.

`TestCreditsTheTagLibraryLeavesInTheirSecondTag` (`meta/rolecredits_test.go`) fails when
WaxLabel reads either list.

**An APEv2 `MixArtist` is not `REMIXER`.** That is the item Picard writes a remixer in on a
Musepack, WavPack or Monkey's Audio file, and WaxLabel gives it as a key of its own.

Wanted: read as `REMIXER`, and written where the file has it.

Shipped workaround: `meta` reads `MIXARTIST` where a file holds no `REMIXER`, and an edit of
the remixer takes it off the file.

Test: that of the request above.

## WaxFlow

**Of MP3s joined end to end, the ones with another channel count or sample rate
than the first are dropped.** A LibriVox collection has many readers, some mono and
some stereo (of the first sixteen chapters of Short Poetry Collection 001, ten are
stereo and six mono) and some at another rate, and joining chapters with `cat` is
how people make one file of a book. Two chapters of that one, 47.9 s in stereo and
37.8 s in mono, decode to 47.9 s where ffmpeg plays 85.7: the second is "608593
trailing bytes are not frames, dropped". A stereo one between two mono ones is
skipped as "unparsable bytes". A chained Ogg of links that differ so plays whole.

Wanted: a joined MP3 played on past such a change, converted to the first
stream's format as a chained Ogg link is, and its streams listed
(`format.Info.Joined`).

Shipped workaround: `meta` keeps the tag library's length where `decode.Walk`
falls short of it and reports `unplayed_audio`. The book has no chapters, its
loudness, waveform and fingerprint cover the part that decodes, and `analyze`
calls the rest damage.

`TestReadKeepsTheLengthOfEveryChapter` (`meta/audio_test.go`) fails when WaxFlow
plays these whole.

**A joined MP3 ends early where one of its files ends inside a frame.** Again a
download that broke off, or a file cut at a byte, among the chapters of a book. Of
five chapters ffmpeg encoded, 450 s in all, with the last 100 bytes of the second
missing, 160 s decode: the length the first two state. ffmpeg plays all of it. The
walk notes "the run holds 11108 frames past the 6129 the metadata frame declares"
and lists two streams. Without that frame, or with an ID3v1 tag behind each chapter,
the file plays whole.

Wanted: the files behind the torn one played and listed, as behind a whole one.

Shipped workaround and test: those of the request above.
