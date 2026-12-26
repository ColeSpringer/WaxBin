# Deferred work

Open gaps and their reasons, so a decision to defer something is recorded rather
than rediscovered.

## A merged album read from its merged-in file first does not record the release its files come to name

Another program gives every file of an album one release id, as a tagger run over a
library does. An album that had another merged into it stays the one album with its pid
either way, but which file a scan reads first decides whether the album row takes the id.
Read from one of its own songs first, the songs go to a row keyed on the release and the
album follows them there once the last has gone (`reconcileAlbumRekeyTx`,
`carryAlbumTx`): it ends keyed on the release, holding it in `album.mbid`. Read from the
merged-in file first, that song stays by a fold of the new id (`staysFoldedTx`), the
album's own songs then find the album through that fold, and it keeps the key of its
names with an empty `mbid`. A scan walks folders in path order, so a merged-in folder
that sorts ahead of the album's own gets the second outcome. The album then does not read
as identified, and enrichment takes it for one to look up by its names.

One fix was built and taken out again. It had the album take the release at the read
where every file of it names that release and only a fold holds them there, by making a
row on the release key and carrying the album onto it. Both read orders then gave the
same album, but albums were left under a release group other than the one a later rescan
puts them in: two mixes of the random sequences below that were clean came to 7 and 3 of
1,000 differing. What it lacks is the group settled at that read the way it is when the
songs leave for the new row one at a time, and that has not been worked out.

## A locked album id does not hold its songs against another id written into their files

An album whose MusicBrainz id a person set through `EditEntity` holds the id locked, which
is the default. If another program later writes a different release id into its files, a
scan files the songs by the id the files name. They go to a new album keyed on that
release, and the first album keeps its row, its lock and whatever hangs on it with no
songs left. `carryAlbumTx` leaves it behind on purpose, since a locked id is the one id
that does not give way to the files (`heldIDTx`), but nothing keeps the songs on it
either. It was so before the albums of unlocked ids learned to follow their files.

A locked item field is laid over what a scan reads (`overlayStoredTrackTx`) and the file
is owed the value. The album id has no such step. Closing this means the put reading the
locked id in place of the file's where the track's album holds one
(`disownReleaseIDsTx` is the nearest piece), and the file owing the locked id
(`idsFollowTrackTx`). The lookup would run on every read of a file that names a release,
a forced rescan included, and its cost has not been measured. The random sequences cannot
vouch for it either: their last rescan ignores locks, which rightly moves the songs.

## Seven long mixes of merges, matches, renames and retags end in a catalog that a rescan changes

A small library is put through ten to fourteen random steps: edits with write-back,
merges, organizes, MusicBrainz ids set and cleared, renames, folders renamed or retagged
by hand, and another program writing release ids into files. Then one file has a comment
written by another program and is read alone, and after that every file is read again
with its entities resolved afresh. Neither read should move a song or rename an album.
Three of 3,460 sequences that include the outside tagger still do, and four of 2,130 that
do not. The harness that runs them is not in the repo, so each is written out here. Only
the last is understood beyond the step it first shows at.

Files sit in folders `f0`, `f1` and `f2` and are titled by their names. Release NN is
`6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2fNN` and its group
`6ff27a5f-5c0c-4b5f-9a5e-0f8d9f3f2eNN`; a file in `f0` or `f2` that names a release
names its group too, and one in `f1` names the release alone. The `7aa` ids are the same
with that prefix. Every edit, rename and id change is made with write-back. "By hand" is
a change on disk followed by a scan.

1. With the outside tagger. A rescan after the last step moves `f1-0` and `f1-1` to
   another album.

   ```
   f0-0 f0-1 f0-2   artist The X, album Hits, release 00
   f1-0             artist "X feat. X", album artist X, album One, release 01
   f1-1             artist X, album artist X, album One, release 01
   f2-0             artist AC/DC, album One, release 02

   merge the album of f1-1 into that of f0-1
   another program takes the ids out of f0-0, f0-1, f0-2, f1-0 and f1-1
   organize f0-2 alone
   clear the id of f1-1's album
   set the id of f0-1's release group to 7aa group 01
   rename folder f1 by hand
   clear the id of f2-0's album
   edit f0-0: album artist "Tyler, The Creator, The X"
   edit f0-0, f0-1, f0-2, f1-0 and f1-1 together: album artist X
   rename the album of f0-1 to One
   ```

2. With the outside tagger. `f2-1`, changed alone by another program afterwards, moves to
   another album. No step shows it when every file is read again after each one.

   ```
   f0-0             artist Tyler, The Creator, album artists Tyler, The Creator and X, album Two
   f1-0 f1-1        artist Tyler, The Creator, album Two, release 01
   f1-2             artist X, album Two, release 01
   f2-0 f2-1        artist Beta, album artist Beta, album Two

   merge the album of f1-2 into that of f2-1
   set the id of f2-0's release group to group 02
   set the id of f2-0's album to release 02
   rename the album of f1-1 to New
   another program gives f0-0 release 8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0003 and group 8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0e03
   another program takes the ids out of f1-0, f1-1, f1-2, f2-0 and f2-1
   another program gives f0-0 release 8bb27a5f-5c0c-4b5f-9a5e-0f8d9f3f0005 and no group
   set the id of f2-1's release group to 7aa group 01
   rename the artist Tyler, The Creator to gamma
   retag folder f0 by hand: album Hits
   clear the id of f0-0's release group
   clear the id of f0-0's album
   edit f1-0 and f1-1 together: album artist Alpha
   retag folder f2 by hand: album Hits
   ```

3. `f0-1` and `f1-0` share an album, which is called Two after the last step and New
   after the next read.

   ```
   f0-0             artist The X, album One, release 00
   f0-1             artist The X, album One
   f1-0             artist The X, album artist The X, album One
   f2-0             artist Beta, album artist Beta, album One
   f2-1             artist X, album artist Beta, album One

   merge the album of f0-0 into that of f2-1
   set the id of f0-1's release group to 7aa group 03
   organize
   edit f0-1: artist "X, AC/DC"
   retag f1-0 alone by hand: album New
   organize
   rename the artist Beta to X
   retag the folder of f0-1 by hand: album Two
   ```

4. `f0-2`, changed alone by another program afterwards, moves to another album. No step
   shows it when every file is read again after each one.

   ```
   f0-0 f0-2        artist Alpha, album artist Alpha, album Two
   f0-1             artist AC/DC, album artist Alpha, album Two
   f1-0             artist The X, album artists The X and AC/DC, album One
   f2-0             artist The X, album Hits, release 02
   f2-1             artist The X, album Hits

   rename folder f0 by hand
   clear the id of f2-1's album
   set the id of f1-0's release group to group 01
   set the id of f0-2's release group to 7aa group 02
   retag the folder of f0-1 by hand: album Two
   retag the folder of f0-0 by hand: album One
   organize
   set the id of f1-0's album to 7aa release 03
   set the id of f0-1's album to release 02, which is refused as another album's
   set the id of f2-1's album to release 01
   ```

5. `f1-1`, changed alone by another program afterwards, moves to another album. No step
   shows it when every file is read again after each one.

   ```
   f0-0             artist AC/DC, album artist Alpha, album One
   f1-0             artists AC/DC and X, album Two, release 01
   f1-1 f1-2        artist Beta, album Two
   f2-0             artist AC/DC, album artist AC/DC, album Two

   rename folder f1 by hand, twice
   retag folder f2 by hand: album New
   rename the artist Alpha to "Tyler, The Creator"
   set the id of f1-1's release group to group 01
   edit f1-0: album artist AC/DC
   set the id of f0-0's release group to group 01, which is refused as another group's
   retag the folder of f1-1 by hand: album One
   clear the id of f1-0's album
   ```

6. The last step, a folder renamed by hand, moves `f1-0` to another album.

   ```
   f0-0 f0-1 f0-2   artist AC/DC, album artists AC/DC and The X, album Two
   f1-0             the same, release 00
   f1-1             artist Beta, album artists AC/DC and The X, album Two, release 00
   f2-0             artist AC/DC, album artists AC/DC and The X, album Two

   clear the id of f1-1's release group
   set the id of f2-0's album to release 00, which is refused as another album's
   set the id of f2-0's album to 7aa release 01
   edit f0-0, f0-1 and f0-2 together: album artist "Alpha, The X"
   organize f2-0 alone
   clear the id of f1-0's release group
   organize
   clear the id of f1-0's album
   set the id of f0-0's album to 7aa release 00
   rename the folder of f2-0 by hand
   ```

7. With the outside tagger. A rescan after the last step moves `f1-0` to the album `f1-1`
   went to.

   ```
   f0-0             artist Alpha, album artists Beta and The X, album Hits, release 00
   f0-1             artist Beta, album artists Beta and The X, album Hits, release 00
   f1-0             artists AC/DC and AC/DC, album artist Tyler, The Creator, album One
   f1-1             artist Tyler, The Creator, album artist Tyler, The Creator, album One
   f2-0             artist AC/DC, album artist AC/DC, album Hits

   merge the album of f1-0 into that of f2-0
   organize f0-1 alone, then f0-0 alone
   edit f0-0 and f0-1 together: album artist "Beta, Tyler, The Creator"
   set the id of f1-1's album to release 01
   send f0-1's artist, album and album artist back as they are
   set the id of f2-0's release group to 7aa group 02
   set the id of f2-0's album to 7aa release 02
   another program gives f2-0 release 00 and no group
   retag f1-1 alone by hand: album Two
   ```

   The id given to the album by hand went into every file of it, those of `f1` included.
   When the other program gave `f2-0` another release the album followed its own song to
   that one, and the two merged songs stayed with it by their fold, their files still
   naming the first. `f1-1` then left for an album of its own, keyed on the release its
   file names, and `f1-0` names the same one. What is not decided is whose word holds
   `f1-0`: the merge, which put it with the album, or its file, which puts it with `f1-1`.
