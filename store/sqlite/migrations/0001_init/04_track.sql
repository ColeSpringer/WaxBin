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
-- (the artist, else the album artist; the composer). media through original_date are
-- what the track's own file states of its edition: its album takes the first five from
-- what its tracks state and its release group the last, a year, a month or a day. label
-- and catalog_number hold every value the file states, joined with "; ". album_held marks
-- a track somebody put on an album its file does not name, which has no say in those.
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
  year         INTEGER,
  bpm          INTEGER,
  genre        TEXT    NOT NULL DEFAULT '',
  compilation  INTEGER NOT NULL DEFAULT 0,
  isrc         TEXT    NOT NULL DEFAULT '',
  mbid         TEXT,
  media          TEXT  NOT NULL DEFAULT '',
  label          TEXT  NOT NULL DEFAULT '',
  barcode        TEXT  NOT NULL DEFAULT '',
  catalog_number TEXT  NOT NULL DEFAULT '',
  country        TEXT  NOT NULL DEFAULT '',
  original_date  TEXT  NOT NULL DEFAULT '',
  album_held   INTEGER NOT NULL DEFAULT 0,
  artist_id       INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  album_artist_id INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  album_id        INTEGER REFERENCES album(id)  ON DELETE SET NULL
);
CREATE INDEX track_artist          ON track(artist_sort_key);
CREATE INDEX track_album           ON track(album);
CREATE INDEX track_artist_id       ON track(artist_id);
CREATE INDEX track_album_artist_id ON track(album_artist_id);
CREATE INDEX track_album_id        ON track(album_id);
-- Recording-MBID lookup for cross-catalog ResolveRef (the strong-id rung). Partial
-- + COLLATE NOCASE keeps the index tiny (most tracks have no recording id) and
-- matches the case-insensitive lookup, since MBID case is the only cross-catalog
-- variance. Without it every strong-id resolve full-scans track.
CREATE INDEX track_mbid ON track(mbid COLLATE NOCASE) WHERE mbid IS NOT NULL;
