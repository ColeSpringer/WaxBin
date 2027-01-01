-- Artist entity. Artists are resolved by normalized match_key unless stronger
-- external identifiers are available. Audiobook credits (author, narrator)
-- point at the same rows through item_contributor.
--
-- mbid is deliberately bare, so two rows may share one id. resolveArtist writes it
-- straight into the INSERT for a new artist, which is how a collision actually
-- arises: a second spelling of one artist mints a row carrying an mbid an existing
-- row already holds. Topping up an existing row goes through fillEntityFieldTx
-- instead, which only fills an empty column, so it cannot see the collision either.
-- Only entityedit.go rejects a duplicate, because relation resolution reads one
-- artist by mbid. Tolerated rather than guarded: that is what audit's
-- duplicate_artist reports and what merge collapses.
CREATE TABLE artist (
  id        INTEGER PRIMARY KEY,
  pid       TEXT    NOT NULL UNIQUE,
  name      TEXT    NOT NULL,            -- canonical display casing
  name_sort TEXT    NOT NULL DEFAULT '', -- derived from the sort spellings its credits state, '' when none
  sort_key  TEXT    NOT NULL,            -- WaxBin-generated, BINARY-sortable
  name_key  TEXT    NOT NULL DEFAULT '', -- the name alone folded (model.SortKey), what a lookup by name compares
  match_key TEXT    NOT NULL UNIQUE,     -- normalized dedup key
  mbid      TEXT,                        -- not unique, not indexed; see above
  -- 'made' on one an item or credit edit made, for a name no file had, and 'left' on one of a file's
  -- that such an edit took every item from, until it has some again.
  edited    TEXT    NOT NULL DEFAULT '' CHECK (edited IN ('', 'made', 'left'))
);
CREATE INDEX artist_edited_left ON artist(id) WHERE edited = 'left';
CREATE INDEX artist_sort ON artist(sort_key);
CREATE INDEX artist_name_key ON artist(name_key);
-- Search finds an artist by its match key with the spaces dropped, so "jayz" is Jay-Z.
CREATE INDEX artist_joined_key ON artist(replace(match_key, ' ', ''));

-- Alternate names for an artist (is_primary marks the canonical display name). source is
-- 'enrichment' for a name the identity lookup wrote, which goes when the artist's id
-- moves, '' for a spelling a merge or a rename kept, and 'carried' for one of those that
-- no longer says who the artist is, an edit having credited all its items to another name.
CREATE TABLE artist_alias (
  id         INTEGER PRIMARY KEY,
  artist_id  INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  name       TEXT    NOT NULL,
  sort_key   TEXT    NOT NULL,
  is_primary INTEGER NOT NULL DEFAULT 0,
  source     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX artist_alias_artist ON artist_alias(artist_id);
CREATE UNIQUE INDEX artist_alias_unique ON artist_alias(artist_id, name);

-- Who an artist was under a name an edit credited all its items away from, which renames the
-- row: the MusicBrainz id it had, that id's entity_curation row (a JSON object of its columns,
-- '' for none), the names folded into it (a JSON object, name by key) and the spellings kept on
-- it (a JSON array). Its items credited back to that name make it that artist again. stand_in is the
-- artist made for the name when the first of them was.
CREATE TABLE artist_left (
  artist_id INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  key       TEXT    NOT NULL,
  mbid      TEXT    NOT NULL,
  curation  TEXT    NOT NULL,
  folds     TEXT    NOT NULL,
  spellings TEXT    NOT NULL,
  stand_in  INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  PRIMARY KEY (artist_id, key)
);
CREATE INDEX artist_left_stand_in ON artist_left(stand_in);

-- Directed artist relations (member_of | aka | similar), filled by enrichment.
CREATE TABLE artist_relation (
  src_id INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  dst_id INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  kind   TEXT    NOT NULL,
  PRIMARY KEY (src_id, dst_id, kind)
);
-- src_id cascades ride the primary key; dst_id needs its own index so orphan
-- GC and merges, which delete artists in batches, do not rescan the relation
-- table once per swept artist.
CREATE INDEX artist_relation_dst ON artist_relation(dst_id);

-- The "album" abstraction for browse: groups the editions/releases of one work.
CREATE TABLE release_group (
  id                INTEGER PRIMARY KEY,
  pid               TEXT    NOT NULL UNIQUE,
  title             TEXT    NOT NULL,
  title_sort        TEXT    NOT NULL DEFAULT '',  -- derived from its albums' members' spellings, '' when none
  sort_key          TEXT    NOT NULL,
  primary_artist_id INTEGER REFERENCES artist(id) ON DELETE SET NULL,
  mbid              TEXT,
  type              TEXT,                 -- album|ep|single|compilation|audiobook
  original_date     TEXT,                 -- when the work first came out: a year, a month or a day
  match_key         TEXT    NOT NULL UNIQUE,
  edited            TEXT    NOT NULL DEFAULT '' CHECK (edited IN ('', 'made', 'left'))  -- as artist.edited
);
CREATE INDEX release_group_edited_left ON release_group(id) WHERE edited = 'left';
CREATE INDEX release_group_sort   ON release_group(sort_key);
CREATE INDEX release_group_artist ON release_group(primary_artist_id);
-- The keys an edit of all its albums has taken a release group from, each with the group made for it since,
-- as artist_left has them.
CREATE TABLE release_group_left (
  release_group_id INTEGER NOT NULL REFERENCES release_group(id) ON DELETE CASCADE,
  key              TEXT    NOT NULL,
  stand_in         INTEGER REFERENCES release_group(id) ON DELETE SET NULL,
  PRIMARY KEY (release_group_id, key)
) WITHOUT ROWID;
CREATE INDEX release_group_left_stand_in ON release_group_left(stand_in);
-- The mbid column is the secondary identity index: resolveReleaseGroup consults it when
-- an mbid: match_key misses, and the enrichment setter probes it before claiming an id.
-- Both were full table scans without this. Not unique, because uniqueness would only turn
-- the duplicate insert it exists to prevent into a failed scan; audit's
-- duplicate_release_group reports the pair and merge collapses it. artist(mbid) gets no
-- index for the reason at the top of this file: duplicates there are tolerated by design,
-- so nothing probes the column on a hot path.
--
-- The partial predicate is IS NOT NULL and nothing more. Adding "AND mbid <> ''" would
-- read as tighter but makes the index unusable: SQLite only takes a partial index when
-- the query's WHERE clause implies the index's, and while "mbid = ?" implies IS NOT NULL
-- it cannot imply <> '' (the bound value could be empty), so every probe would go back to
-- the full scan this exists to remove. Empty never reaches the column anyway; both
-- writers pass the value through nullStr.
CREATE INDEX release_group_mbid ON release_group(mbid) WHERE mbid IS NOT NULL;

-- A specific release/edition under a release_group.
CREATE TABLE album (
  id               INTEGER PRIMARY KEY,
  pid              TEXT    NOT NULL UNIQUE,
  release_group_id INTEGER REFERENCES release_group(id) ON DELETE SET NULL,
  title            TEXT    NOT NULL,
  title_sort       TEXT    NOT NULL DEFAULT '',  -- derived from the album sort spellings its members state, '' when none
  sort_key         TEXT    NOT NULL,
  title_key        TEXT    NOT NULL DEFAULT '',  -- the title alone folded (model.SortKey), what a lookup by title compares
  title_joined_key TEXT    NOT NULL DEFAULT '',  -- the title's match key with the spaces dropped, as artist_joined_key reads a name
  year             INTEGER,
  disc_total       INTEGER,
  mbid             TEXT,
  -- The year above and these five are kept from what the album's tracks state and its
  -- curation rows say (derivedvalues.go).
  barcode          TEXT,                 -- release barcode (UPC/EAN)
  label            TEXT,                 -- every record label, joined with "; "
  catalog_number   TEXT,                 -- every catalog number, likewise
  media            TEXT,                 -- each physical medium in disc order, e.g. "CD; DVD"
  country          TEXT,                 -- release country as tagged, e.g. "GB", "US & Europe"
  -- Who its tracks credit it to, kept with those: the album artist most of them state, '' where
  -- none does, the track whose credit names the artists, and those.
  album_artist     TEXT    NOT NULL DEFAULT '',
  credit_item_id   INTEGER REFERENCES playable_item(id) ON DELETE SET NULL,
  credit_artists   TEXT    NOT NULL DEFAULT '',  -- their ids in order, to tell when they change under one text
  match_key        TEXT    NOT NULL UNIQUE
);
CREATE INDEX album_rg   ON album(release_group_id);
CREATE INDEX album_sort ON album(sort_key);
CREATE INDEX album_title_key ON album(title_key);
CREATE INDEX album_title_joined_key ON album(title_joined_key);
-- The title and folder of a name-keyed album, the part of its key after the artist.
CREATE INDEX album_place ON album(substr(match_key, instr(match_key, char(31))));
CREATE INDEX album_credit_item ON album(credit_item_id);
-- See release_group_mbid: same role, same reason for staying non-unique and for the
-- predicate stopping at IS NOT NULL.
CREATE INDEX album_mbid ON album(mbid) WHERE mbid IS NOT NULL;

-- The songs that went from one album to another, less those that went the other way since,
-- and the same between release groups. A scan that empties one into the other reads the
-- count to tell which of the two is the one the songs were on (destinationStandsTx).
CREATE TABLE album_refiled (
  prior_id INTEGER NOT NULL REFERENCES album(id) ON DELETE CASCADE,
  dest_id  INTEGER NOT NULL REFERENCES album(id) ON DELETE CASCADE,
  songs    INTEGER NOT NULL,
  PRIMARY KEY (prior_id, dest_id)
) WITHOUT ROWID;
CREATE INDEX album_refiled_dest ON album_refiled(dest_id);
CREATE TABLE release_group_refiled (
  prior_id INTEGER NOT NULL REFERENCES release_group(id) ON DELETE CASCADE,
  dest_id  INTEGER NOT NULL REFERENCES release_group(id) ON DELETE CASCADE,
  songs    INTEGER NOT NULL,
  PRIMARY KEY (prior_id, dest_id)
) WITHOUT ROWID;
CREATE INDEX release_group_refiled_dest ON release_group_refiled(dest_id);

-- Normalized genre/mood entity. One table serves both facets, with uniqueness
-- scoped by facet and match_key rather than by display name.
CREATE TABLE genre (
  id        INTEGER PRIMARY KEY,
  pid       TEXT    NOT NULL UNIQUE,
  facet     TEXT    NOT NULL DEFAULT 'genre',  -- genre|mood
  name      TEXT    NOT NULL,                  -- canonical display, e.g. "Hip-Hop"
  match_key TEXT    NOT NULL,                  -- normalized, e.g. "hip hop"
  sort_key  TEXT    NOT NULL
);
CREATE UNIQUE INDEX genre_match ON genre(facet, match_key);
CREATE INDEX genre_sort ON genre(sort_key);

CREATE TABLE item_genre (
  item_id  INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  genre_id INTEGER NOT NULL REFERENCES genre(id) ON DELETE CASCADE,
  PRIMARY KEY (item_id, genre_id)
);
CREATE INDEX item_genre_genre ON item_genre(genre_id);

-- Role-tagged contributor relation: a person (artist entity) credited on an
-- item with a role, shared by music and audiobooks; position preserves credit
-- order. A scan writes a track's from its tags, but for its composers, which it keeps as
-- text (track_composer), so a row in that role is one somebody set. instruments is what a
-- performer played or sang on it ("guitar, lead vocals"), '' where the credit does not say.
CREATE TABLE item_contributor (
  item_id   INTEGER NOT NULL REFERENCES playable_item(id) ON DELETE CASCADE,
  artist_id INTEGER NOT NULL REFERENCES artist(id) ON DELETE CASCADE,
  role      TEXT    NOT NULL,                     -- music: artist|composer|producer|...; books: author|narrator|translator|editor
  position  INTEGER NOT NULL DEFAULT 0,
  instruments TEXT  NOT NULL DEFAULT '',
  PRIMARY KEY (item_id, role, artist_id)
);
-- With the role, since a singer who writes and produces their own songs has several rows on each.
CREATE INDEX item_contributor_artist ON item_contributor(artist_id, role);

-- The keys merges retired, each naming the entity it folded into, so a scan of a file
-- still carrying a merged spelling resolves to the survivor rather than minting the loser
-- again. key is what the resolver of entity_type looks up: the match key, and for a genre
-- its facet before it ("genre:hip hop"). The target is a pid rather than a row id, since
-- entity rowids are reused and a fold must never reach a stranger; every delete of an
-- entity takes its folds with it, and a merge carries the loser's onto the survivor.
-- name, folder and library_id are the spelling the folded key was read from, for a person
-- to recognize: the name, and for an album the folder and library it was found in. named says
-- that nobody asked for the fold: it keeps a song of the album there by the names or the id the
-- song has, and goes once none of the album has them.
CREATE TABLE entity_fold (
  entity_type TEXT    NOT NULL,
  key         TEXT    NOT NULL,
  entity_pid  TEXT    NOT NULL,
  created_at  INTEGER NOT NULL,
  name        TEXT    NOT NULL DEFAULT '',
  folder      BLOB,
  library_id  INTEGER REFERENCES library(id) ON DELETE SET NULL,
  named       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (entity_type, key)
);
CREATE INDEX entity_fold_entity ON entity_fold(entity_type, entity_pid);
