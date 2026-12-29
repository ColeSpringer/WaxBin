-- The book grouping above the individual title (the album abstraction for
-- books). The decimal/string sequence lives on the book, not the series.
-- match_key dedups by normalized name, and is the only key there is: a series
-- carries no external id. Book enrichment resolves a release from a tagged
-- release id and never reaches the series above it, so an mbid column here
-- would need a MusicBrainz series ladder or an Audible-style provider before
-- anything could write one.
CREATE TABLE series (
  id        INTEGER PRIMARY KEY,
  pid       TEXT    NOT NULL UNIQUE,
  name      TEXT    NOT NULL,
  sort_key  TEXT    NOT NULL,
  match_key TEXT    NOT NULL UNIQUE
);
-- Keyset enumeration in collation order (EntityPage) walks this index, matching
-- artist/release_group/album/genre, so all five entity kinds page the same way.
CREATE INDEX series_sort ON series(sort_key);
-- Search finds a series as it finds an artist (artist_joined_key), so "enders game" is
-- Ender's Game.
CREATE INDEX series_joined_key ON series(replace(match_key, ' ', ''));

-- Audiobook subtype. Shares its PK with playable_item, mirroring track. It
-- keeps denormalized display columns (author/narrator/series sequence)
-- alongside FK links to normalized entities (author_id -> artist, series_id ->
-- series), so the read view renders without extra joins while browse/facet use
-- the entities. A book is backed by one file (single-file M4B) or many (one
-- part per file) through item_file edges. total_duration_ms is the write-
-- maintained sum of its parts' durations (recomputed whenever the part set
-- changes: scan and trash; checked by db verify), so display, filter, and sort
-- agree on a multi-file book without a per-row correlated subquery. mbid is
-- the MusicBrainz release id; audiobooks are sparse in MusicBrainz, so
-- enrichment acts only on an explicit release id.
CREATE TABLE book (
  item_id         INTEGER PRIMARY KEY REFERENCES playable_item(id) ON DELETE CASCADE,
  subtitle        TEXT    NOT NULL DEFAULT '',
  author          TEXT    NOT NULL DEFAULT '',   -- primary author display
  author_sort     TEXT    NOT NULL DEFAULT '',   -- the sort spelling stated, '' when none
  author_sort_key TEXT    NOT NULL DEFAULT '',   -- author_sort, else author, folded
  author_id       INTEGER REFERENCES artist(id), -- primary author entity
  narrator        TEXT    NOT NULL DEFAULT '',   -- joined narrator display
  series_id       INTEGER REFERENCES series(id) ON DELETE SET NULL,
  series_seq      TEXT    NOT NULL DEFAULT '',   -- decimal/string sequence ("1", "1.5")
  series_seq_sort TEXT    NOT NULL DEFAULT '',   -- zero-padded form for ordering
  date            TEXT    NOT NULL DEFAULT '',   -- the release date stated: a year, a month or a day
  year            INTEGER GENERATED ALWAYS AS (CAST(NULLIF(substr(date, 1, 4), '') AS INTEGER)) STORED,
  publisher       TEXT    NOT NULL DEFAULT '',
  asin            TEXT    NOT NULL DEFAULT '',
  isbn            TEXT    NOT NULL DEFAULT '',   -- raw, as the tag spelled it
  isbn_key        TEXT    NOT NULL DEFAULT '',   -- identity.ISBNKey(isbn): what lookups compare
  edition         TEXT    NOT NULL DEFAULT '',
  abridged        INTEGER,                        -- NULL unknown, 0 unabridged, 1 abridged
  description     TEXT    NOT NULL DEFAULT '',
  genre           TEXT    NOT NULL DEFAULT '',    -- denormalized display, like track.genre
  mbid            TEXT,                           -- MusicBrainz release id, when known
  track_total     INTEGER,                        -- the parts the primary file's TRACKTOTAL counts
  total_duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX book_series ON book(series_id);
CREATE INDEX book_author ON book(author_id);
-- Strong-id lookups for cross-catalog ResolveRef (the book strong-id rung); without
-- them a book strong-id resolve full-scans book. mbid is nullable, so a partial index
-- works: `mbid = ?` provably implies the `mbid IS NOT NULL` predicate, so the planner
-- uses it. asin/isbn are NOT NULL DEFAULT '', so a partial `... <> ''` index is not
-- usable, because the planner cannot prove `asin = ?` implies `asin <> ''` (the bound
-- value could be ''), and the lookup would fall back to a full scan. They are therefore
-- full indexes; the empty-string rows sort together and an equality seek skips past them.
CREATE INDEX book_mbid ON book(mbid COLLATE NOCASE) WHERE mbid IS NOT NULL;
CREATE INDEX book_asin ON book(asin COLLATE NOCASE);
-- On the canonical key, not the raw column: identity.BookKey strips an ISBN's separators
-- while the column keeps them, so a hyphenated and an unhyphenated spelling of one book
-- would not compare equal. Wrapping the raw column in REPLACE() would forfeit the index.
CREATE INDEX book_isbn_key ON book(isbn_key);

-- Navigation chapters within a book or episode. start_ms/end_ms are offsets
-- within file_id (a single-file book has all chapters on one file; a
-- multi-file book has each part's chapters on its own file). position orders
-- chapters within their file; the read path orders by the file's
-- item_file.position then chapter.position and accumulates a book-timeline
-- offset, so chapters need no cross-file knowledge at write time. end_ms 0
-- means "until the next chapter or end of file". file_id is NULL for the rows an
-- episode keeps on its item (its feed chapters), whose offsets are the episode's own.
--
-- source is the origin of a chapter row: user (a curated list), embedded (audio
-- tags), cue (external .cue/chapter file), joined (the streams joined end to end
-- into a file, as concatenated chapters are), podcast_url (Podcasting-2.0 chapters
-- JSON), or synthetic (the scanner's whole-file placeholder for a part with no real
-- chapters). A scan of the file replaces every source's rows but the user's, and any
-- other writer its own source's alone; precedence ranks sources on read. Writers
-- always set it explicitly; there is deliberately no DEFAULT, so a writer that
-- forgets it fails loudly instead of silently mislabeling the row.
CREATE TABLE chapter (
  id           INTEGER PRIMARY KEY,
  book_item_id INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  file_id      INTEGER REFERENCES file(id) ON DELETE CASCADE,
  position     INTEGER NOT NULL,
  title        TEXT    NOT NULL DEFAULT '',
  start_ms     INTEGER NOT NULL DEFAULT 0,
  end_ms       INTEGER NOT NULL DEFAULT 0,
  source       TEXT    NOT NULL              -- user|embedded|cue|joined|podcast_url|synthetic
);
-- One seek finds an item's rows of one file, or its own rows (file_id IS NULL); the item
-- alone is its prefix.
CREATE INDEX chapter_book_file ON chapter(book_item_id, file_id);
CREATE INDEX chapter_file ON chapter(file_id);

-- The book part a host assigned an audio to, and its place there (position NULL when the
-- host gave no number and the file's tags number it). A scan files the file holding the
-- audio by this, whatever its tags say, until the assignment is withdrawn, the file is
-- read as a track by force, or the book goes. One audio has one place. Keyed by the audio
-- and the item's rowid, which outlive a file row and a re-key, so a moved file, a copy, a
-- restore and a root added back find the book again. encoding 1 says the audio is another
-- encoding of the part at its place (model.AssignedPlace.Encoding), which a later assignment
-- in the same book leaves standing. left_title is set on a part that was in the trash while
-- its book took another key (assignTrashedPartsTx): the title that key was made of, folded.
-- The row speaks for a file whose tags still say it, and not for one retagged since.
CREATE TABLE assigned_part (
  essence_hash TEXT PRIMARY KEY,
  item_id      INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  position     INTEGER,
  encoding     INTEGER NOT NULL DEFAULT 0,
  left_title   TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE INDEX assigned_part_item ON assigned_part(item_id);
