-- Sparse field provenance and user locks. A row exists only when a field is
-- not plain tag-sourced: it was edited by a user, written by enrichment or
-- organize, or locked. The absence of a row means "from the tag, unlocked"
-- (the common case), so the table stays sparse. Writers (organize tag
-- write-back, enrichment) consult locked before overwriting, so curated data
-- is protected. provider is the stable provider id ("musicbrainz", "lrclib")
-- that set an enrichment value, so a consumer can attribute a field and work
-- out a metadata conflict; it is NULL for a tag or user edit, which have no
-- external provider.
--
-- source carries the scalar vocabulary on a scalar field. The artifact lock rows
-- ("art", "lyrics", "chapters") are the exception: they hold no value of their own, so
-- they carry the artifact's own source, which may be 'sidecar' or 'feed' as well. That
-- row is what FieldProvenance and ArtRoles report when the artifact was cleared and
-- locked and there is nothing else left to attribute.
--
-- lock_source and lock_provider are whose lock it is, which need not be who gave the value: a
-- person can lock what enrichment filled. Any source may hold a lock.
CREATE TABLE field_provenance (
  item_id    INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  field      TEXT    NOT NULL,        -- canonical field name (title|artist|album|...)
  source     TEXT    NOT NULL,        -- tag|user|enrichment|organize|normalize, plus the artifact values on an artifact lock row
  provider   TEXT,                    -- enrichment provider id, when source = enrichment
  locked     INTEGER NOT NULL DEFAULT 0,
  value      TEXT,                    -- the curated value, when set by a user edit
  updated_at INTEGER NOT NULL,        -- unix nanoseconds; when the value was given, which a lock leaves
  lock_source   TEXT,                 -- who locked it, NULL while unlocked
  lock_provider TEXT,                 -- enrichment provider id, when lock_source = enrichment
  PRIMARY KEY (item_id, field),
  CHECK (CASE WHEN locked = 1 THEN lock_source IS NOT NULL ELSE lock_source IS NULL AND lock_provider IS NULL END)
);
CREATE INDEX field_provenance_locked ON field_provenance(item_id) WHERE locked = 1;

-- Sparse entity-level curation and locks: the entity-scoped analogue of
-- field_provenance for the shared entities (artist, release group, album) that no
-- single item owns. A row exists only when a user set an entity field (a sort-name
-- override, an identifier) or a value otherwise needs protecting from an enrichment
-- overwrite, so the table stays sparse. entity_type selects which table entity_id
-- refers to, so there is no single FK (like art_map); a merge re-points the loser's
-- rows onto the survivor explicitly, with locked-wins. The lock is what guards the
-- unconditional entity enrich writes (release_group.type, a fetched cover) and the
-- user overrides. The name is kept distinct from the item-scoped field_provenance so
-- the two do not get confused, since they sit close together.
--
-- The scalar fields only ever name the three editable entities, but the rows are
-- polymorphic like art_map's, and the 'art' field can name any art entity type: a
-- podcast, a playlist and a genre all hold a cover a user can choose and lock, and
-- none of them is scalar-editable.
--
-- provider mirrors field_provenance.provider, and is nullable for the same reason: this
-- table keeps a sparse-row contract, so a row with no external provider stores NULL
-- rather than an empty string. art_map's is NOT NULL DEFAULT '' because it keeps no
-- such contract. Without the column an entity edit carrying a source of 'enrichment'
-- would lose the name of the service that supplied the value.
--
-- lock_source and lock_provider are field_provenance's. found is 1 on a value the enrichment
-- pass filled itself, where an edit, whoever it is attributed to, is 0: a found value gives
-- way in a merge to one somebody edited, and an artist's found id is owed to no file.
CREATE TABLE entity_curation (
  entity_type TEXT    NOT NULL,        -- artist|release_group|album, plus any art entity for 'art'
  entity_id   INTEGER NOT NULL,
  field       TEXT    NOT NULL,        -- sort|mbid|type|barcode|label|catalog_number|media|country|original_date|art
  source      TEXT    NOT NULL,        -- user|enrichment, tag on a lock with no value, plus the artifact values on the 'art' lock row
  provider    TEXT,                    -- enrichment provider id, when source = enrichment
  locked      INTEGER NOT NULL DEFAULT 0,
  value       TEXT,                    -- the curated value, when set by a user edit or found
  updated_at  INTEGER NOT NULL,        -- unix nanoseconds, as on field_provenance
  lock_source   TEXT,                  -- who locked it, NULL while unlocked
  lock_provider TEXT,                  -- enrichment provider id, when lock_source = enrichment
  found       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (entity_type, entity_id, field),
  CHECK (CASE WHEN locked = 1 THEN lock_source IS NOT NULL ELSE lock_source IS NULL AND lock_provider IS NULL END)
);
CREATE INDEX entity_curation_locked ON entity_curation(entity_type, entity_id) WHERE locked = 1;

-- Custom (non-standard) tags preserved per item: the tag frames a file carries that
-- WaxBin's typed model does not map to a column, plus user-set custom tags. key is a
-- canonical uppercase-ASCII tag key (so KEY and key dedup to one), and position
-- preserves the order of a multi-valued tag. The set is replaced wholesale on a scan
-- (per key, unless that key is locked under field_provenance 'tag.<KEY>') or by the
-- SetItemTag edit. It stays sparse: an item with no extra tags has no rows.
CREATE TABLE item_tag (
  item_id  INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  key      TEXT    NOT NULL,        -- canonical uppercase tag key (e.g. MOOD, KEY)
  value    TEXT    NOT NULL,
  position INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, key, position)
);
CREATE INDEX item_tag_item ON item_tag(item_id);
-- Serves the catalog-wide, key-driven reads: the tag.<KEY> facet's COUNT(DISTINCT
-- pi.id) grouped by value and TagKeys' COUNT(DISTINCT item_id) grouped by key. item_tag
-- is a rowid table, so a secondary index appends the hidden rowid (not the PK columns);
-- naming item_id explicitly makes both those aggregates index-only (covering) for one
-- extra INTEGER per row on a sparse table. Because it also carries value, this index
-- covers the per-item tag.<KEY> EXISTS predicate too: an equality check resolves to an
-- exact (key, value, item_id) seek and a presence check to a (key) covering seek, so no
-- tag query needs a row fetch. (The (item_id, key, position) PK still uniquely keys a
-- tag's rows for writes.)
CREATE INDEX item_tag_key ON item_tag(key, value, item_id);

-- Structured lyrics (synced + unsynced), keyed by item. WaxBin parses a
-- sibling .lrc sidecar directly (the authoritative source when present) and
-- reads embedded USLT (unsynced) and SYLT (synced) tags through WaxLabel at
-- scan time. The DB row is authoritative for reads; synced lines are stored as
-- JSON [{ms,text}] in time order. A row exists only when the file carried some
-- lyric content, so the table stays sparse.
--
-- source and provider are the art_map vocabulary, so a consumer draws one mark
-- under a cover and a lyric alike. The column used to hold three vocabularies at
-- once ('lrc' and 'embedded' from the scan, 'user' from a curation edit, and a
-- provider id such as 'lrclib' from enrichment), which left no way to tell a
-- provider id from a sidecar kind. There is no source_url: LRCLIB's /api/get is a
-- query endpoint, not a stable page to cite, so there would be nothing to record.
--
-- Times are on the file's clock, whatever trim the track has. by_name marks a provider's lines
-- found by title and artist alone, which no length ties to the file: a trim does not move them.
-- rematch marks a provider's lines matched for a length the track no longer has, which a pass
-- asks for again.
CREATE TABLE lyrics (
  item_id    INTEGER PRIMARY KEY REFERENCES playable_item(id) ON DELETE CASCADE,
  source     TEXT    NOT NULL,           -- tag (USLT/SYLT) | sidecar (.lrc) | user | enrichment
  provider   TEXT    NOT NULL DEFAULT '',-- lyrics provider id, when source = enrichment
  synced     INTEGER NOT NULL DEFAULT 0, -- 1 when timed lines are present
  unsynced   TEXT,                       -- plain unsynchronized text (USLT)
  lines      TEXT,                       -- JSON [{"ms":N,"text":"..."}], time-ordered
  by_name    INTEGER NOT NULL DEFAULT 0,
  rematch    INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
);

-- The art resolution store: a content-addressed store of source images (dedup
-- by hash, so the one album cover embedded in every track is stored once). A source is
-- kept as it arrived unless its longest side exceeded art.MaxSourceDim and a copy scaled
-- to fit was smaller, in which case the stored bytes are that copy and art_resized below
-- remembers which arriving bytes they stand for. The bytes come last, here as in the
-- thumbnail file, so a read of the columns before them stops short of the row's overflow
-- pages.
--
-- placeholder marks a picture that stands in for a cover, a download's video thumbnail:
-- it shows while nothing better does and never counts as the cover for a fill. It is read
-- in the track slot alone (a track's or a book's own front), so the same bytes held as an
-- album's or a group's own cover are a cover there. 1 is marked, 0 unmarked by hand, which
-- an import marking the picture again leaves alone, and NULL nobody decided. The partial
-- index answers the walk's probe of a member's picture without reading the row.
CREATE TABLE art_source (
  hash        TEXT    PRIMARY KEY,         -- content hash of the stored bytes
  format      TEXT    NOT NULL,            -- jpeg|png|webp|gif|...
  width       INTEGER NOT NULL DEFAULT 0,
  height      INTEGER NOT NULL DEFAULT 0,
  size        INTEGER NOT NULL,            -- byte length of data
  created_at  INTEGER NOT NULL,
  placeholder INTEGER,
  data        BLOB    NOT NULL
);
CREATE INDEX art_source_placeholder ON art_source(hash) WHERE placeholder = 1;

-- The pictures the bound examined: the hash of the bytes as they arrived, against the
-- source they are stored as. An ingest looks an oversized picture up here before it
-- decodes anything, so the cover embedded in each of an album's tracks is scaled once
-- and a rescan of a changed file costs no decode. An oversized picture kept as it
-- arrived maps to itself, so it is not decoded again either. A source within the bound
-- has no row, since its stored bytes are the arriving ones. Rows go with their source.
CREATE TABLE art_resized (
  from_hash TEXT PRIMARY KEY,                                           -- hash of the arriving bytes
  hash      TEXT NOT NULL REFERENCES art_source(hash) ON DELETE CASCADE -- the stored source
);
CREATE INDEX art_resized_hash ON art_resized(hash);

-- Polymorphic entity art map: entity_type selects which table entity_id refers
-- to, so there is no single FK to enforce. An entity holds at most one image
-- per role (the primary key), so a slot is replaced by delete-then-insert and
-- a lookup needs no ordering. Only the front role participates in the
-- resolver's fallback chain (track -> album -> release_group -> artist ->
-- genre); the other roles resolve at their own level, as does every role on a
-- playlist (a playlist has no ancestry to inherit from). Orphan rows left by an
-- entity deletion are cleaned by the art GC, which then drops the
-- now-unreferenced source images and their thumbnails.
--
-- The provenance columns live here rather than on art_source because that store is
-- content-addressed: one JPEG both scraped from the Cover Art Archive and embedded in
-- a file is a single row, backing a tag cover on one album and a fetched cover on
-- another, and only the mapping knows which. provider is NOT NULL DEFAULT '' where
-- field_provenance.provider is nullable because this table keeps no sparse-row
-- contract. A sidecar cover's on-disk path is not recorded in source_url; it is the
-- AuxCover observation in file_aux_state.
--
-- source_hash is always derivable: the store fills a missing content address (and a
-- missing format or dimensions) from the image bytes rather than dropping the write, so
-- a producer that hands over bytes alone still gets its cover stored. Do not reinstate a
-- guard that discards such an image; it discarded them silently.
CREATE TABLE art_map (
  entity_type TEXT    NOT NULL,                     -- track|album|release_group|artist|genre|episode|podcast|playlist
  entity_id   INTEGER NOT NULL,
  source_hash TEXT    NOT NULL REFERENCES art_source(hash) ON DELETE CASCADE,
  role        TEXT    NOT NULL DEFAULT 'front',     -- front|back|disc|booklet|background
  source      TEXT    NOT NULL,                     -- tag|sidecar|user|enrichment|feed|generated
  provider    TEXT    NOT NULL DEFAULT '',          -- metadata provider id, when source = enrichment
  source_url  TEXT    NOT NULL DEFAULT '',          -- fetch URL, for an enrichment or feed cover
  updated_at  INTEGER NOT NULL,                     -- unix nanoseconds
  PRIMARY KEY (entity_type, entity_id, role)
);
-- Named for the column it indexes, so it is not read as an index on source.
CREATE INDEX art_map_source_hash ON art_map(source_hash);

-- The file in an artist's folder that gave the artist the picture in one role, as the last
-- scan saw it, so a rescan reads it again only when it changed and takes the picture back
-- when the file goes. It says something only while the role still holds that picture (an
-- art_map row of source sidecar on the same hash). rel_path is relative to the library's
-- root, so a relocated library needs nothing.
CREATE TABLE artist_folder_art (
  artist_id  INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  role       TEXT    NOT NULL,                      -- front|background
  library_id INTEGER NOT NULL REFERENCES library(id) ON DELETE CASCADE,
  rel_path   BLOB    NOT NULL,
  size       INTEGER NOT NULL,
  mtime_ns   INTEGER NOT NULL,
  hash       TEXT    NOT NULL,                      -- of the picture as stored
  PRIMARY KEY (artist_id, role)
);
CREATE INDEX artist_folder_art_path ON artist_folder_art(library_id, rel_path);

-- The thumbnails generated from these sources live in a file of their own beside the
-- catalog (store/sqlite/thumbdb.go), so a backup or a vacuum of the catalog never copies
-- them.
