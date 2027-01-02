-- Single delta vocabulary. Consumers tail this to keep caches current.
CREATE TABLE change_log (
  seq         INTEGER PRIMARY KEY AUTOINCREMENT,
  ts          INTEGER NOT NULL,         -- unix nanoseconds
  entity_type TEXT    NOT NULL,
  entity_pid  TEXT    NOT NULL,
  op          TEXT    NOT NULL,         -- create|update|delete
  -- The library an item or file sits in as the row's transaction leaves it (an item's
  -- primary file's), '' for a fileless item, a delete and every other entity. A pid rather
  -- than a reference, so a library removed later leaves the history as it was.
  library_pid TEXT    NOT NULL DEFAULT '',
  -- On a delete whose row went into another of its type (a merge's loser, an item another
  -- took in or whose pid another row carries on under), that row's pid; '' on every other row.
  merged_into TEXT    NOT NULL DEFAULT ''
);

-- Mutating background work.
CREATE TABLE job (
  id           INTEGER PRIMARY KEY,
  pid          TEXT    NOT NULL UNIQUE,
  kind         TEXT    NOT NULL,
  scope        TEXT    NOT NULL,
  state        TEXT    NOT NULL,        -- running|done|failed|crashed|canceled
  owner        TEXT    NOT NULL,
  progress     REAL    NOT NULL DEFAULT 0,
  message      TEXT    NOT NULL DEFAULT '',
  error        TEXT    NOT NULL DEFAULT '',
  error_code   TEXT    NOT NULL DEFAULT '',  -- the failing error's waxerr code and reason, '' when none
  error_reason TEXT    NOT NULL DEFAULT '',
  params       TEXT    NOT NULL DEFAULT '',  -- JSON of what a job was asked to do, written when it starts
  result       TEXT    NOT NULL DEFAULT '',  -- JSON result summary of a completed job, for a tailer
  target_type  TEXT    NOT NULL DEFAULT '',  -- what a targeted job ran on (model.Job.TargetType), '' for a whole-catalog pass
  target_pid   TEXT    NOT NULL DEFAULT '',
  started_at   INTEGER NOT NULL,
  heartbeat_at INTEGER NOT NULL,
  finished_at  INTEGER
);
CREATE INDEX job_state ON job(state);

-- Scoped advisory leases: at most one mutating job per scope. holder names the one
-- acquisition (a job's pid, or an id a lease-only verb mints), so a release lets go of
-- its own lease and never one taken since.
CREATE TABLE lease (
  scope  TEXT PRIMARY KEY,
  holder TEXT NOT NULL
);

-- Organize move audit/recovery trail. A file row is an audio file's move; a companion
-- row is a folder companion (a cover, a booklet) the job carried after its moves, moved
-- or copied from src to dst, or a copy at dst of the one at src that an undo removed.
-- Companion rows name no file and are written committed.
CREATE TABLE organize_journal (
  id         INTEGER PRIMARY KEY,
  pid        TEXT    NOT NULL UNIQUE,
  job_pid    TEXT    NOT NULL,
  file_id    INTEGER REFERENCES file(id) ON DELETE SET NULL,
  src        BLOB    NOT NULL,
  dst        BLOB    NOT NULL,
  state      TEXT    NOT NULL,          -- planned|committed|rolled_back
  kind       TEXT    NOT NULL DEFAULT 'file', -- file|companion|companion_copy|companion_drop
  created_at INTEGER NOT NULL
);
CREATE INDEX organize_journal_job  ON organize_journal(job_pid);
-- The SET NULL above is checked on every file delete; the journal grows with
-- every organize move, so without this index each pruned/trashed file row
-- rescans the whole journal.
CREATE INDEX organize_journal_file ON organize_journal(file_id);

-- Safe deletion with a same-volume trash and undo journal. A trashed file is
-- moved to a per-library trash directory and recorded here; the logical item
-- is preserved (archived when it loses its last file). Restore moves the file
-- back and re-scans it. Pruning/permanent deletion bypasses the trash to
-- reclaim space and records no row. A NULL restored_at means still in the
-- trash.
CREATE TABLE trash (
  id            INTEGER PRIMARY KEY,
  pid           TEXT    NOT NULL UNIQUE,
  library_id    INTEGER REFERENCES library(id) ON DELETE CASCADE,
  item_pid      TEXT    NOT NULL DEFAULT '',  -- the item the file backed (for reporting)
  item_kind     TEXT    NOT NULL DEFAULT '',  -- that item's kind then, which a pid handed on may not keep
  orig_path     BLOB    NOT NULL,             -- where the file was, raw bytes
  orig_display  TEXT    NOT NULL,
  trash_path    BLOB    NOT NULL,             -- where it now lives, raw bytes
  trash_display TEXT    NOT NULL,
  essence_hash  TEXT,                         -- the file's audio, to know it again elsewhere
  reason        TEXT    NOT NULL DEFAULT 'user', -- 'user', or the reason the delete's caller gave
  size          INTEGER NOT NULL DEFAULT 0,
  trashed_at    INTEGER NOT NULL,             -- unix nanoseconds
  imported_at   INTEGER NOT NULL DEFAULT 0,   -- file.imported_at, which the file has again once it is put back
  restored_at   INTEGER                       -- NULL = still in trash
);
CREATE INDEX trash_active ON trash(restored_at);
-- A scan reading a file no row holds looks here for the item it backed before the trash
-- took it (FileStanding), by the path it left or its audio, so a file put back by hand
-- keeps its item's kind lock.
CREATE INDEX trash_orig    ON trash(orig_path) WHERE restored_at IS NULL;
CREATE INDEX trash_essence ON trash(essence_hash) WHERE restored_at IS NULL;

-- Every item a trashed file backed: one for a track or a book part, each track of a rip
-- carved into virtual tracks. trash.item_pid is the one the journal reports; whether an
-- item is restorable, and which items a purge announces, read these. The frames are the
-- window the file's edge gave the item, as item_file holds them: a NULL start for a
-- whole-file edge, a NULL end for a window running to the file's end.
CREATE TABLE trash_item (
  trash_id     INTEGER NOT NULL REFERENCES trash(id) ON DELETE CASCADE,
  item_pid     TEXT    NOT NULL,
  start_frames INTEGER,
  end_frames   INTEGER,
  PRIMARY KEY (trash_id, item_pid)
) WITHOUT ROWID;
CREATE INDEX trash_item_pid ON trash_item(item_pid);

-- The item each audio backed when its file last left the catalog: deleted, taken back or gone
-- with its library. An item is found by its key, which a recording id in the tags changes, so a
-- file of the audio brought in again under other tags finds an archived item here
-- (archivedItemTx), and a scan reading one no row holds looks here after the trash
-- (FileStanding), so it keeps that item's kind lock. path and staged_name are the file's, for
-- one that comes back where it was. taken_back marks one its host took out of the library as
-- never imported, which stands for its item no more. A file of the audio cataloged again drops
-- the row.
CREATE TABLE removed_file (
  essence_hash TEXT    PRIMARY KEY,
  item_id      INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  item_kind    TEXT    NOT NULL,
  path         BLOB    NOT NULL,
  staged_name  TEXT    NOT NULL DEFAULT '',
  taken_back   INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX removed_file_item ON removed_file(item_id);

-- The rows of file_release_value naming a release that a file had when its row went (a trash,
-- a removed library), by its audio, so a file that comes back is known by what was written in
-- it. A file of the audio cataloged again takes them.
CREATE TABLE gone_release_value (
  essence_hash TEXT    NOT NULL,
  field        TEXT    NOT NULL,
  value        TEXT    NOT NULL,
  release_mbid TEXT    NOT NULL,
  item_id      INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  PRIMARY KEY (essence_hash, field)
) WITHOUT ROWID;
CREATE INDEX gone_release_value_item ON gone_release_value(item_id);

-- A file's move, copy or removal written before the disk changes, holding what it takes to
-- finish it, so an open after a crash can finish it or drop it. The store settles a trash
-- move, a take-back and a delete; finishing an import means cataloging its file, which the
-- facade does. An import's rows go as its batch ends, but for one a crash cut off
-- (import_batch.state crashed), which keeps those of the files it cataloged: nobody was handed
-- its report.
CREATE TABLE file_pending (
  pid           TEXT    PRIMARY KEY,          -- a trash move's is the trash row's once it lands
  kind          TEXT    NOT NULL,             -- model.PendingKind: trash|take-back|delete|import
  file_id       INTEGER REFERENCES file(id) ON DELETE SET NULL,  -- NULL for an import, whose file has no row yet
  item_pid      TEXT    NOT NULL DEFAULT '',
  item_kind     TEXT    NOT NULL DEFAULT '',
  library_id    INTEGER NOT NULL REFERENCES library(id) ON DELETE CASCADE,
  orig_path     BLOB    NOT NULL,             -- where the file is, for an import where it was staged
  orig_display  TEXT    NOT NULL,
  dst_path      BLOB    NOT NULL,             -- where it goes, empty for a delete
  dst_display   TEXT    NOT NULL,
  essence_hash  TEXT    NOT NULL DEFAULT '',
  size          INTEGER NOT NULL DEFAULT 0,
  reason        TEXT    NOT NULL DEFAULT '',  -- a trash row's reason, else what the item is archived as
  job_pid       TEXT,
  batch_id      INTEGER REFERENCES import_batch(id) ON DELETE CASCADE,  -- an import's
  detail        TEXT    NOT NULL DEFAULT '',  -- an import's JSON of how its file is cataloged
  done          INTEGER NOT NULL DEFAULT 0,   -- an import whose file is cataloged
  outcome       TEXT    NOT NULL DEFAULT '',  -- and then its JSON of what that did
  created_at    INTEGER NOT NULL
);
CREATE INDEX file_pending_batch ON file_pending(batch_id) WHERE batch_id IS NOT NULL;
-- The items a pending trash move's file backed when it was planned, each with its window as
-- trash_item holds it, which the trash_item rows take from a recovery that finds the file
-- row gone.
CREATE TABLE file_pending_item (
  pending_pid  TEXT NOT NULL REFERENCES file_pending(pid) ON DELETE CASCADE,
  item_pid     TEXT NOT NULL,
  start_frames INTEGER,
  end_frames   INTEGER,
  PRIMARY KEY (pending_pid, item_pid)
) WITHOUT ROWID;

-- Staging/inbox import batches. Each import of a staging folder into a managed
-- library is recorded with its source attribution and a tally of imported/
-- duplicate/quarantined/errored files, so an import is auditable and
-- reviewable after the fact.
CREATE TABLE import_batch (
  id          INTEGER PRIMARY KEY,
  pid         TEXT    NOT NULL UNIQUE,
  source      TEXT    NOT NULL,                 -- staging folder / attribution
  library_id  INTEGER REFERENCES library(id) ON DELETE SET NULL,
  state       TEXT    NOT NULL,                 -- running|done|failed, or crashed: cut off, and finished by a later open
  imported    INTEGER NOT NULL DEFAULT 0,
  duplicates  INTEGER NOT NULL DEFAULT 0,
  quarantined INTEGER NOT NULL DEFAULT 0,
  errored     INTEGER NOT NULL DEFAULT 0,
  bytes       INTEGER NOT NULL DEFAULT 0,       -- bytes brought in
  started_at  INTEGER NOT NULL,                 -- unix nanoseconds, ahead of every row the import writes
  finished_at INTEGER
);
CREATE INDEX import_batch_started ON import_batch(started_at);

-- Provider credentials and other named secrets. Values are stored plaintext;
-- they are never logged or written to a logical export. A full DB backup is a
-- byte copy and therefore includes this table, so backup exposes a redaction
-- option for copies that leave the host.
CREATE TABLE secret (
  key        TEXT    PRIMARY KEY,
  value      TEXT    NOT NULL,
  updated_at INTEGER NOT NULL  -- unix nanoseconds
);

-- Orphan-entity GC grace tracking: when an entity (artist/release_group/album/
-- genre/series) was first observed childless, so the manual GC only sweeps an
-- entity that has stayed orphaned past a grace window (a two-run / time-based
-- confirmation). This is the safety backstop to the scanner's survival gate: a
-- transient reconciliation blip cannot immediately destroy MusicBrainz
-- enrichment or operator merges.
CREATE TABLE orphan_candidate (
  entity_type TEXT    NOT NULL,          -- artist | release_group | album | genre | series
  entity_id   INTEGER NOT NULL,
  first_seen  INTEGER NOT NULL,          -- unix ns first observed orphaned
  PRIMARY KEY (entity_type, entity_id)
);

-- Persisted per-file diagnostics. origin is the writer that produced the row
-- (scan | organize | replaygain), not the phase it happened in. It is part of
-- the primary key, so each writer replaces only its own rows, and cross-writer
-- isolation is a property of the schema rather than of a delete predicate.
CREATE TABLE file_diagnostic (
  file_id  INTEGER NOT NULL REFERENCES file(id) ON DELETE CASCADE,
  origin   TEXT    NOT NULL,            -- the writer: model.DiagnosticOrigin
  code     TEXT    NOT NULL,
  severity TEXT    NOT NULL,            -- info | warn | error
  tag_key  TEXT    NOT NULL DEFAULT '',
  detail   TEXT    NOT NULL DEFAULT '',
  seen_at  INTEGER NOT NULL,
  -- The essence an analyze verdict describes, NULL for every other writer. A read hides
  -- the row once the file's essence has moved on, as it hides stale loudness and peaks.
  essence  TEXT,
  -- Who set the value an owed tag write carries (an attribution's source and provider).
  source   TEXT    NOT NULL DEFAULT '',
  provider TEXT    NOT NULL DEFAULT '',
  -- What paying an owed id or value takes off the file's tag: what the catalog gave up,
  -- one per line, or '*' for every value. Empty on every other row.
  strip    TEXT    NOT NULL DEFAULT '',
  -- 1 where paying an owed row writes the catalog's value, 0 where it only takes off.
  writes   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (file_id, origin, code, tag_key)
);
CREATE INDEX file_diagnostic_code ON file_diagnostic(code);
