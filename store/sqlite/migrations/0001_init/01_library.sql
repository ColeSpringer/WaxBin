-- WaxBin catalog schema, the v1 baseline (migration 0001_init).
-- Every file in this directory belongs to one migration applied in a single
-- transaction, in filename order: the numeric prefix puts FK targets ahead of
-- their referrers and carries no version meaning. Post-1.0 schema changes land
-- as new NNNN_*.sql migrations.
-- Until then it is edited in place, and a catalog created from an earlier version
-- of it is refused at open rather than migrated (the store fingerprints this
-- baseline and stamps it into the catalog), so a schema change costs a rebuild.

-- Registered library roots. A file belongs to exactly one library; roots are
-- validated non-overlapping at config time. media is what a managed root
-- holds, so organize/import can route an item to the type-matching library by
-- its kind ('mixed' keeps the content-classified single-tree behavior).
CREATE TABLE library (
  id           INTEGER PRIMARY KEY,
  pid          TEXT    NOT NULL UNIQUE,
  root         BLOB    NOT NULL UNIQUE,  -- raw OS path bytes
  display_root TEXT    NOT NULL,
  mode         TEXT    NOT NULL,         -- managed | in-place
  media        TEXT    NOT NULL DEFAULT 'mixed',  -- music|audiobook|podcast|mixed
  profile      TEXT    NOT NULL DEFAULT 'waxbin-native',
  read_only    INTEGER NOT NULL DEFAULT 0,  -- 1 keeps every on-disk write out of this root
  folder_fallback INTEGER NOT NULL DEFAULT 0, -- 1 names an untagged track's artist and album from its folders
  created_at   INTEGER NOT NULL          -- unix nanoseconds
);

-- Files on disk: audio + sidecars. Paths are BLOBs (non-UTF8 safe) with a
-- display string alongside. analyzed_essence/analysis_version stamp what the
-- analyze pass last measured, so derived data from superseded audio reads as
-- absent. measured_essence records the essence whose loudness/peaks measurement
-- ran to completion, which is what tells a legitimately silent file (measured,
-- nothing to store) apart from one whose measure failed and should be retried.
-- diag_version is the rule-set version this file's diagnostics were
-- last derived under (0 = never derived; only a full-path scan stamps it), so
-- the audit reports coverage rather than letting an absence of rows read as a
-- clean library.
CREATE TABLE file (
  id           INTEGER PRIMARY KEY,
  pid          TEXT    NOT NULL UNIQUE,
  library_id   INTEGER NOT NULL REFERENCES library(id) ON DELETE CASCADE,
  path         BLOB    NOT NULL UNIQUE,
  display_path TEXT    NOT NULL,
  -- The last segment of display_path after either separator, for a lookup by file name.
  name         TEXT    GENERATED ALWAYS AS (substr(display_path,
                 length(rtrim(display_path, replace(replace(display_path, '/', ''), '\', ''))) + 1)) VIRTUAL,
  rel_path     BLOB    NOT NULL,
  kind         TEXT    NOT NULL,         -- audio|image|lyrics|transcript|cue|chapters|peaks|nfo|foreign
  size         INTEGER NOT NULL,
  mtime_ns     INTEGER NOT NULL,
  -- 1 while the catalog owes the file a full read whatever its size and mtime say: it took
  -- another file's place on its item, waits to be read after its item's primary, or may state
  -- another cover since a mark on the picture in its tags. The next read clears it.
  reread       INTEGER NOT NULL DEFAULT 0,
  content_hash TEXT    NOT NULL,
  essence_hash TEXT,
  analyzed_essence TEXT,
  analysis_version INTEGER,
  measured_essence TEXT,
  diag_version INTEGER NOT NULL DEFAULT 0,
  -- The newest enrichment value of its item (a field_provenance updated_at) the
  -- enrichment tag write-back has settled for this file, by landing it or by recording
  -- why it cannot land. A newer value is owed a write. Its album's are settled one by
  -- one (file_release_value).
  enrich_settled_at INTEGER NOT NULL DEFAULT 0,
  -- The same for the album id and the release-group id enrichment matched, one stamp
  -- each, because each is held from every member file while one of them cannot take it:
  -- a write of the file's fields or of the other id would otherwise settle past it.
  enrich_album_id_settled_at INTEGER NOT NULL DEFAULT 0,
  enrich_group_id_settled_at INTEGER NOT NULL DEFAULT 0,
  -- The content_hash the file had when the tag writer refused it in its current form (a
  -- format it reads and never writes, such as WMA, or a fragmented MP4) or could not store
  -- an id in it, NULL for none. While the bytes are the same it holds its album's and
  -- release group's ids from every member, which a member that cannot carry them may not
  -- have alone; other bytes lift it, whatever their file times.
  tag_write_refused_hash TEXT,
  -- The front cover the file states, as its last read or a write of its picture found
  -- it: the hash the catalog stores that picture under (an art_source row, kept while a
  -- file states it), '' for none, NULL while unknown. front_source says where a stated
  -- picture is, 'tag' or 'sidecar'. An item's cover from disk is the one its files
  -- state, the primary first. front_stand_in is a placeholder in the file's tags it
  -- passed over for the cover beside it ('' none), kept so the mark outlives the pass
  -- and an unmark can state the picture again.
  front_hash     TEXT,
  front_source   TEXT,
  front_stand_in TEXT NOT NULL DEFAULT '',
  -- The name an import took the file from, below the folder it was staged in, '' for a file
  -- under a name of its own. What a track's tags do not state is read off it, since the name
  -- the import gave says what the file was laid out by. A file found under another name by a
  -- scan loses it.
  staged_name    TEXT NOT NULL DEFAULT '',
  -- The MusicBrainz release and release group the file's tags name, as its last read or a
  -- write of them found it, lower case and '' for none. They say which album a track is on
  -- whatever its artist or its folder, until an edit gives it an album of another title.
  release_mbid       TEXT NOT NULL DEFAULT '',
  release_group_mbid TEXT NOT NULL DEFAULT '',
  -- The MusicBrainz ids a track's file lists beside its artist and its album artist credit,
  -- found and spelled the same way, one a line in the credits' order.
  artist_mbids       TEXT NOT NULL DEFAULT '',
  album_artist_mbids TEXT NOT NULL DEFAULT '',
  -- The release date the file's tags give, or the sheet of a rip, found the same way: a year,
  -- a month or a day, '' for none.
  release_date       TEXT NOT NULL DEFAULT '',
  -- What release_date was before a tag write of ours put another there, NULL where none did.
  -- An edit that gives the item its primary file's own date or year back gives each of its files
  -- its own. A clear drops it, as does a read that finds the file changed, whose own tags are
  -- the word on it then.
  release_date_was   TEXT,
  container    TEXT,
  codec        TEXT,
  duration_ms  INTEGER,
  bitrate      INTEGER,
  sample_rate  INTEGER,
  channels     INTEGER,
  bit_depth    INTEGER,
  scan_state   TEXT    NOT NULL,
  first_seen   INTEGER NOT NULL,
  -- When the import that brought the file in began (import_batch.started_at), 0 for none. A
  -- take-back forgets what an item was given since this, and not since first_seen: an import can
  -- take over the row of a gone file, first seen years ago. The files of one import share it, so
  -- that one deleted before the rest is taken back leaves nothing of it behind. A file taken back
  -- hands its time on to the files its item keeps where theirs is later, to one no import brought
  -- as well.
  imported_at  INTEGER NOT NULL DEFAULT 0,
  last_seen    INTEGER NOT NULL
);
CREATE INDEX file_library ON file(library_id);
-- The library rides the essence so a lookup scoped to one library seeks both.
CREATE INDEX file_essence ON file(essence_hash, library_id);
CREATE INDEX file_content ON file(content_hash);
-- A playlist line naming a file only, and an import's case-folded collision check.
CREATE INDEX file_name_nocase ON file(name COLLATE NOCASE);
CREATE INDEX file_display_nocase ON file(display_path COLLATE NOCASE);
-- FilesNeedingAnalysis filters to audio files and pages by (rel_path, id); this
-- partial index lets the planner seek and scan in order instead of full-scanning
-- and filesorting the whole file table on every analyze run. The index
-- implicitly carries the rowid (id), supporting the (rel_path, id) tiebreak.
CREATE INDEX file_audio_relpath ON file(rel_path) WHERE kind = 'audio';
-- The files stating one picture, or passing it over, for a placeholder mark that
-- settles their items again.
CREATE INDEX file_front_hash ON file(front_hash) WHERE front_hash <> '';
CREATE INDEX file_front_stand_in ON file(front_stand_in) WHERE front_stand_in <> '';

-- The values of its album (field album.label, album.barcode, album.catalog_number or
-- album.country) the enrichment tag write-back has settled for a file, and those of its
-- book (asin, isbn, publisher) it put there. An album's value that is not here is owed a
-- write. release_mbid is the MusicBrainz release a value came of where the write is what
-- put it in the file, which gives it up once the album or the book is another release's.
-- It is '' for a value the file had, one no release brought, and one that could not land.
CREATE TABLE file_release_value (
  file_id      INTEGER NOT NULL REFERENCES file(id) ON DELETE CASCADE,
  field        TEXT    NOT NULL,
  value        TEXT    NOT NULL,
  release_mbid TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (file_id, field)
) WITHOUT ROWID;

-- What a tag write took off a file beside its artist or album artist credit, the last write's
-- the newest row: the people the credit named, the MusicBrainz ids listed for them ('' for one
-- the catalog gave up since), and their names one by one (ARTISTS, ALBUMARTISTS), each a JSON
-- array. A write naming those people again puts them back. An edit that gives an artist of the
-- file's item an id leaves a row here too, until a write lists it. A read that finds the file changed
-- drops its rows, since its own tags are the word on it then.
CREATE TABLE file_credit_taken (
  id      INTEGER PRIMARY KEY,
  file_id INTEGER NOT NULL REFERENCES file(id) ON DELETE CASCADE,
  field   TEXT    NOT NULL,           -- artist | album_artist
  names   TEXT    NOT NULL,
  ids     TEXT    NOT NULL,
  each    TEXT    NOT NULL,
  UNIQUE (file_id, field, names)
);

-- Incremental-scan fast path: the on-disk state of each sidecar (a .lrc/.cue/
-- chapter file or a directory cover) beside an audio file, so a rescan can
-- os.Stat-compare it and re-parse only when it changed. size+mtime_ns are the
-- cheap comparison; hash is the content digest recorded when the sidecar was
-- last parsed; missing marks a sidecar observed before but now gone from disk.
-- This file-observation state stays out of the user-facing lyrics/art tables.
CREATE TABLE file_aux_state (
  file_id  INTEGER NOT NULL REFERENCES file(id) ON DELETE CASCADE,
  kind     TEXT    NOT NULL,          -- lrc | cover | cue | chapters
  path     BLOB    NOT NULL,
  size     INTEGER NOT NULL DEFAULT 0,
  mtime_ns INTEGER NOT NULL DEFAULT 0,
  hash     TEXT    NOT NULL DEFAULT '',
  missing  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (file_id, kind)
);
