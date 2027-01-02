-- Music track. Shares its PK with playable_item. Denormalized display columns
-- (the item read-view's source) sit alongside FK links to the normalized
-- entities, which browse/facet/rollups use. The WaxLabel adapter fills the tag
-- columns for every format; compilation drives Various Artists handling and
-- isrc feeds audit. bpm is the tempo the file states, rounded to a whole number
-- because that is what the MP4 tmpo atom stores. MusicBrainz ids live on the
-- entity rows (artist/album/release_group .mbid); track.mbid is the recording
-- id when known. artist_sort and composer_sort are the sort spellings the file or an
-- edit states, '' when none; each *_sort_key is what a sorted list compares, the
-- spelling folded through model.SortKey or, with none, the name it sorts in place of
-- (the artist, else the album artist; the composer). date is the release date the file or an
-- edit gives, as finely as it does ("2019", "2019-03", "2019-03-08"), '' for none, and year is
-- read off it. advisory is what the file says of its words (ITUNESADVISORY, an MP4's rtng), '' for
-- nothing. media through original_date are
-- what the track's own file states of its edition: its album takes the first five from
-- what its tracks state and its release group the last, a year, a month or a day. label
-- and catalog_number hold every value the file states, joined with "; ". album_held marks
-- a track somebody put on an album its file does not name, which has no say in those, held_at when
-- it was put there, and held_own_id the release its file named of its own then (or with none the
-- release group), '' for none, which the track goes by again once it is off. held_key is the key of the album
-- it was put on where a merge has taken it from there, for an unfold to give it back. gone_ids
-- is the release and the release group, a space between them, that its file named when the row of
-- that went, as to the trash. ids_off marks a track taken off its album meanwhile, when the file
-- could not be written: one that comes back naming those gives them up, but for held_own_id.
-- album_gain_db and album_peak are the ReplayGain of its album (RefreshAlbumGain), which the
-- tracks of one rip need not share. trim_start_ms and trim_end_ms are where somebody has the
-- track start and end inside its file, an end of 0 being the file's, while its primary file holds
-- the audio trim_essence, '' for no trim. clock_start_ms and clock_end_ms are the trim the track
-- plays by, 0 and 0 for its whole file, which its places and lyrics are read by; a track with no
-- file keeps the last (settleClockTx). clock_at is when it came to, and clock_was_ms the start before
-- that, for a place recorded earlier and sent since.
CREATE TABLE track (
  item_id      INTEGER PRIMARY KEY REFERENCES playable_item(id) ON DELETE CASCADE,
  artist       TEXT    NOT NULL DEFAULT '',
  artist_sort  TEXT    NOT NULL DEFAULT '',
  artist_sort_key TEXT NOT NULL DEFAULT '',
  album        TEXT    NOT NULL DEFAULT '',
  album_sort   TEXT    NOT NULL DEFAULT '',  -- the album's sort spelling as stated, '' when none
  album_artist TEXT    NOT NULL DEFAULT '',
  album_artist_sort TEXT NOT NULL DEFAULT '', -- the album artist's, likewise
  composer     TEXT    NOT NULL DEFAULT '',
  composer_sort TEXT   NOT NULL DEFAULT '',
  composer_sort_key TEXT NOT NULL DEFAULT '',
  comment      TEXT    NOT NULL DEFAULT '',
  track_no     INTEGER,
  track_total  INTEGER,
  disc_no      INTEGER,
  disc_total   INTEGER,
  date         TEXT    NOT NULL DEFAULT '',
  year         INTEGER GENERATED ALWAYS AS (CAST(NULLIF(substr(date, 1, 4), '') AS INTEGER)) STORED,
  bpm          INTEGER,
  genre        TEXT    NOT NULL DEFAULT '',
  compilation  INTEGER NOT NULL DEFAULT 0,
  -- 1 on a track flagged as a compilation that names no album artist and is of one artist's best-of,
  -- as every such track of its album is by them (settleCompilationsTx). album_artist_id is that artist.
  own_compilation INTEGER NOT NULL DEFAULT 0,
  advisory     TEXT    NOT NULL DEFAULT '' CHECK (advisory IN ('', 'explicit', 'clean')),
  isrc         TEXT    NOT NULL DEFAULT '',
  mbid         TEXT,
  media          TEXT  NOT NULL DEFAULT '',
  label          TEXT  NOT NULL DEFAULT '',
  barcode        TEXT  NOT NULL DEFAULT '',
  catalog_number TEXT  NOT NULL DEFAULT '',
  country        TEXT  NOT NULL DEFAULT '',
  original_date  TEXT  NOT NULL DEFAULT '',
  album_held   INTEGER NOT NULL DEFAULT 0,
  held_own_id  TEXT    NOT NULL DEFAULT '',
  held_key     TEXT    NOT NULL DEFAULT '',
  held_at      INTEGER NOT NULL DEFAULT 0,
  gone_ids     TEXT    NOT NULL DEFAULT '',
  ids_off      INTEGER NOT NULL DEFAULT 0,
  album_gain_db REAL,
  album_peak    REAL,
  trim_essence  TEXT    NOT NULL DEFAULT '',
  trim_start_ms INTEGER NOT NULL DEFAULT 0,
  trim_end_ms   INTEGER NOT NULL DEFAULT 0,
  clock_start_ms INTEGER NOT NULL DEFAULT 0,
  clock_end_ms   INTEGER NOT NULL DEFAULT 0,
  clock_was_ms   INTEGER NOT NULL DEFAULT 0,
  clock_at       INTEGER NOT NULL DEFAULT 0,
  artist_id       INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  album_artist_id INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  album_id        INTEGER REFERENCES album(id)  ON DELETE SET NULL
);
CREATE INDEX track_artist          ON track(artist_sort_key);
CREATE INDEX track_album           ON track(album);
CREATE INDEX track_artist_id       ON track(artist_id);
CREATE INDEX track_album_artist_id ON track(album_artist_id);
-- An album's own tracks come off this ahead of the held ones, each in the order cataloged.
CREATE INDEX track_album_id        ON track(album_id, album_held);
-- The flagged ones of an album by how they are filed and by artist, so that a write which touches the
-- album learns whether they are all by one from the first and the last.
CREATE INDEX track_flagged         ON track(album_id, own_compilation, artist_id, album_artist_id) WHERE compilation = 1;
-- The people a track's composer text names, in order, so that a rule finds one of several by its
-- key: a scan keeps composers as text and makes no artist of them.
CREATE TABLE track_composer (
  item_id   INTEGER NOT NULL REFERENCES track(item_id) ON DELETE CASCADE,
  position  INTEGER NOT NULL,
  name      TEXT    NOT NULL,
  match_key TEXT    NOT NULL,
  PRIMARY KEY (item_id, position)
) WITHOUT ROWID;
CREATE INDEX track_composer_key ON track_composer(match_key);
-- Recording-MBID lookup for cross-catalog ResolveRef (the strong-id rung). Partial
-- + COLLATE NOCASE keeps the index tiny (most tracks have no recording id) and
-- matches the case-insensitive lookup, since MBID case is the only cross-catalog
-- variance. Without it every strong-id resolve full-scans track.
CREATE INDEX track_mbid ON track(mbid COLLATE NOCASE) WHERE mbid IS NOT NULL;
