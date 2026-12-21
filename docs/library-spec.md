# Library spec: Sources, Sync, the Host Helper and Personal Databases

Status: draft for Dean's review, 2026-11-28. MediaLayer does not do
any of this yet.

This spec tells how MediaLayer manages one Library that MediaLayer keeps
in more than one place. This spec has these topics:

- the Sources of a Library, and how MediaLayer keeps the Sources the
  same;
- which Installations can change the Library;
- the Host Helper (`mlhost`);
- the three kinds of database that replace the single database that
  MediaLayer uses today (`internal/index/index.go`): the Catalog, the
  Inventories and the Personal Databases.

This spec has eight parts:

1. Part 1 gives the principles and the terms.
2. Part 2 gives the 18 sync rules. MediaLayer applies the sync rules
   in their order.
3. Part 3 tells how MediaLayer does the steps in the rules.
4. Part 4 gives the general rules R1 to R24. The general rules do not
   have an order.
5. Part 5 tells what each database holds, and how the databases relate.
6. Part 6 tells what the Host Helper does.
7. Part 7 gives scenarios, and tells what MediaLayer does in each
   scenario.
8. Part 8 gives the questions that are still open, and two decisions.

In this spec, "rule 9" is a sync rule in Part 2, and "R9" is a general
rule in Part 4.

When this spec and an older document do not agree, this spec is
correct. The document [library-data.md](library-data.md) gives the
reasons for the decisions. The document [sync.md](sync.md) tells how
the sync lock, the Snapshots and the write order work today. This spec
does not change those mechanisms unless this spec says so.

## Part 1. Principles and terms

### Principles

The principles are in order of priority. When two principles do not
agree, the principle with the lower number has priority.

1. **Keep the data.** MediaLayer does not lose music. MediaLayer does
   not lose anything that a person made. MediaLayer removes a file only
   when a user tells MediaLayer to remove the file, or when a sync rule
   in Part 2 tells MediaLayer to remove the file. Before MediaLayer
   removes or replaces a file on a Source, MediaLayer moves the old file
   to the Trash of that Source.
2. **The Primary is the Library.** One Source is the Primary. The files
   on the Primary are the Library. Each other Source is a copy of the
   Primary. A person who wants to keep a change must make the change on
   the Primary.
3. **Storage access is the only access control.** MediaLayer has no
   user accounts. A person who can write to the Primary controls the
   Library. A person who can only read the Library can use each
   function that does not change the Library. Each Installation keeps
   the playlists, ratings, play counts and play history of its user in
   the Personal Folder of that Installation (R23). The Library holds no
   playlists, ratings, play counts or play history.
4. **Each copy is complete.** After a Sync, each Source holds the full
   Library. A Writer can make any Complete Secondary the Primary.
5. **No surprises.** MediaLayer does the same thing each time that the
   same event occurs. MediaLayer tells the user about each change that
   MediaLayer makes without a request from the user.

Principle 2 can surprise a user. For example, when a person retags a
file directly on a Secondary, MediaLayer replaces that file with the
file from the Primary (scenario S13). Principle 2 has priority over
principle 5. So MediaLayer replaces the file, and tells the user which
file MediaLayer replaced and where the old file is.

### Terms

This spec uses each term below with this meaning only.

| Term | Meaning |
|---|---|
| **User** | A person who uses an Installation. |
| **Source** | A folder on a storage service or on a disk. A Source holds a copy of the Library. Examples: a Proton Drive folder, a Google Drive folder, a folder on an SMB share, a folder on an external disk. |
| **Primary** | The one Source that `repo.json` names as the Primary. The files on the Primary are the Library. |
| **Secondary** | A Source of the Library that is not the Primary. |
| **Library** | The files on the Primary, and the Catalog that describes those files. |
| **Library file** | A file that has an entry in the Catalog now. |
| **Library id** | The id of one Library. `repo.json` holds the Library id. |
| **Track** | The Catalog entry of one Audio File. |
| **file id** | The id that the Catalog gives to one track. The file id does not change when the file moves or changes. |
| **Library Path** | The Relative Path of a Library file on the Primary. Each Secondary holds the Library file at the same Relative Path ("The path model", below). A path in the Deletions Log is not a Library Path. |
| **New Path** | A path on a Secondary that is not a Library Path. |
| **Installation** | MediaLayer on one device. |
| **Writer** | An Installation that can write to the Primary. In this spec, "the Writer asks" means that the Writer asks its user, and "the Writer selects" means that the user of the Writer selects. |
| **Reader** | An Installation that cannot write to the Primary. |
| **Complete** | A Secondary is Complete when its state is "synced". |
| **Generation** | A number in `repo.json`. MediaLayer increases the Generation each time that a Writer replaces a lost Primary (R4). |
| **Catalog** | The database of the Library. The Catalog describes each file on the Primary. |
| **Snapshot** | One saved state of the Catalog. Each Snapshot has its own id. |
| **Inventory** | A database of facts about the files in one folder. |
| **Installation id** | The id of one Installation. MediaLayer makes the Installation id when the Installation starts for the first time. |
| **Personal Database** | A database of one Installation. The Personal Database holds the playlists, ratings, play counts and play history of that Installation. |
| **Personal Folder** | The one folder that the user of an Installation selects to hold the Personal Database of that Installation. Examples: a folder in iCloud Drive, or a folder on the device. A Personal Folder is never in a Source, and never holds a Source (R23). |
| **Host Helper** | The program `mlhost`. The Host Helper runs on the computer that holds a folder, and writes the Inventory of that folder. |
| **Prime** | To prime a folder is to write the Inventory of the folder before the folder is a Source. |
| **Hash Pass** | The background job that reads each Library file on the Primary, and makes its File Hash and its Audio Hash (sync.md, "Tag edits and audio hashes"). |
| **File Hash** | A SHA-256 hash of all the bytes of a file. Two files with the same File Hash have the same bytes. MediaLayer also keeps the SHA-1 and the MD5 of each file, because the Proton Drive service lists SHA-1 and the Google Drive service lists MD5. |
| **Audio Hash** | A hash of the audio in a file, without the tags. A retag does not change the Audio Hash. |
| **File History** | All the File Hashes that one Library file had: the current File Hash and each older File Hash. |
| **Duplicates** | Two or more Library files with the same Audio Hash. |
| **Audio File** | A FLAC, ALAC, MP3 or AAC file that MediaLayer can read. MediaLayer must also be able to decode a FLAC file or an ALAC file. |
| **Companion File** | An image file, a PDF, a `.cue` file, a `.log` file, a `.txt` file or an `.lrc` (lyrics) file in a folder that holds Audio Files, or, below a top folder that only sorts by format (such as `flac/`), in a folder with Audio Files somewhere inside it (an album's Artwork or Scans folder, a box set's folder above its discs, an artist's folder). Audio Files that MediaLayer imported from that folder before count. |
| **Trash** | The folder `.medialayer/trash` in a Source. Each Source has its own Trash. |
| **Trash view** | The view of a Writer that shows each deleted track that a Trash still holds (R24). |
| **Restore from Trash** | The action "Restore" in the Trash view. "Restore from Trash" puts a deleted track back in the Library (Part 3). It is different from a restore by rules 9, 10 and 14. |
| **Deletions Log** | A list in the Catalog. The list has each file that a Writer deleted in MediaLayer. |
| **Deleted File** | A file whose File Hash is in the File History of an entry in the Deletions Log. |
| **Sync** | A job that a Writer does. In a Sync, the Writer updates the Catalog from the Primary, and makes each Secondary the same as the Primary. |
| **Missing Track** | A track whose file is gone from the Primary, and that MediaLayer could not restore. |
| **Settled** | A file is Settled when two listings, 2 minutes or more apart, show the same size and the same modification time for the file. A file that MediaLayer itself copied to its path is Settled at once, and a file that it moved keeps the time of its old path, while the next listing shows the file as MediaLayer left it. |
| **Relative Path** | The path of a file from the top folder of its Source. For example, the file `/Volumes/SSD/Music/Blue/01 Song.flac` on the Source `/Volumes/SSD/Music` has the Relative Path `Blue/01 Song.flac`. Each path in this spec is a Relative Path. |

### The path model

The sync rules in Part 2 depend on these seven statements. These
statements are true for each Library.

1. **Each Secondary mirrors the Primary.** After a Sync, each Complete
   Secondary has a copy of each Library file at the Library Path of that
   Library file. The Library Path is the Relative Path of the Library
   file on the Primary. A Secondary has no layout of its own.
2. **MediaLayer does not make paths from tags.** MediaLayer does not
   rename a file because of its tags. The path of a Library file changes
   only in two ways: a person moves or renames that file on the
   Primary, or the user of a Writer moves or renames that file in
   MediaLayer.
3. **An import keeps the Relative Path.** When MediaLayer imports a file
   from a Secondary, MediaLayer copies the file to the same Relative
   Path on the Primary. There are two exceptions. When the Primary
   already has a file at that path, MediaLayer adds a suffix to the name
   (Part 3, "How MediaLayer copies, imports and restores"). When the
   Primary cannot hold that path, statement 7 applies.
4. **A copy of a Library file at a different path is not a new file.**
   Sometimes a file on a Secondary has a File Hash from the File History
   of a Library file, and is not at the Library Path of that Library
   file. MediaLayer does not import that file. MediaLayer moves that
   file to the Library Path of the Library file, or moves that file to
   the Trash of the Secondary (rule 15). To keep the same file at two
   paths, the user of a Writer must put the file at the two paths on the
   Primary (scenario S52).
5. **A change of layout on a Secondary does not stay.** When a person
   moves or renames a file on a Secondary, MediaLayer moves the file
   back to its Library Path (rule 15). To change the layout, the person
   must change the layout on the Primary.
6. **MediaLayer compares paths in Unicode NFC form.** Two names that are
   different only in Unicode normalization are the same path. Example:
   `Café` with one character `é`, and `Café` with `e` and a separate
   accent. MediaLayer does not rename a file only to change its
   normalization. When MediaLayer writes a file, MediaLayer writes the
   name exactly as the Library Path has the name. Sometimes one folder
   on a Secondary has two files whose names are different only in
   normalization. Then the file whose name has exactly the same bytes as
   the Library Path is at the Library Path. The other file is at a New
   Path. If no name has exactly the same bytes, MediaLayer shows the
   Secondary as "incomplete". Then MediaLayer asks the user to rename or
   remove one of the two files.
7. **Case of letters and names that a Source cannot hold.**
   - On the Primary, two names that are different only in the case of
     letters are different names. So a rename of `blue` to `Blue` on the
     Primary is a move (rule 8).
   - On a Secondary that ignores case, a file whose path is different
     only in case from a Library Path is at that Library Path.
     MediaLayer renames the file to the exact case of the Library Path
     (rule 13). This rename is a move, and no data goes over the
     network.
   - On a Secondary that does not ignore case, a file whose path is
     different only in case from a Library Path is at a New Path.
   - Sometimes a Secondary cannot hold a Library Path. Examples: the
     name is too long for the Secondary; the name has a character that
     the Secondary refuses, for example `:` on an SMB share; or the
     Primary has `Track.flac` and `track.flac` and the Secondary ignores
     case. MediaLayer does not write the file to that Secondary with a
     different name. MediaLayer shows the Secondary as "incomplete",
     lists the Library Paths that the Secondary cannot hold, and asks
     the user to rename the files on the Primary.
   - Sometimes the Primary cannot hold the Relative Path of a file that
     MediaLayer imports. Then MediaLayer changes each character that the
     Primary refuses to `_`, and shortens a name that is too long.
     MediaLayer imports the file at that path, and tells the user the two
     paths. Then the file on the Secondary is a copy of a Library file,
     at a different path. So MediaLayer moves that file to the new
     Library Path (rule 15).

MediaLayer cannot confirm that a Secondary in the state "incomplete"
holds the full Library at the Library Paths. So a Writer cannot make
that Secondary the Primary (R3).

Because of statement 1, a Writer can make any Complete Secondary the
Primary without a change to any path.

## Part 2. The sync rules

MediaLayer applies the 18 sync rules in this way:

- Rules 1 to 6 always apply, to each Sync and to each file.
- For each Library file, each entry in the Deletions Log, and each
  other file on the Primary, MediaLayer uses the first rule of rules 7
  to 12 that matches. MediaLayer does not look at the rules after
  that rule.
- For each file on a Secondary, MediaLayer uses the first rule of rules
  13 to 18 that matches. MediaLayer does not look at the rules after
  that rule.

The order of the rules is part of the rules. Part 3 tells how MediaLayer
does each step.

### Rules for each Sync and each file

1. **The Primary looks wrong: stop.** MediaLayer stops the Sync in each
   of these cases:
   - MediaLayer cannot list the Primary.
   - The listing of the Primary stops before the end.
   - The listing of the Primary has far fewer files than the Catalog
     (Part 8, question 2).
   - The Primary has no `.medialayer` folder, or the `.medialayer`
     folder has a different Library id.

   MediaLayer changes nothing, and shows the problem to the user (Part
   3, "When the Primary looks wrong").
2. **A Secondary is missing: mark the Secondary offline.** If
   MediaLayer cannot find a Secondary, MediaLayer shows that Secondary
   as offline and skips that Secondary. MediaLayer never copies files to
   a different folder or disk that has the same name as that Secondary.
3. **A file is not Settled: wait.** MediaLayer does nothing with a file
   until the file is Settled.
4. **Trash first.** Before MediaLayer removes or replaces a file on a
   Source, MediaLayer moves that file to the Trash of that Source.
   MediaLayer keeps each file in the Trash for 30 days.
5. **Only a Writer changes the Library.** A Reader does not write to any
   Source. Only one Writer changes the Library at a time.
6. **Only a delete in MediaLayer removes a track.** MediaLayer removes a
   track from the Library only when a user deletes that track in
   MediaLayer on a Writer.

### Rules for files on the Primary

The Primary tells MediaLayer what the Library is. MediaLayer applies
rules 7 to 12 to the Primary first. Then MediaLayer applies rules 13 to
18 to make each Secondary the same as the Primary.

7. **A Writer deleted the file in MediaLayer, and the file is not on the
   Primary now:** On each Secondary, MediaLayer looks at the file at
   the path that the Writer deleted. If the File Hash of that file is in
   the File History of the entry in the Deletions Log, MediaLayer moves
   that file to the Trash of that Secondary. MediaLayer does not look at
   other paths in this rule.
8. **The file has a new path on the Primary:** MediaLayer moves the copy
   on each Secondary to the new path. The track keeps its file id.
9. **The file is gone from the Primary:** MediaLayer copies the file
   back to the Primary from a Secondary or from a Trash. If no Secondary
   and no Trash has a copy, MediaLayer marks the track as a Missing
   Track.
10. **The file on the Primary is damaged:** MediaLayer replaces the
    damaged file with a good copy from a Secondary. A good copy decodes,
    and its File Hash is in the File History of the file. If no
    Secondary has a good copy, MediaLayer keeps the damaged file and
    marks the track as damaged. If too many files became damaged in 24
    hours, MediaLayer first asks the user (Part 3, "When MediaLayer
    pauses").
11. **The file changed on the Primary:** MediaLayer copies the changed
    file to each Secondary. If the audio of too many files changed
    outside MediaLayer in 24 hours, MediaLayer does not copy these files
    until the user decides (Part 3, "When MediaLayer pauses").
12. **Any other file on the Primary:** If the Catalog does not have the
    file, MediaLayer adds the file to the Catalog. MediaLayer copies the
    file to each Secondary that does not have the file at the Library
    Path of the file.

### Rules for files on a Secondary

13. **The file is the same as the Library file at the same path:**
    MediaLayer does nothing. One exception: on a Secondary that ignores
    case, when the path is different from the Library Path only in the
    case of letters, MediaLayer renames the file to the
    exact case of the Library Path (Part 1, "The path model",
    statement 7).
14. **The file is at the path of a Missing Track:** MediaLayer keeps the
    file. If the File Hash of the file is in the File History of the
    Missing Track, MediaLayer copies the file back to the Primary. If
    the File Hash is not in that File History, MediaLayer shows the file
    to the user as a possible restore.
15. **The File Hash of the file is in the File History of a Library
    file:** The file is a copy of that Library file, at a different path
    or in an older version.
    - If the Secondary does not have that Library file at the Library
      Path of that Library file, MediaLayer moves the copy to that
      Library Path. If the copy is an older version, MediaLayer then
      replaces the copy with the current Library file.
    - If the Secondary already has that Library file at that Library
      Path, MediaLayer moves the copy to the Trash of the Secondary.
    - When more than one Library file has that File Hash, MediaLayer
      uses the first of these Library files, in path order, that the
      Secondary does not have at its Library Path.
16. **The file is a Deleted File:** MediaLayer moves the file to the
    Trash of the Secondary.
17. **The file is at a Library Path, and is not the same as the Library
    file at that path:** If the file is a different recording,
    MediaLayer first imports the file to the Primary with a suffix in
    the name. In each case, MediaLayer then replaces the file on the
    Secondary with the Library file.
18. **The file is at a New Path:** MediaLayer imports the file to the
    Primary at the same Relative Path (under `audio/music/` when it is
    outside `audio/`, without a top folder that only sorts by format,
    such as `flac/` or `alac/`, and in an album folder of its own, with a
    suffix, when another album has that folder; the file on the
    Secondary is then moved there). Then MediaLayer copies the file
    to each other Secondary. When a Library file has the same Audio Hash,
    the imported file and that Library file are Duplicates.
    MediaLayer does not import the file in these three cases:
    - The file is not an Audio File or a Companion File, or it is a
      Companion File of music that is now in more than one folder of
      the Library, so that no folder is its own.
    - An entry in the Deletions Log has the Audio Hash of the file, and
      no Library file has that Audio Hash.
    - Imports are off for that Secondary (Part 8, question 1).

    In these three cases, MediaLayer keeps the file on the Secondary and
    shows the file as "not imported". After the first Sync of a
    Secondary, when that Secondary has more than 100 files to import in
    one day, MediaLayer stops the imports from that Secondary and asks
    the user.

### Why the order is important

- Rule 1 is before all other rules. So a bad listing of the Primary
  never looks like thousands of files that are gone from the Primary.
- Rule 7 is before rules 8 and 9. So MediaLayer never copies back a file
  that a Writer deleted.
- Rule 8 is before rule 9. So MediaLayer does not treat a moved file as
  a lost file, and does not copy the moved file back to its old path.
- Rule 10 is before rule 11. So MediaLayer does not copy damage from
  the Primary to the Secondaries.
- Rule 13 is before rules 15 and 16. So when a Writer deletes one of
  two identical files, MediaLayer never removes the file that the
  Writer kept.
- Rule 14 is before rule 17. So MediaLayer never replaces the only
  file that has the audio of a Missing Track.
- Rules 15 and 16 are before rule 18. So MediaLayer never imports an
  old copy or a Deleted File again.

## Part 3. How MediaLayer applies the sync rules

This part gives the details of the steps in Part 2. A change to these
details does not change the sync rules in Part 2.

### Files that MediaLayer ignores

MediaLayer ignores each top-level folder of a Source, if the name of the
folder starts with `.medialayer`. MediaLayer also ignores
operating-system files, for example `.DS_Store`.

### How MediaLayer recognises a file

- **The same file.** Two files are the same when the two files have the
  same File Hash.
- **File History.** Each time that the file at a Library Path on the
  Primary changes, MediaLayer adds the older File Hash to the File
  History of that Library file. So MediaLayer can recognise an old copy
  on a Secondary (rule 15), even after many changes and a move.
- **A Deleted File** (rules 7 and 16). A file is a Deleted File when its
  File Hash is in the File History of an entry in the Deletions Log.
- **A move** (rule 8). A file moved in two cases:
  - The file is gone from its path on the Primary, and a file with the
    File Hash that the Catalog has for the file is now at a different
    path on the Primary.
  - Exactly one file with a given Audio Hash is gone from the Primary,
    and exactly one new file on the Primary has that Audio Hash. This
    second case is a move and a retag together.
- **Damage** (rule 10). A FLAC file or an ALAC file is damaged when the
  file changed and MediaLayer cannot decode the file now.
- **A different recording** (rule 17). An Audio File is a different
  recording when no Library file has its Audio Hash, and no entry in the
  Deletions Log has its Audio Hash.
- **Fresh facts.** MediaLayer removes or replaces a file only because of
  one of two kinds of fact:
  - the listing of the Source that MediaLayer made in this Sync;
  - a hash that MediaLayer or the Host Helper made after the last change
    of the file (R20).

  When a hash is empty or unknown, MediaLayer reads the file.

### How MediaLayer compares names

Part 1, "The path model", tells how MediaLayer compares paths, and what
MediaLayer does when a Source cannot hold a path.

### How MediaLayer copies, imports and restores

- **Copy.** To copy a file to a Secondary (rules 11, 12, 15, 17 and
  18), MediaLayer writes the file with a temporary name. When the copy is
  complete, MediaLayer gives the file the name in its Library Path.
  Before MediaLayer copies a Library file to a Secondary, MediaLayer
  looks on that Secondary for a file with the same File Hash that is
  not at the Library Path of a Library file with that File Hash. If
  MediaLayer finds such a file, MediaLayer moves that file to the
  Library Path (rule 15) and copies nothing. After "Restore from Trash",
  MediaLayer also looks in the Trash of that Secondary (Part 3, "Delete,
  the Trash view and Restore from Trash").
- **Import.** To import a file from a Secondary (rules 17 and 18),
  MediaLayer copies the file to the Primary at the same Relative Path.
  If the Primary already has that path, MediaLayer adds a suffix to the
  name of the imported file on the Primary, for example
  `Track (2).flac`. Then MediaLayer adds the file to the Catalog, and
  copies the file to each other Secondary.
- **Restore.** To restore a file (rules 9, 10 and 14), MediaLayer copies
  the file to the Primary from the fastest Secondary or Trash that has
  the file. The track keeps its file id. When the copy is an older
  version of the file, MediaLayer tells the user.
- **Check.** After MediaLayer copies a file to the Primary, MediaLayer
  reads the file back from the Primary. MediaLayer compares the File
  Hash of that file with the File Hash of the file that MediaLayer
  copied. MediaLayer does this check in the Hash Pass. Until the file
  passes the check, MediaLayer does not use the file to replace a
  different file on a Secondary.

### When the Primary looks wrong (rule 1)

MediaLayer shows the problem, and shows the action "Restore the Library
to the Primary" for each Complete Secondary. MediaLayer starts the
restore only when the user selects that action. Then MediaLayer copies
each Library file from the Secondary that the user selected to the
Primary. MediaLayer also copies the newest Snapshot to the `.medialayer`
folder of the Primary. For the case of far fewer files, MediaLayer also
shows the action "This is correct, continue" (Part 8, question 2).

### Adding a Source

- **A folder inside a Source.** MediaLayer refuses to add a folder that
  is inside a Source, or that holds a Source. Today, sync.md, "Checks
  before anything is written", makes this check for the Primary only.
- **A folder of a different Library.** Sometimes the folder that the
  user adds has a
  `.medialayer` folder with a different Library id. Then MediaLayer
  tells the user. If a Writer did a Sync of that different Library in
  the last 30 days, MediaLayer also tells the user that another Writer
  can still use that different Library. If the user continues,
  MediaLayer renames the `.medialayer` folder to
  `.medialayer-old-<library id>`. MediaLayer never deletes that renamed
  folder. MediaLayer does not import the Catalog of the different
  Library.
- **The first Sync of a new Secondary.** Before the first Sync,
  MediaLayer shows what each sync rule will do to the new Secondary:
  the number of files, and the size of the data to copy. The user starts
  the Sync or cancels the Sync.

### When MediaLayer pauses

- **The first Sync of a new Secondary.** See "Adding a Source".
- **Many changes on the Primary (rules 10 and 11).** Sometimes the
  audio of many files on the Primary changes outside MediaLayer, or
  many files on the Primary become damaged. When more than 30 files
  change or become damaged in this way in 24 hours, MediaLayer does not
  copy these files to the Secondaries, and does not replace these
  files, until the user selects an action. When the Library has fewer
  than 600 files, the limit is 5% of the files. MediaLayer shows the
  files, and the user selects one of two actions:
  - **Accept the changes.** MediaLayer copies the changed files to the
    Secondaries.
  - **Restore the old files.** MediaLayer copies the old files from a
    Secondary back to the Primary, and moves the changed files to the
    Trash of the Primary.

  MediaLayer does not count changes that a Writer made in MediaLayer.
  MediaLayer does not count retags. During the pause, MediaLayer
  continues to sync the files that did not change.
- **Many imports (rules 17 and 18).** After the first Sync of a
  Secondary, sometimes that Secondary has more than 100 files to import
  in one day. Then MediaLayer stops the imports from that Secondary, and
  asks the user whether to continue the imports.

### Files that are "not imported"

For each file that MediaLayer shows as "not imported", the user of a
Writer can select "Import" or "Move to Trash".

### Missing Tracks (rules 9 and 14)

MediaLayer keeps the Catalog entry of a Missing Track, with its file
id. MediaLayer does not remove the entry because the entry is old. When
a Secondary or a Trash has a file whose File Hash is in the File History
of the Missing Track, MediaLayer restores the file. Until that occurs,
the user of a Writer can do one of two things:

- **Relink.** The user connects the entry to a different Library file.
  MediaLayer records in the Catalog that the old file id now identifies
  the other Library file. So each Personal Database finds the other
  Library file.
- **Delete.** The user deletes the entry. MediaLayer adds the entry to
  the Deletions Log.

When a different Library file has the same Audio Hash as the Missing
Track, MediaLayer tells the user, and offers to relink the entry to
that Library file. MediaLayer always asks before MediaLayer relinks an
entry.

### Delete, the Trash view and Restore from Trash (rules 4, 7 and 16)

MediaLayer does not have the action "Delete" today. This section tells
how the action works.

**Delete.** The user of a Writer selects one or more tracks, albums or
artists, and selects "Delete". MediaLayer does not ask for a
confirmation, because the user can use "Restore from Trash". For each
track, MediaLayer does these steps:
1. MediaLayer moves the file on the Primary to the Trash of the Primary.
2. MediaLayer adds an entry to the Deletions Log. The entry holds the
   path, the file id, the File History, the Audio Hash, the tags, the
   art references, the time of the delete and the name of the device.
3. MediaLayer removes the track from the Catalog. The Library views do
   not show the track.
4. In the next Sync, MediaLayer moves the copy on each Secondary to the
   Trash of that Secondary (rule 7).

**Where a Trash keeps a file.** A Trash keeps each file at
`.medialayer/trash/<time>/<Relative Path>` (sync.md). A copy in a Trash
belongs to the entry in the Deletions Log that has the File Hash and the
Relative Path of that copy. When two entries have the same File Hash,
one copy can serve each entry. For the second "Restore from Trash",
MediaLayer copies the file.

**The 30-day limit.** For each file in a Trash, the 30 days start when
MediaLayer moved that file to that Trash. So a copy that MediaLayer
moves to the Trash of an offline Secondary later (scenario S16) also
stays in that Trash for 30 days. In the first Sync of a Source after
the 30 days of a file end, MediaLayer deletes that file from the Trash
of that Source permanently. The activity list shows each permanent
delete (R22).

**The Trash view.** On a Writer, the sidebar shows the item "Trash"
above the item "Sources". The Trash view shows each deleted track that
MediaLayer found in a Trash in the last listing of each Source. The
user can browse the Trash view by genre, artist, composer and album, as
in the Library views. MediaLayer uses the tags in the Deletions Log for
these views. For each track, the Trash view shows the date of the
delete and the days left. The days left are the days of the copy that
MediaLayer keeps longest. When each Source that has a copy is offline,
the Trash view shows the track with "Source offline", and "Restore from
Trash" is not available. A track that no Trash holds is not in the Trash
view. The entry of that track stays in the Deletions Log (rule 16).

**Restore from Trash.** The user selects one or more tracks, albums or
artists in the Trash view, and selects "Restore". For each track,
MediaLayer does these steps:
1. MediaLayer moves the file from the Trash of the Primary back to the
   path in the Deletions Log entry. When the Trash of the Primary does
   not have the file, MediaLayer copies the file to the Primary from the
   fastest Trash that has the file.
2. When the Primary already has a file at that path, MediaLayer adds a
   suffix to the name of the restored file, and tells the user the new
   path.
3. MediaLayer adds the track to the Catalog again, with the file id, the
   File History, the tags and the art references from the entry. So
   each reference in each Personal Database finds the track again
   (R16).
4. MediaLayer removes the entry from the Deletions Log.
5. In the next Sync, rule 12 applies to the restored file. Before
   MediaLayer copies the file to a Secondary, MediaLayer looks in the
   Trash of that Secondary for a copy whose File Hash is in the File
   History of the track. If MediaLayer finds such a copy, MediaLayer
   moves the copy to the Library Path of the track. If the copy is an
   older version, MediaLayer then replaces the copy with the current
   Library file. If MediaLayer finds no such copy, MediaLayer copies the
   file from the Primary. When a Secondary cannot hold the Library Path,
   statement 7 of the path model applies.

**Empty Trash.** The user of a Writer can select "Empty Trash" in the
Trash view. "Empty Trash" applies only to the tracks in the Trash view.
Other files in a Trash, for example a file that MediaLayer replaced in a
Sync, stay for their 30 days. MediaLayer does these steps:
1. MediaLayer lists the Primary and applies rules 1 and 9. If rule 1
   stops the Sync, MediaLayer does not empty the Trashes. So MediaLayer
   never deletes the only copy of a file that is gone from the Primary.
2. MediaLayer asks for a confirmation: "Delete <number> tracks
   permanently from each Source? You cannot undo this."
3. When the user confirms, MediaLayer records the time of "Empty Trash"
   in each entry of these tracks in the Deletions Log.
4. MediaLayer deletes each copy of these tracks in the Trash of each
   Source that MediaLayer can reach. In the next Sync of each other
   Source, MediaLayer deletes each copy that MediaLayer moved to that
   Trash before the time of "Empty Trash". Any Writer can do this
   Sync.
5. The Trash view does not show a copy that MediaLayer moved to a Trash
   before the time of "Empty Trash". A copy that MediaLayer moves to a
   Trash after that time starts a new 30 days, and shows in the Trash
   view.

"Empty Trash" and the 30-day limit are the only two ways in which
MediaLayer deletes a file permanently.

**Files that MediaLayer keeps in a Trash.** In two cases, MediaLayer
keeps a file in a Trash. These cases apply to the 30-day limit and to
"Empty Trash":
- The clock of the device of the Writer does not agree with the clock
  of the storage service of the Source.
- The File Hash of the file is in the File History of a Missing Track.

**When MediaLayer removes an entry from the Deletions Log.** MediaLayer
does not remove an entry from the Deletions Log because the entry is
old, or because of "Empty Trash". MediaLayer removes an entry only in
two cases: the user uses "Restore from Trash" for the track, or a person
puts a file with a File Hash from that entry on the Primary again. In
the second case, MediaLayer adds the file to the Catalog as a new
Library file (rule 12).

### One Writer at a time (rule 5)

A Writer holds the sync lock (sync.md) while the Writer changes the
Library. Before each change, the Writer gets the newest Snapshot from
the Primary. Sometimes the newest Snapshot shows that a track changed
after the Writer read the track. Then the Writer shows the two versions
to the user, and asks the user which version to keep.

A Reader opens each Source through a layer that refuses each write. The
layer refuses each write even when the storage service lets the Reader
write.

## Part 4. General rules

The general rules R1 to R24 do not have an order.

### Sources and the Primary

**R1. The first Source is the Primary.** When a Writer makes a new
Library, the first Source that the Writer adds becomes the Primary.
When MediaLayer makes that Source the Primary, MediaLayer does not move,
rename or remove any file on that Source. Each
Source that the Writer adds after that becomes a Secondary.

**R2. Each change starts on the Primary.** A Writer makes each tag edit,
import, restore and delete on the Primary first. Then the Sync makes
each Secondary the same as the Primary.

**R3. "Make Primary".** A Writer can make a Complete Secondary the
Primary. sync.md calls this action "promotion" (sync.md, "Promoting a
secondary"). MediaLayer does a Sync first. After that Sync, the
Secondary has a copy of each Library file at the Library Path of that
Library file (Part 1, "The path model", statement 1). So "Make Primary"
does not move, rename or replace a Library file, and does not change a
tag. Then MediaLayer makes the Secondary the Primary, and the old
Primary becomes a Secondary. In the first Sync of the old Primary as a Secondary,
MediaLayer pauses before MediaLayer removes or replaces a file, as
MediaLayer does today.
- MediaLayer refuses to make a Secondary the Primary when that
  Secondary is not Complete.
- When the Secondary has files that are "not imported", MediaLayer
  shows these files first. For each file, the Writer selects
  "Import" or "Move to Trash". When the Writer selects "Import", the
  files become Library files on the new Primary.
- MediaLayer warns the Writer in two cases. In the first case, other
  people can write to the new Primary, for example in a shared folder.
  In the second case, a different Writer has no sign-in for the new
  Primary. That different Writer becomes a Reader until that Writer
  signs in to the new Primary.
- MediaLayer completes the change only when the old Primary accepts the
  new `repo.json`. If the old Primary does not accept the new
  `repo.json`, MediaLayer cancels the change, and the old Primary stays
  the Primary. Today, step 12 in sync.md logs the error and continues.
  This spec replaces that behaviour. Each other Writer finds the change
  when that Writer reads the `repo.json` of the old Primary.

**R4. Replace a lost Primary.** Sometimes no Writer can reach the
Primary again, for example when the storage service closes the account
or a disk fails. Then the Writer can select "Replace the lost Primary"
and select a Complete Secondary. MediaLayer makes that Secondary the
Primary. MediaLayer increases the Generation. MediaLayer writes the new
`repo.json` to each Source that MediaLayer can reach. Sometimes another
Writer finds the newer Generation on a Secondary, and cannot reach the
old Primary. That
Writer asks its user before that Writer uses the new Primary. If the
old Primary comes back, MediaLayer makes the old Primary a Secondary.
In the first Sync of the old Primary as a Secondary, MediaLayer pauses
before MediaLayer removes or replaces a file.

**R5. Remove a Secondary.** When a Writer removes a Secondary from the
Library, MediaLayer stops the Sync of that Secondary and removes that
Secondary from the list of Sources. MediaLayer does not remove any file
from that Secondary.

### Access

**R6. Write access to the Primary makes a Writer.** An Installation
that can write to the Primary is a Writer. An Installation on any
device can be a Writer. All other Installations are Readers.

**R7. Only Writers change the Library.** Only a Writer can do these
things:
- add or remove Sources;
- edit tags;
- delete tracks, use "Restore from Trash", and use "Empty Trash";
- import files;
- make a Source the Primary;
- pick a keeper for Duplicates;
- relink or delete Missing Tracks.

**R8. A Writer does a Sync only of the Secondaries that the Writer can
write to.** When a Writer cannot reach a Secondary, or has no sign-in for the
Secondary, the Writer skips that Secondary. A different Writer that can
reach that Secondary does the Sync of that Secondary.

**R9. Readers get all other functions.** A Reader can browse, search,
play, keep music offline, make playlists, rate tracks, and count plays.
The Reader keeps the playlists, the ratings and the play counts in its
Personal Database (R12, R23).

**R10. A Writer that cannot reach the Primary acts as a Reader.** That
Writer plays music from each Source that the Writer can reach. That
Writer does not edit, import or delete until the Writer can reach the
Primary again.

**R11. Long jobs share the sync lock.** A long job, for example a first
import of 483 GB, looks every 10 minutes for another Writer that waits
for the sync lock. When another Writer waits, the long job releases the
sync lock. The long job waits until the other Writer finishes. Then the
long job takes the sync lock again. The long job gets the newest
Snapshot, and then continues.

### Data

**R12. Three kinds of database.**
- The **Catalog** describes the Library. Only the Writer that holds the
  sync lock changes the Catalog. MediaLayer copies each Snapshot of the
  Catalog to each Source.
- An **Inventory** describes the files in one folder. The Host Helper
  writes the Inventory. An Installation that can read the folder
  directly can also write the Inventory.
- A **Personal Database** holds the playlists, play history, play
  counts and ratings of one Installation. Only that Installation changes
  its Personal Database. The Personal Database is in the Personal
  Folder of that Installation (R23). MediaLayer never puts a Personal
  Database on a Source. The only other copy is the working copy on the
  device of that Installation (R23). A different Installation in the
  same Personal Folder can read that Personal Database, but never
  changes it (R23). Each Reader and each Writer has a Personal Database.

Part 5 tells what each database holds, and how the databases relate.

**R13. MediaLayer never deletes personal data.** MediaLayer does not
remove a playlist, a rating, a play count or a play-history entry
unless the user removes that
data. When a Writer deletes a track, or a track becomes a Missing
Track, MediaLayer keeps each reference to that track, and shows the track as "not available".

### Duplicates and tags

**R14. MediaLayer keeps Duplicates apart.** MediaLayer never deletes one
of two Duplicates without a request from the user of a Writer. MediaLayer shows
Duplicates together, with the action "Pick a keeper". When the Writer
picks one Duplicate, MediaLayer deletes the other Duplicates as in
rule 7, and adds these files to the Deletions Log. The
Writer can mark two files as "Not duplicates", for example an album
track and the same recording on a compilation. Then MediaLayer does
not show these two files as Duplicates again.

**R15. MediaLayer copies a tag edit one field at a time.** When a
Writer edits a tag, MediaLayer writes the edit to the file that the
Writer edited, on the Primary. MediaLayer
then looks at each other Library file with the same Audio Hash. In each
of these Library files, MediaLayer changes a field only if, before the
edit, that field had the same value in both files. MediaLayer
asks the Writer before MediaLayer changes another Library file. For a
Duplicate on the same album, the default answer is "Yes". For a
Duplicate on a different album, MediaLayer gives no default answer.

### References

**R16. MediaLayer finds a track by its file id first.** A reference is
a playlist item, a rating, a play count or a play-history entry. Each
reference holds the
Library id, the file id, the File Hash, the Audio Hash and the path of
its track. MediaLayer finds the track in this order:
1. The file id, or the file id to which a Writer relinked the old file
   id.
2. The File Hash, in the File History of each Library file.
3. The Audio Hash, when only one Library file has that Audio Hash.
4. The Audio Hash and the path, when more than one Library file has
   that Audio Hash.
5. The path, only when the reference has no hash.

An Installation updates only the references in its own Personal
Database (R23). After step 1 or step 2, MediaLayer updates the reference
with the current file id, hashes and path of the track. After step 3, 4 or 5,
MediaLayer shows the match as a possible match. MediaLayer updates the
reference only when the user accepts the match. When no step finds the
track, MediaLayer shows the track as "not available". The user can
then select a different track for the reference.

### The Host Helper

**R17. The Host Helper gives facts, not decisions.** An Inventory makes
the work of MediaLayer faster. MediaLayer uses a row of an Inventory
only as R20 allows. A hash in a current row is a fresh fact (Part 3,
"Fresh facts"). The Host Helper never decides what MediaLayer copies,
replaces or removes.

**R18. The Host Helper writes only its own folder.** The Host Helper
writes only in `.medialayer/host/` in the folder that the Host Helper
scans. The Host Helper never writes to an Audio File or a Companion
File.

**R19. The Host Helper can prime a folder.** The Host Helper can scan a
folder before the folder is a Source of a Library. A folder that has
only `.medialayer/host/` is not a Source of a Library.

**R20. MediaLayer uses only a current Inventory row.** A row is current
when the path, the size and the modification time in the row are the
same as in the listing that MediaLayer made. MediaLayer uses only
current rows, with one exception. When no row has the path of a file,
the file can be a file that moved after the scan. MediaLayer then uses
the row that has the same file name, size and modification time, if
there is exactly one such row. The hash in that row is not a fresh fact.
MediaLayer uses the tags and art of a row only when the
Host Helper used the same parser version as MediaLayer. MediaLayer uses
the hashes of a row only when the Host Helper used the same hash
version as MediaLayer (Part 5, "Inventories").

### Sync times and reports

**R21. Writers sync automatically.** A Writer starts a Sync at these
times:
- one minute after the last change that a person made in MediaLayer;
- when a person connects a disk that holds a Secondary;
- when MediaLayer starts;
- each hour, to find changes that a person made outside MediaLayer.

Readers do not do a Sync. A Reader gets a new Snapshot when MediaLayer
starts,
and when the user selects "Update Library".

**R22. MediaLayer reports each change.** The activity list shows each
import, restore, replacement, move and removal that MediaLayer made
without a request from the user. For each change, the activity list shows the Source
and the reason. For each Source, MediaLayer shows the state of the
Source: "copying", "synced", "paused", "offline", "incomplete", or "not
reachable from this device".

### Personal Folders

**R23. Each Installation asks for a Personal Folder.** When an
Installation starts for the first time, the Installation asks the user:
"Where should MediaLayer keep your playlists, play history and play
counts?" The user selects one folder. MediaLayer does not open a
Library until the user selects that folder. Each Reader and each Writer
has a Personal Folder.
- The user selects one folder only. Examples: a folder in iCloud Drive,
  a Dropbox folder, or a folder on the device. The user can select a
  different folder later. Then MediaLayer writes the Personal Database
  to the new folder, and removes the file of this Installation from the
  old folder (see the last item of this rule).
- MediaLayer does not copy the Personal Folder to a different place.
  When the Personal Folder is in a storage service, only the storage
  service copies the file to other devices. MediaLayer does not need a
  sign-in for the Personal Folder, because the device shows the
  Personal Folder as a local folder.
- MediaLayer refuses a Personal Folder when that folder, a folder above
  that folder, or a folder in that folder has a `.medialayer` folder of
  a Source. MediaLayer refuses a new Source when the folder of that
  Source is the Personal Folder of that Installation, holds that
  Personal Folder, or is in that Personal Folder. So MediaLayer never
  puts a Personal Database on a Source.
- In the Personal Folder, the Personal Database is the file
  `<installation id>.sqlite`. Only the Installation with that
  Installation id writes that file. An Installation never writes the
  file of a different Installation.
- MediaLayer keeps a working copy of the Personal Database on the
  device. The file in the Personal Folder is the Personal Database.
  After each change, MediaLayer writes the full Personal Database to the
  Personal Folder: first to a temporary name, then MediaLayer gives the
  file its correct name. So a storage service never copies a file that
  is not complete. When MediaLayer cannot reach the Personal Folder,
  MediaLayer keeps the changes in the working copy, shows a warning,
  and writes the file when MediaLayer can reach the Personal Folder
  again.
- A Personal Folder is for one person. More than one Installation of
  that person can use the same Personal Folder, for example the Mac,
  the iPhone and the iPad of one person. When two persons select the
  same folder, MediaLayer joins their data as the data of one person.
- To join is to show the data of all the Personal Databases in the
  Personal Folder together, without a change to any file. Each
  Installation reads each file in the Personal Folder whose name is an
  Installation id and `.sqlite`, and whose contents hold the same
  Installation id. MediaLayer ignores each other file, for example a
  conflict copy that a storage service makes. The temporary name does
  not end in `.sqlite`. Each Installation opens each file of a
  different Installation read-only. So each device that uses the same
  Personal Folder shows the playlists, ratings, play counts and play
  history of each of those devices. The user does not have to do
  anything. A storage service, for example iCloud Drive, copies the
  files between the devices.
- MediaLayer asks the storage service to download each file. When an
  Installation cannot read the file of a different Installation, the
  Installation uses the last copy of that file that it read correctly,
  and shows a warning. The Installation keeps that copy on the device,
  not in its own Personal Database.
- When an Installation starts, sometimes the file with its Installation
  id in the Personal Folder is newer than the working copy, or has a
  different device name. This occurs after a restore of a device from
  a backup. Then the Installation makes a new Installation id and a new
  file. The Installation does not write the older file again.
- MediaLayer joins the data with these rules:
  - **Playlists.** Each playlist has an id that is unique across all
    Installations. A version of a playlist is the name and the full
    ordered list of items, with one `updated_at` time. When the user
    changes a playlist, the Installation starts from the newest version
    in any file, and writes the full new version to its own file, with
    the same playlist id. To add, move or remove an item, the
    Installation writes a full new version. MediaLayer shows the
    version with the newest `updated_at` time. A mark for a removed
    playlist is also a version.
  - **Ratings.** For each track of each Library (found by R16),
    MediaLayer shows the rating with the newest `updated_at` time. A
    mark for a removed rating is also a rating.
  - **Play history and play counts.** Each Installation writes only its
    own plays. MediaLayer shows each play from each file. The play count
    of a track is the number of plays of that track in all the files,
    after the newest reset mark for that track. When the user resets a
    play count, the Installation writes a reset mark with the time to
    its own file.
  - **Times.** The `updated_at` time of a new version or mark is the
    later of two times: the clock time of the device, and one second
    after the newest `updated_at` time that the Installation read for
    that playlist or rating. When two versions have the same time,
    MediaLayer uses the version from the file with the larger
    Installation id. When the clock of a device is wrong, and two
    devices change the same playlist before each device gets the file
    of the other device, MediaLayer can show the older change.
- An Installation updates only the references in its own file. For a
  reference in the file of a different Installation, the Installation
  does the R16 steps each time that the Installation reads the file,
  and writes nothing. When the user accepts a match for such a
  reference, the Installation writes a new version of that playlist or
  rating to its own file.
- The settings show each file in the Personal Folder with its device
  name. MediaLayer never removes the file of a different Installation
  from the Personal Folder. So after the loss of a device, the file of
  that device stays, and each other device continues to show its data.
- When the user selects a different Personal Folder, MediaLayer first
  tells the user two facts: this Installation then joins only the files
  in the new folder, and the Installations that use the old folder do
  not show the data of this Installation. MediaLayer asks: "Copy the
  playlists and ratings from the other devices in the old folder?" If
  the user selects "Yes", the Installation writes the newest version of
  each playlist and each rating to its own file. The Installation does
  not copy play counts or play history from other files.

### The Trash view

**R24. Only Writers have the Trash view.** A Writer shows the item
"Trash" in the sidebar, above the item "Sources". A Reader does not
show the item "Trash", because a Reader cannot use "Restore from Trash"
or "Empty Trash" (Part 3, "Delete, the Trash view and Restore from Trash").

## Part 5. The data

### The Catalog

The Catalog is a SQLite database. The Primary holds the newest Snapshot
of the Catalog. For each change, the
Writer makes a new Snapshot with a new id. MediaLayer copies each
Snapshot to `.medialayer/snapshots/` on each Source (sync.md).

| Contents | Notes |
|---|---|
| Files: file id, path, size, modification time, File Hash (SHA-256), SHA-1, MD5, Audio Hash, format, duration | MediaLayer uses the SHA-1 and the MD5 to match a file on a Proton Drive Source or a Google Drive Source from the listing. So MediaLayer does not read the file. On Proton Drive, the program that uploaded a file recorded the SHA-1 of that file. So MediaLayer trusts a Proton SHA-1 only for a file that MediaLayer uploaded and checked (Part 3, "Check"). |
| File History: each old File Hash, by file id | Rules 8, 15 and 16, R16 |
| Tags and art references | |
| Missing Track marks | Rule 9 |
| Relinks: an old file id and its new file id | Part 3, "Missing Tracks" |
| Deletions Log: path, file id, File History, Audio Hash, tags, art references, time of the delete, device, time of "Empty Trash" | Part 3, "Delete, the Trash view and Restore from Trash" |
| "Not duplicates" marks | R14 |

The Catalog does not hold playlists, ratings, play counts, or facts
about one device. MediaLayer knows the SHA-256 of a file after the Hash
Pass reads the file. Until then, MediaLayer uses the SHA-1 or the MD5
from the listing. When MediaLayer must decide whether to remove or
replace a file, and has no hash, MediaLayer reads the file (Part 3, "Fresh facts").

The Library holds no playlists. No file on a Source holds playlists,
ratings or play counts.

### Records

- `repo.json` on each Source holds the Library id, the name of the
  Primary, the generation, and the list of Sources. A Writer changes the
  list only while the Writer holds the sync lock.
- `member.json` on each Secondary holds three things:
  - the state of that Secondary: "copying", "synced", "paused" or
    "incomplete";
  - the Snapshot that the Secondary holds;
  - the last entry of the Deletions Log that MediaLayer applied to the
    Secondary.
- `settings.json` on each device holds the Installation id, the
  Personal Folder, the sign-ins and the choices of that device.

A Reader can read the Catalog and `repo.json`. So a Reader can see the
list of Sources, the Deletions Log and the names of the devices of the
Writers. A Reader cannot see the sign-ins or other data that only the
device of a Writer holds. A Reader cannot see the Personal Database of
a different Installation, because no Source holds a Personal Database.
An Installation can read the Personal Database of a different
Installation only when the two Installations use the same Personal
Folder (R23).

### Inventories

An Inventory is the file `.medialayer/host/inventory.json.gz` in a
folder. Each row of the Inventory describes one file. Each row holds the
path, the size, the modification time, the inode, the change time, the
File Hash (SHA-256), the SHA-1, the MD5, the Audio Hash, the tags and
the art references. The folder `.medialayer/host/art/` holds the art.

The Inventory also holds two version numbers:
- The **parser version** is the version of the code that reads tags and
  art.
- The **hash version** is the version of the code that makes the Audio
  Hash (today, `audio_hash_version` 3).

### Personal Databases

A Personal Database is a SQLite file in the Personal Folder of its
Installation (R23).
MediaLayer connects each Personal Database in the Personal Folder to the
Catalog, so MediaLayer
can show the data of both databases together. One Personal Database
can hold data for more than one Library.

MediaLayer does not copy a Personal Database to any Source. Each person
who can read a Source can read each file on that Source. So a Personal
Database on a Source would show the playlists, ratings and play counts
of one Installation to each person who can read that Source.

| Contents | Notes |
|---|---|
| Playlists and their items, with a playlist id that is unique across all Installations | Each item is a reference (R16) |
| Ratings, play counts, and the play history (the time of each play) | Each is a reference |
| An `updated_at` time on each playlist and each rating. A mark, with its own `updated_at` time, for each playlist and each rating that the user removed. A reset mark, with its time, for each play count that the user reset | R23 uses these times and marks to join the data of more than one Installation |
| The Installation id and the device name of the Installation that writes the file | R23 |

### How the databases relate

- **An Inventory gives facts to the Catalog.** An Inventory describes
  the files in one folder: the path, size, times, hashes, tags and art
  of each file. The Inventory makes no decisions. The Inventory holds no
  Library id, no file id and no data from the Catalog.
- **The Catalog describes the Library.** A Writer makes the Catalog
  from the listing of the Primary. When the folder of a Source has an
  Inventory, the Writer uses each row that R20 allows for the facts
  about a file in that folder. For each other file, the Writer uses the
  hashes from the listing, or reads the file (Part 5, "The Catalog").
  MediaLayer also uses the Inventory of a Secondary to compare that
  Secondary with the Catalog (scenario S4). So an Inventory only makes
  the work faster. Without an Inventory, the Catalog is the same.
- **The facts go in one direction only.** MediaLayer copies facts from
  an Inventory to the Catalog. MediaLayer never copies data from the
  Catalog to an Inventory. The Host Helper never reads the Catalog
  (Part 6).
- **A Personal Database points to the Catalog.** Each reference in a
  Personal Database holds the Library id, the file id, the File Hash,
  the Audio Hash and the path of a track (R16). MediaLayer finds the track in the Catalog. The Catalog
  never points to a Personal Database.

## Part 6. The Host Helper

The Host Helper runs on the computer that holds a folder. Examples are
a Linux server with systemd, a NAS that runs Docker, and a Mac with
launchd.
The Host Helper reads the folder at the speed of the disk. The Host
Helper is the same program for SMB shares and NFS shares, because the
Host Helper reads its own disk.

The Host Helper does these things:
1. The Host Helper scans the folder when the Host Helper starts, and
   then every 10 minutes. In each scan, the Host Helper reads only the
   files whose size, modification time, inode or change time changed.
2. For each Audio File, the Host Helper writes the tags, the art, the
   Audio Hash and the File Hash to the Inventory. The Host Helper reads each file one
   time to make all of these facts.
3. When the change time of a file changes, the Host Helper removes the
   File Hash of that file from the Inventory. The Host Helper adds the
   File Hash again after the Host Helper reads the file again.
4. When MediaLayer asks for a fresh scan, the Host Helper scans the
   folder and writes an Inventory that is newer than the request.

The Host Helper does not do these things:
- The Host Helper does not write to an Audio File or a Companion File.
  The Host Helper writes no file outside `.medialayer/host/`.
- The Host Helper does not decide which files to copy, replace or
  remove.
- The Host Helper does not need a network port or a password.
- The Host Helper does not read the Catalog.

Why the Host Helper is important: the Server in Part 7 holds 483 GB,
and sends data at 1.5 MB/s. To read all the files over the network
takes about 90 hours. The Host Helper reads all the files on the server
in one or two hours. When Dean adds the Server as a Source, MediaLayer
uses the Inventory to compare the Server with the Library. Then MediaLayer copies over
the network only the files that MediaLayer must copy.

## Part 7. Scenarios

### The names in the scenarios

Dean is the example user. Dean is the owner of the Library. Most
scenarios use Dean's setup. Dean's setup has these Sources and
Installations:

| Name | What it is |
|---|---|
| **Proton** | The Proton Drive folder `Music`. Proton is the Primary. |
| **SSD** | The folder `/Volumes/SSD/Music` on Dean's external SSD. SSD is a Secondary. In this part, "Dean connects the SSD" means that Dean connects the external SSD to Mac 1. |
| **Server** | The folder `/srv/media/music` on Dean's Linux server, 2,000 km away. Server is a Secondary. The Host Helper runs on the server. |
| **Drive** | The Google Drive folder `Family Music`. Drive is a Secondary. Dean shares Drive view-only with Dean's daughters. |
| **Mac 1** | MediaLayer on Dean's Mac. Mac 1 is a Writer. |
| **Mac 2** | MediaLayer on Dean's second Mac. Mac 2 is a Writer when Dean signs in to Proton Drive on Mac 2. |
| **iPhone D** | MediaLayer on the iPhone of one of Dean's daughters. iPhone D is a Reader. |

In Dean's setup, these statements are true unless a scenario says
something different:
- The external SSD is connected to Mac 1.
- Mac 2 is not signed in to Proton Drive, so Mac 2 is not a Writer.
- Each Secondary is Complete.

Each scenario has three parts: the setup (what is true before), the
event, and the result (what MediaLayer does). The last line of each
scenario gives the rules that apply. A scenario with two cases gives a
setup and a result for each case.

### Setting up a Library

**S1. An empty folder is the first Source.**
- Setup: Mac 1 has no Library.
- Event: On Mac 1, Dean adds the empty Proton Drive folder `Music` as a
  Source.
- Result: MediaLayer makes Proton the Primary. MediaLayer makes an empty
  Catalog on Proton.
- Rules: R1.

**S2. A full folder is the first Source.**
- Setup: Sam is a different user. MediaLayer on Sam's Mac has no
  Library. Sam's server has the folder `/srv/music`, with 10,000
  tracks.
- Event: On Sam's Mac, Sam adds the server folder `/srv/music` as a
  Source.
- Result:
  - MediaLayer makes the server folder `/srv/music` the Primary.
  - MediaLayer adds each file in `/srv/music` to a new Catalog.
  - MediaLayer does not move, rename or remove any file in
    `/srv/music`.
- Rules: R1.

**S3. A full disk is the second Source.**
- Setup: Proton is the Primary, and Proton is empty. The SSD has 16,800
  tracks (483 GB). The SSD is not a Source yet.
- Event: On Mac 1, Dean adds the SSD as a Source.
- Result:
  1. MediaLayer on Mac 1 reads the SSD. MediaLayer shows: "16,800 files
     to import, 483 GB." Dean starts the Sync.
  2. MediaLayer uploads each file from the SSD to Proton (rule 18).
     MediaLayer reads the tags of each file during the upload. So
     MediaLayer does not read the files from Proton again for the tags.
  3. After MediaLayer uploads a file, the SSD already has that file at
     its Library Path. MediaLayer copies nothing to the SSD (rule 13).
  4. The upload time depends on the upload speed of Dean's home
     connection: about 11 hours at 100 Mbit/s. If the upload stops,
     MediaLayer continues the upload in the next Sync.
  5. The hash pass reads each file back from Proton and checks the File
     Hash of the file.
- Rules: 13 and 18, Part 3 "Adding a Source" and "Check".

**S4. Dean adds the Server after the Host Helper primed the Server.**
- Setup: Proton is the Primary, and holds the 16,800 tracks from the
  SSD. The Server is not a Source yet. Dean ran the Host Helper on the
  Server before this event. The Server has most of the music that Proton
  holds, with these differences:
  - Some albums on the Server have different tags.
  - Some albums on the Server are in different folders.
  - 200 albums are only on the Server.
  - Some tracks on the Server have the same path as a Library file, but
    are a different rip.
- Event: On Mac 1, Dean adds the Server as a Source.
- Result:
  1. MediaLayer asks the Host Helper for a fresh scan. MediaLayer
     compares the Inventory of the Server with the Catalog. MediaLayer
     shows the number of files for each rule. Dean starts the Sync.
  2. A Server file with the same path and the same bytes as a Library
     file: MediaLayer does nothing (rule 13).
  3. A Server file with the same bytes as a Library file, at a different
     path: MediaLayer moves the Server file to the Library Path. No data
     goes over the network (rule 15).
  4. A Server file with the same path and the same audio as a Library
     file, and different tags: MediaLayer moves the Server file to the
     Trash of the Server. Then MediaLayer copies the Library file to the
     Server (rule 17). This copy goes into the Server, which is the fast
     direction for the Server.
  5. A Server file with the same path as a Library file, and a
     different rip: MediaLayer imports the Server file to Proton as
     `Track (2).flac`. Then MediaLayer replaces the Server file at the
     Library Path with the Library file (rule 17). MediaLayer loses no
     recording.
  6. A Server file at a New Path, with new audio: MediaLayer imports the
     Server file to Proton at 1.5 MB/s (rule 18).
  7. A Server file at a New Path, with the audio of a Library file and
     different tags: MediaLayer imports the Server file. The Server
     file and the Library file are Duplicates (rule 18).
  8. MediaLayer replaces a Server file only with a Library file that
     passed the check (Part 3, "Check").
- Rules: 13, 15, 17 and 18, R19.

The order in which Dean adds Sources is important only for a Source
that already has files when Dean adds that Source. The files of the
first Source that has files become the Library files. So Dean must add
the Source with the better tags first. This statement applies only when
Dean adds a Source. This statement does not apply to "Make Primary"
(R3). After the first Sync of a Secondary, that Secondary has a copy of
each Library file at the Library Path of that Library file. So when
Dean makes that Secondary the Primary, the Library files, their tags
and their paths do not change.

**S5. Dean adds a folder of a different Library.**
- Setup: Proton is the Primary. The external disk folder
  `/Volumes/Old/Music` has its own `.medialayer` folder, for a different
  Library.
- Event: On Mac 1, Dean adds `/Volumes/Old/Music` as a Source.
- Result:
  1. MediaLayer tells Dean that `/Volumes/Old/Music` holds a different
     Library. If a Writer did a Sync of that different Library in the
     last 30 days, MediaLayer also tells Dean that another Writer can
     still use that different Library.
  2. If Dean continues, MediaLayer renames the folder
     `/Volumes/Old/Music/.medialayer` to
     `/Volumes/Old/Music/.medialayer-old-<library id>`. MediaLayer never
     deletes that renamed folder.
  3. MediaLayer then adds `/Volumes/Old/Music` as a Secondary, as in
     scenario S4.
  4. MediaLayer does not import the Catalog of the different Library.
- Rules: 4, Part 3 "Adding a Source".

**S6. Dean adds a folder inside the Primary.**
- Setup: Proton is the Primary.
- Event: On Mac 1, Dean adds the Proton Drive folder `Music/Jazz` as a
  Source. That folder is inside Proton.
- Result: MediaLayer refuses to add the folder, and tells Dean why.
- Rules: Part 3 "Adding a Source".

### Adding music

**S7. Dean adds an album in MediaLayer.**
- Setup: Dean's setup.
- Event: In MediaLayer on Mac 1, Dean adds the album `Blue` from a
  folder on Mac 1.
- Result:
  1. MediaLayer uploads the files of `Blue` to Proton, and adds the
     files to the Catalog.
  2. One minute later, MediaLayer starts a Sync. MediaLayer copies the
     files to the SSD and the Server from the folder on Mac 1, not from
     Proton. MediaLayer also copies the files to Drive.
- Rules: R2, R21.

**S8. Dean adds an album with the Proton Drive app.**
- Setup: Dean's setup.
- Event: Dean uploads the album `Blue` to Proton with the Proton Drive
  web app, not with MediaLayer.
- Result: In the next hourly Sync, MediaLayer finds the new files on
  Proton. When the files are Settled, MediaLayer adds the files to the
  Catalog, and copies the files to the SSD, the Server and Drive.
- Rules: 3 and 12, R21.

**S9. A program on the server saves an album into the Server.**
- Setup: Dean's setup.
- Event: A download program on Dean's server saves 12 files into the
  folder `/srv/media/music/New Album/`.
- Result:
  1. In the next Sync, MediaLayer finds 12 files at New Paths on the
     Server.
  2. MediaLayer waits until the 12 files are Settled.
  3. MediaLayer imports the 12 files to Proton, and copies the 12 files
     to the SSD and Drive.
  4. The activity list shows: "12 files imported from Server."
- Rules: 3 and 18, R22.

**S10. A copy into the Server is not complete.**
- Setup: Dean's setup.
- Event: Dean copies the album `Live` into the Server with `cp` in a
  shell on the server. Two cases follow: the copy is running, or the
  copy stopped halfway.
- Result:
  1. While the copy runs, the files of `Live` are not Settled.
     MediaLayer does nothing with these files.
  2. If the copy stopped, the files become Settled after 2 minutes.
  3. MediaLayer cannot decode a FLAC file that is not complete. So that
     FLAC file is not an Audio File. MediaLayer does not import that FLAC file,
     and shows the file as "not imported" (rule 18).
  4. MediaLayer can still read an MP3 file that is not complete.
     MediaLayer imports that MP3 file as a new Library file. That MP3
     file does not replace a Library file, so MediaLayer loses no data. Dean can delete the MP3
     file in MediaLayer.
- Rules: 3 and 18.

### Editing tags

**S11. Dean retags an album in MediaLayer.**
- Setup: Dean's setup.
- Event: In MediaLayer on Mac 1, Dean changes the album artist of the
  album `Blue`.
- Result:
  1. MediaLayer writes the new tags to the files of `Blue` on Proton,
     and updates the Catalog. MediaLayer adds the old File Hash of each
     file to the File History of that file.
  2. In the next Sync, the SSD, the Server and Drive each have the old
     files at the Library Paths. On each of these Secondaries,
     MediaLayer moves each old file to the Trash of that Secondary.
     Then MediaLayer copies the new file to that Secondary.
- Rules: 11, R2.

**S12. Dean fixes a title on a track that is also on a compilation.**
- Setup: The track `Song` is on the album `Blue`. The same recording is
  on the compilation `Best Of`. The two files have the same Audio Hash
  and the same wrong title, `Sogn`.
- Event: In MediaLayer on Mac 1, Dean changes the title of the track on
  `Blue` from `Sogn` to `Song`.
- Result:
  1. MediaLayer asks: "Also change the title on 1 other track with this
     audio?" MediaLayer gives no default answer, because the two tracks
     are on different albums.
  2. If Dean selects "Yes", MediaLayer changes the title of the track on
     `Best Of` to `Song`. MediaLayer does not change the album name, the
     track number or the cover of `Best Of`, because those fields were
     different from the fields of `Blue` before the edit.
- Rules: R15.

**S13. Dean retags files on the Server with a shell program.**
- Setup: Dean's setup.
- Event: Dean changes the tags of 14 files directly on the Server, with
  a tag program in a shell on the server.
- Result:
  1. In the next Sync, the Server has 14 files that are not the same as
     the Library files at those paths. The 14 files have the same audio
     as the Library files.
  2. MediaLayer moves the 14 Server files to the Trash of the Server,
     and copies the 14 Library files to the Server.
  3. The activity list shows: "Server: MediaLayer replaced 14 files that
     changed outside MediaLayer. MediaLayer moved the changed files to
     the Trash of Server."
  4. To keep the new tags, Dean must make the change in MediaLayer or on
     Proton.
- Rules: 17, R22.

**S14. A tag program on Mac 1 renames and retags files on Proton.**
- Setup: Dean's setup. Mac 1 shows Proton as a folder in the Finder.
- Event: A tag program on Mac 1 renames and retags 20 files on Proton.
- Result:
  1. In the next Sync, 20 paths are gone from Proton, and Proton has 20
     new files. Each new file has the Audio Hash of exactly one file that
     is gone.
  2. MediaLayer treats each pair of files as a move and a retag. Each
     track keeps its file id, so the playlists and ratings of the track
     stay.
  3. On each Secondary, MediaLayer moves each copy to its new path, and
     replaces each copy with the new file.
  4. The Library does not get Duplicates.
- Rules: 8.

**S15. Many files on Proton change outside MediaLayer.**
- Setup: Dean's setup.
- Event: A program rewrites 40 files on Proton, and the audio of the 40
  files changes.
- Result:
  1. MediaLayer counts 40 files with changed audio in 24 hours. The
     limit is 30 files, so MediaLayer pauses before MediaLayer changes
     the Secondaries.
  2. MediaLayer shows the 40 files. Dean selects "Accept the changes" or
     "Restore the old files".
- Rules: 11, Part 3 "When MediaLayer pauses".

### Deleting and losing files

**S16. Dean deletes an album in MediaLayer while the SSD is not
connected.**
- Setup: Dean's setup. The SSD is not connected to Mac 1.
- Event: In MediaLayer on Mac 1, Dean deletes the album `Live`.
- Result:
  1. MediaLayer moves the files of `Live` on Proton to the Trash of
     Proton. MediaLayer adds the files to the Deletions Log.
  2. MediaLayer moves the copies on the Server to the Trash of the
     Server, and the copies on Drive to the Trash of Drive.
  3. MediaLayer shows the SSD as offline.
  4. One month later, Dean connects the SSD. MediaLayer moves each file
     of `Live` on the SSD to the Trash of the SSD, because each of
     these files is a Deleted File. Each copy stays in the Trash of the
     SSD for 30 days, and the Trash view shows the album again.
- Rules: 2, 7 and 16.

**S17. Dean deletes one of two identical files.**
- Setup: Proton has the same bytes at `A/x.flac` and at `B/x.flac`.
  Each Secondary has both files.
- Event: In MediaLayer on Mac 1, Dean deletes `B/x.flac`.
- Result:
  1. MediaLayer moves `B/x.flac` on Proton to the Trash of Proton, and
     adds `B/x.flac` to the Deletions Log.
  2. On each Secondary, `A/x.flac` is the same as the Library file at
     that path. MediaLayer does nothing to `A/x.flac` (rule 13).
  3. On each Secondary, MediaLayer moves `B/x.flac` to the Trash of that
     Secondary (rule 7). Rule 7 looks only at the path `B/x.flac`.
  4. When a Secondary was offline during the delete, MediaLayer finds
     `B/x.flac` there later. `B/x.flac` is a copy of the Library file
     `A/x.flac` at a different path, and the Secondary already has
     `A/x.flac`. So MediaLayer moves `B/x.flac` to the Trash of that
     Secondary (rule 15).
  5. Rule 13 is before rule 16. So MediaLayer never removes `A/x.flac`,
     although `A/x.flac` has the same File Hash as a Deleted File.
- Rules: 7, 13, 15 and 16.

**S18. Dean deletes a file in the Proton Drive web app.**
- Setup: Dean's setup.
- Event: Dean deletes the file `Blue/01 Song.flac` in the Proton Drive
  web app, not in MediaLayer.
- Result:
  1. In the next Sync, the file is gone from Proton, and the file is not
     in the Deletions Log.
  2. MediaLayer finds a file with the same File Hash on the SSD.
     MediaLayer copies that file back to Proton.
  3. The activity list shows: "1 file restored to Proton from SSD."
  4. To delete a file, Dean must delete the file in MediaLayer.
- Rules: 9.

**S19. Dean moves a folder in the Proton Drive web app.**
- Setup: Dean's setup.
- Event: Dean moves the folder `Blue` into the folder `Jazz` in the
  Proton Drive web app.
- Result:
  1. In the next Sync, the old paths are gone from Proton, and the same
     File Hashes are at new paths on Proton.
  2. MediaLayer treats these changes as moves. Each track keeps its file
     id.
  3. MediaLayer moves the files on each Secondary to the new paths. No
     data goes over the network.
- Rules: 8.

**S20. A person empties Proton by mistake.**
- Setup: Dean's setup. The Catalog has 16,800 files.
- Event: A person removes all the files from the Proton Drive folder
  `Music`.
- Result:
  1. The listing of Proton has 0 files.
  2. MediaLayer stops the Sync and shows: "Proton has far fewer files
     than the Library. MediaLayer changed nothing." MediaLayer shows
     the action "Restore the Library to the Primary" for the SSD, the
     Server and Drive.
  3. MediaLayer does not start the restore until Dean selects that
     action, because the cause can be a wrong folder or a bad listing.
- Rules: 1, Part 3 "When the Primary looks wrong".

**S21. Proton has an outage during a listing.**
- Setup: Dean's setup.
- Event: The listing of Proton stops halfway because of an outage.
- Result: MediaLayer stops the Sync and changes nothing. The next Sync
  tries again.
- Rules: 1.

**S22. A file is gone from Proton, and only the SSD has a copy.**
- Setup: Dean's setup. The SSD is not connected.
- Event: The file `Blue/02 Rain.flac` is gone from Proton. The Server,
  Drive, and the Trashes of Proton, the Server and Drive do not have the
  file.
- Result:
  1. MediaLayer looks on the Server, on Drive and in each Trash that
     MediaLayer can reach. MediaLayer does not find the file.
  2. MediaLayer makes the track a Missing Track. The playlists and
     ratings of the track stay.
  3. One week later, Dean connects the SSD. MediaLayer finds a file with
     that File Hash on the SSD, and restores the file to Proton with the same file
     id.
- Rules: 9 and 14, Part 3 "Missing Tracks".

**S23. A file is gone from Proton, and the Server has a retagged copy
at the same path.**
- Setup: Dean's setup. The file `Blue/02 Rain.flac` is gone from Proton
  and from all other Sources and Trashes, with one exception. The
  Server has a file `Blue/02 Rain.flac` with the same audio and
  different tags.
- Event: A Sync runs.
- Result:
  1. The File Hash of the Server file is not in the File History of the
     Missing Track. MediaLayer does not replace or remove the Server
     file (rule 14).
  2. MediaLayer asks Dean: "Server has a file with the audio of this
     track at the same path. Restore that file?"
- Rules: 14.

**S24. The 30 days end for the only copy of a Missing Track.**
- Setup: The track `Rain` is a Missing Track. The only copy of `Rain`
  is in the Trash of the SSD. The SSD is not connected.
- Event: The 30 days of that copy in the Trash end.
- Result: MediaLayer does not delete the copy from the Trash of the SSD,
  because the File Hash of the copy is in the File History of a Missing
  Track. When Dean connects the
  SSD, MediaLayer restores the copy to Proton.
- Rules: 4, Part 3 "Delete, the Trash view and Restore from Trash".

**S25. A Library file has the Audio Hash of a Missing Track.**
- Setup: The track `Rain` on the album `Blue` is a Missing Track. The
  Library has the track `Rain` on the compilation `Best Of`, with the
  same Audio Hash.
- Event: A Sync runs.
- Result: MediaLayer shows: "This track is missing. Another file has the
  same audio. Relink the missing track to that file?" Dean decides.
- Rules: Part 3 "Missing Tracks".

**S26. Dean picks a keeper, and an old copy appears later.**
- Setup: The Library has two Duplicates of `Rain`: file A and file B.
  Dean picks file A as the keeper, so MediaLayer deletes file B.
- Event: One month later, Dean copies an old folder into the Server.
  The old folder has a file with the same bytes as file B, at a New
  Path.
- Result:
  1. The File Hash of that file is in the File History of file B, and
     file B is in the Deletions Log. So that file is a Deleted File.
  2. MediaLayer moves that file to the Trash of the Server, with the
     reason "Deleted in MediaLayer" (rule 16).
  3. A file with different bytes and the same audio as file B is not a
     Deleted File. MediaLayer imports such a file, as a Duplicate of
     file A (rule 18). Then MediaLayer shows "Pick a keeper" again.
- Rules: 16 and 18.

**S27. Dean puts a Deleted File back into the Server by hand.**
- Setup: Dean deleted the file `Live/01 Intro.flac` in MediaLayer on
  1 December 2026.
- Event: Dean copies `Live/01 Intro.flac` from a backup into the Server
  folder by hand.
- Result:
  1. The file is a Deleted File. MediaLayer moves the file to the Trash
     of the Server again.
  2. MediaLayer shows: "You deleted this file in MediaLayer on
     2026-12-01. To get the file back, use Restore in the Trash view."
  3. "Restore from Trash" puts the file back on Proton from a Trash that
     has the file, and removes the file from the Deletions Log.
  4. If Dean copies the file to Proton instead of the Server, the file
     is a new Library file (rule 12). MediaLayer removes the file from
     the Deletions Log.
- Rules: 12 and 16, Part 3 "Delete, the Trash view and Restore from Trash".

**S28. The SSD comes back after two retags and a move.**
- Setup: The SSD has the file `Blue/02 Rain.flac`. The SSD is not
  connected.
- Event: While the SSD is not connected, Dean retags the track `Rain`
  (`Blue/02 Rain.flac`) two times in MediaLayer on Mac 1. Then Dean
  moves the track to `Jazz/Blue/02 Rain.flac` in MediaLayer.
  Then Dean connects the SSD.
- Result:
  1. The SSD file is at the old path, with the oldest File Hash. That
     File Hash is in the File History of `Rain`.
  2. MediaLayer moves the SSD file to `Jazz/Blue/02 Rain.flac`, and
     replaces the SSD file with the current Library file.
  3. MediaLayer does not import the SSD file. The Library does not get a
     Duplicate.
- Rules: 15.

### Damage and attacks

**S29. Ransomware encrypts and renames the music on the Server.**
- Setup: Dean's setup.
- Event: Ransomware on the server encrypts each file in the Server, and renames each file to `<name>.flac.locked`.
- Result:
  1. The Library Paths on the Server are now empty. MediaLayer copies
     the Library files back to the Server (rule 12).
  2. The `.locked` files are at New Paths, and are not Audio Files.
     MediaLayer does not import the `.locked` files, and shows the
     `.locked` files as "not imported" (rule 18).
  3. If the ransomware keeps the names, the encrypted files at the
     Library Paths are different files. MediaLayer moves the encrypted
     files to the Trash of the Server, and copies the Library files to
     the Server (rule 17).
- Rules: 12, 17 and 18.

**S30. A program writes 2,000 new Audio Files into the Server in one
day.**
- Setup: Dean's setup. The first Sync of the Server is complete.
- Event: A program writes 2,000 new Audio Files into the Server in one
  day.
- Result: MediaLayer imports 100 files. Then MediaLayer stops the
  imports from the Server and asks Dean.
- Rules: 18, Part 3 "When MediaLayer pauses".

**S31. A FLAC file on Proton becomes damaged.**
- Setup: Dean's setup.
- Event: The file `Blue/03 Sun.flac` on Proton changes, and the file
  does not decode now.
- Result: MediaLayer moves the damaged file to the Trash of Proton, and
  restores a good copy to Proton from the SSD.
- Rules: 10.

**S32. A FLAC file on Proton becomes damaged, and no Secondary has a
good copy.**
- Setup: Only Proton has the file `Blue/04 Moon.flac`.
- Event: The file `Blue/04 Moon.flac` on Proton changes, and the file
  does not decode now.
- Result: MediaLayer keeps the damaged file on Proton, and marks the
  track as damaged. MediaLayer does not move the only copy to the Trash.
- Rules: 10.

**S33. A person changes a cover image on Drive.**
- Setup: Dean's setup. A person has edit access to Drive by mistake.
- Event: The person replaces `Blue/cover.jpg` on Drive with a different
  image.
- Result: The file at the Library Path `Blue/cover.jpg` on Drive is a
  different file. MediaLayer moves that file to the Trash of Drive, and
  copies the Library file `Blue/cover.jpg` to Drive.
- Rules: 17.

### More than one Writer

**S34. Dean sets up Mac 2.**
- Setup: Dean's setup. Dean's second Mac does not have MediaLayer.
- Event: Dean installs MediaLayer on the second Mac, and signs in to
  Proton Drive on Mac 2.
- Result:
  1. Mac 2 opens the Library from Proton. Mac 2 is a Writer.
  2. Mac 2 reads the list of Sources from `repo.json`, and asks Dean to
     sign in to each Source that needs a sign-in.
  3. If Dean does not sign in to the Server on Mac 2, Mac 2 skips the
     Server. Mac 1 does the Sync of the Server. Mac 2 shows the Server as "not
     reachable from this device".
- Rules: R6, R8.

**S35. Mac 1 and Mac 2 make changes at the same time.**
- Setup: Dean's setup. Mac 2 is a second Writer.
- Event: Dean retags the album `Blue` on Mac 1. At the same time, Dean
  retags the track `Blue/01 Song.flac` on Mac 2.
- Result:
  1. Mac 1 holds the sync lock, and writes the change from Mac 1. Mac 2
     waits.
  2. Mac 2 gets the newest Snapshot. The track `Blue/01 Song.flac`
     changed after Mac 2 read the track. Mac 2 shows the two sets of
     tags, and asks Dean which set to keep.
- Rules: 5, Part 3 "One Writer at a time".

**S36. Mac 1 imports for a long time while Dean edits a tag on Mac 2.**
- Setup: Mac 2 is a second Writer. Mac 1 does the first import of the
  SSD (scenario S3). The import takes 11 hours.
- Event: Dean edits a tag on Mac 2.
- Result: Within 10 minutes, Mac 1 releases the sync lock. Mac 2 writes
  the change from Mac 2. Then Mac 1 takes the sync lock again and
  continues the import.
- Rules: R11.

**S37. Dean makes the SSD the Primary while Mac 2 is off.**
- Setup: Dean's setup. Mac 2 is a second Writer. Mac 2 is off.
- Event: On Mac 1, Dean selects "Make Primary" for the SSD.
- Result:
  1. Before the change, MediaLayer warns Dean: "Mac 2 has no access to
     SSD. Mac 2 will become a Reader."
  2. MediaLayer does a Sync. Then MediaLayer makes the SSD the Primary, and
     writes the new `repo.json` to the SSD and to Proton.
  3. When Mac 2 starts, Mac 2 reads the `repo.json` of Proton and finds
     the change. Mac 2 cannot reach the SSD, because the SSD is connected
     to Mac 1 only. So Mac 2 becomes a Reader.
- Rules: R3.

**S38. "Make Primary" fails because the old Primary is full.**
- Setup: Dean's setup. Proton is full.
- Event: On Mac 1, Dean selects "Make Primary" for the Server.
- Result: Proton refuses the new `repo.json`. MediaLayer cancels the
  change, and Proton stays the Primary. MediaLayer tells Dean to make
  space on Proton and try again. So two Writers never use two different
  Primaries.
- Rules: R3.

**S39. The Proton Drive service closes Dean's account.**
- Setup: Dean's setup. Mac 2 is a second Writer.
- Event: The Proton Drive service closes Dean's account. MediaLayer
  cannot list Proton.
- Result:
  1. MediaLayer stops each Sync (rule 1).
  2. Dean selects "Replace the lost Primary" on Mac 1, and selects the
     SSD. The SSD is Complete. MediaLayer makes the SSD the Primary,
     increases the Generation, and writes the new `repo.json` to the
     SSD, the Server and Drive.
  3. Mac 2 cannot reach Proton. Mac 2 finds the newer Generation on the
     Server, and asks Dean before Mac 2 uses the new Primary.
- Rules: 1, R4.

**S40. Dean loses Mac 1.**
- Setup: Dean's setup. Each Source holds the full Library and the
  Catalog.
- Event: Dean loses Mac 1. Dean installs MediaLayer on a new Mac. Dean
  connects the external SSD to the new Mac, opens the Library from the
  SSD, and signs in to Proton Drive on the new Mac.
- Case 1:
  - Setup: The Personal Folder of Mac 1 is the iCloud Drive folder
    `MediaLayer Personal`.
  - Result: Before the new Mac opens the Library, the new Mac asks for
    a Personal Folder. Dean selects `MediaLayer Personal`. Then
    MediaLayer on the new Mac opens the Library, and is a Writer. The
    new Mac reads the file of Mac 1 in that folder, and shows the
    playlists, ratings, play counts and play history that iCloud Drive
    kept before Dean lost Mac 1. The new Mac writes each new change to
    its own file. The file of Mac 1 stays in the folder.
- Case 2:
  - Setup: The Personal Folder of Mac 1 is a folder on the disk of
    Mac 1.
  - Result: The new Mac asks for a Personal Folder, and Dean selects a
    folder. MediaLayer on the new Mac opens the Library, and is a
    Writer. Dean loses the playlists, ratings and play counts of Mac 1.
    The Library does not change.
- Rules: R6, R12, R13, R23.

**S41. Mac 1 cannot reach Proton.**
- Setup: Dean's setup.
- Event: Mac 1 cannot reach Proton.
- Result:
  1. Mac 1 plays music from the SSD or the Server. Mac 1 does not edit,
     import or delete.
  2. Mac 1 shows the state of each Source.
  3. When Mac 1 can reach Proton again, Mac 1 starts a Sync.
- Rules: R10.

### Readers

**S42. Dean's daughter opens Drive.**
- Setup: Dean's setup. Dean shares Drive view-only with Dean's daughters.
- Event: Dean's daughter installs MediaLayer on iPhone D, and opens
  Drive.
- Result:
  1. iPhone D asks: "Where should MediaLayer keep your playlists, play
     history and play counts?" Dean's daughter selects the folder
     `MediaLayer` in her own iCloud Drive.
  2. iPhone D cannot write to Proton, so iPhone D is a Reader.
  3. On iPhone D, Dean's daughter can browse, play and keep albums
     offline. Dean's daughter can make playlists and rate tracks.
     MediaLayer on iPhone D counts the plays. iPhone D keeps all this
     data in its Personal Database, in the folder `MediaLayer`.
  4. iPhone D does not show the playlists, ratings or play counts of
     Dean, because Dean and Dean's daughter use different Personal
     Folders. Dean does not see the data of Dean's daughter.
  5. iPhone D writes nothing to Drive.
  6. Later, Dean's daughter installs MediaLayer on her iPad, and selects
     the same folder `MediaLayer`. MediaLayer on the iPad reads the file
     of iPhone D, and shows the playlists, ratings and play counts from
     iPhone D. When Dean's daughter changes a playlist on the iPad, the
     iPad writes the new version to the file of the iPad. After iCloud
     Drive copies that file to iPhone D, iPhone D shows the change. Each
     device shows the play counts of the two devices together.
- Rules: 5, R9, R23.

**S43. Dean deletes a track that is in a playlist on iPhone D.**
- Setup: The playlist `Road Trip` on iPhone D has the track `Rain`.
- Event: Dean deletes `Rain` in MediaLayer on Mac 1.
- Result:
  1. The next Snapshot on iPhone D does not have `Rain`. The playlist
     `Road Trip` keeps the item, and shows the item as "not available".
  2. If Dean uses "Restore from Trash" for `Rain`, iPhone D finds `Rain` again by its file
     id.
- Rules: R13, R16.

**S44. Dean retags a track that has a rating on iPhone D.**
- Setup: Dean's daughter gave the track `Rain` five stars on iPhone D.
- Event: Dean retags `Rain` in MediaLayer on Mac 1.
- Result: The file id of `Rain` does not change, so the rating stays on
  `Rain`. iPhone D updates the reference with the new File Hash and
  path.
- Rules: R16.

**S45. Dean's daughter has edit access to Drive by mistake.**
- Setup: Dean shared Drive with edit access by mistake.
- Event: Dean's daughter adds the file `My Song.mp3` to Drive on the
  Google Drive web site.
- Result:
  1. iPhone D is still a Reader, because iPhone D cannot write to
     Proton. MediaLayer on iPhone D refuses each write.
  2. In the next Sync on Mac 1, `My Song.mp3` is at a New Path on Drive.
     MediaLayer turned off imports for Drive, because Dean shares Drive
     (Part 8, question 1). So MediaLayer shows `My Song.mp3` as "not imported".
  3. If Dean selects "Make Primary" for Drive, MediaLayer warns Dean that
     other people can write to Drive.
- Rules: 5 and 18, R3.

**S46. Mac 1 copies to Drive while Dean's daughter opens Drive.**
- Setup: Dean's setup.
- Event: Mac 1 does a Sync and copies files to Drive. At that time,
  Dean's daughter opens Drive on iPhone D.
- Result: iPhone D finds the state "copying" in the `member.json` of
  Drive. iPhone D keeps its current Snapshot, and tries again later.
- Rules: 5, Part 5 "Records".

**S47. Dean stops the share of Drive.**
- Setup: Dean's setup.
- Event: Dean stops the share of Drive with Dean's daughters.
- Result: iPhone D cannot open the Library. iPhone D keeps its Personal
  Database, and shows that the Library is not available.
- Rules: R13.

**S48. Dean's daughter opens a second Library.**
- Setup: iPhone D has the Library on Drive. A friend shares a second
  Library with Dean's daughter.
- Event: Dean's daughter opens the second Library on iPhone D.
- Result: Each reference in the Personal Database of iPhone D holds its
  Library id. So the playlists of the two Libraries stay apart.
- Rules: R16.

### The Host Helper

**S49. The Host Helper stops, and the Inventory becomes old.**
- Setup: Dean's setup. The Host Helper on the server stopped two days
  ago.
- Event: A Sync runs.
- Result: MediaLayer uses only the Inventory rows that match the
  listing that MediaLayer made of the Server. For the other files,
  MediaLayer reads the files on the Server over the network. The Sync
  is slower. MediaLayer makes no other change.
- Rules: R17, R20.

**S50. The Host Helper has a different parser version.**
- Setup: Dean's setup. The Host Helper on the server is an older
  version, with a different parser version.
- Event: A Sync runs.
- Result: MediaLayer does not use the tags and art from the Inventory.
  MediaLayer reads the headers of the files over the network. If the
  hash version is the same, MediaLayer still uses the hashes from the
  Inventory.
- Rules: R20.

### Names and Sources

**S51. Two names are different only in the case of letters.**
- Case 1:
  - Setup: Sam's server folder `/srv/music` is the Primary. Sam's
    server does not ignore case. `/srv/music` has `Track.flac` and
    `track.flac`. The folder `/Volumes/Sam/Music` on Sam's external disk
    is a Secondary. The external disk ignores case.
  - Result: MediaLayer asks Sam to rename one of the two files in
    `/srv/music`. Until Sam renames the file, MediaLayer shows
    `/Volumes/Sam/Music` as "incomplete".
- Case 2:
  - Setup: Dean's setup. Proton ignores case. The Library has
    `Track.flac`. The Server does not ignore case. The Server has
    `Track.flac` and `track.flac`.
  - Result: The Server file `Track.flac` is at the Library Path. The
    Server file `track.flac` is at a New Path. MediaLayer applies rules
    13 to 18 to `track.flac`, as to any other file. If MediaLayer
    imports `track.flac`, MediaLayer gives the imported file on Proton a
    name with a suffix.
- Rules: Part 1 "The path model", statements 6 and 7.

**S52. Proton has the same bytes at two paths.**
- Setup: Proton has the same bytes at `A/x.flac` and `B/x.flac`.
- Event: A Sync runs.
- Result: Both files are Library files (rule 12). MediaLayer shows the
  two files together as Duplicates. MediaLayer does not remove either
  file. Dean can pick a keeper.
- Rules: 12, R14.

**S53. Dean removes the Server as a Source.**
- Setup: Dean's setup.
- Event: On Mac 1, Dean removes the Server from the Library.
- Result:
  1. MediaLayer stops the Sync of the Server, and removes the Server from
     the list of Sources. MediaLayer does not remove any file from the
     Server.
  2. If Dean adds the Server again later, MediaLayer handles the Server
     as a new Source (scenario S4).
- Rules: R5.

**S54. A person deletes the `.medialayer` folder on Proton.**
- Setup: Dean's setup.
- Event: A person deletes the folder `Music/.medialayer` on Proton.
- Result: MediaLayer stops the Sync (rule 1). MediaLayer offers to make
  the folder `Music/.medialayer` on Proton again from the newest
  Snapshot on a Secondary.
- Rules: 1.

### Paths

**S55. Dean copies a file into the SSD, and Proton already has the
file at a different path.**
- Setup: Dean's setup. Proton has the file `Blue/01 Song.flac`. The SSD
  has the same file at `Blue/01 Song.flac`.
- Event: Dean copies the same file, with the same bytes, into the SSD
  at `Favourites/Song.flac`, with the Finder.
- Result:
  1. In the next Sync, `Favourites/Song.flac` is at a New Path on the
     SSD. The File Hash of `Favourites/Song.flac` is the File Hash of the
     Library file `Blue/01 Song.flac`.
  2. MediaLayer does not import `Favourites/Song.flac`. Proton does not
     get a second copy at `Favourites/Song.flac` (rule 15, before rule
     18).
  3. The SSD already has the Library file at `Blue/01 Song.flac`. So
     MediaLayer moves `Favourites/Song.flac` to the Trash of the SSD.
  4. The activity list shows: "SSD: `Favourites/Song.flac` is already in
     the Library at `Blue/01 Song.flac`. MediaLayer moved the copy to the
     Trash of SSD."
  5. To keep the file at two paths, Dean must copy the file to
     `Favourites/Song.flac` on Proton. To group tracks without a second
     copy, Dean can make a playlist.
- Rules: 15, Part 1 "The path model", statement 4.

**S56. Dean copies a file into the SSD that has the same audio as a
Library file, and different tags.**
- Setup: Dean's setup. Proton has the file `Blue/01 Song.flac`.
- Event: Dean copies a retagged copy of `Blue/01 Song.flac` into the SSD
  at `Favourites/Song.flac`. The retagged copy has the same Audio Hash
  as `Blue/01 Song.flac`, and a different File Hash. Then a Sync runs.
- Result:
  1. The File Hash of `Favourites/Song.flac` is not in the File History
     of a Library file, so rule 15 does not match.
     `Favourites/Song.flac` is at a New Path (rule 18).
  2. MediaLayer imports `Favourites/Song.flac` to Proton at
     `Favourites/Song.flac`, and copies the file to the Server and Drive.
  3. `Favourites/Song.flac` and `Blue/01 Song.flac` are Duplicates.
     MediaLayer shows "Pick a keeper".
- Rules: 18, R14.

**S57. Dean reorganises the folders on the SSD.**
- Setup: Dean's setup. The SSD has each Library file at its Library
  Path.
- Event: Dean renames the folder `Blue` on the SSD to `Joni Mitchell -
  Blue`, with the Finder. Then a Sync runs.
- Result:
  1. The files in `Joni Mitchell - Blue` on the SSD have the File Hashes
     of the Library files in `Blue`. The SSD does not have these Library
     files at their Library Paths.
  2. MediaLayer moves each file back to its Library Path in `Blue` on
     the SSD (rule 15). No data goes over the network.
  3. To keep the new name, Dean must rename the folder on Proton or in
     MediaLayer. Then MediaLayer moves the files on each Secondary
     (rule 8).
- Rules: 15, Part 1 "The path model", statement 5.

**S58. A tool writes a name on the Server in a different Unicode form.**
- Setup: Dean's setup. Proton has the file `Café/01 Intro.flac`, with
  the one character `é`. The Server has a copy at the same path.
- Event: A tool on Dean's server renames the folder `Café` on the
  Server to the form with `e` and a separate accent. Then a Sync runs.
- Result: The two names are the same path in NFC form. MediaLayer treats
  the Server file as the file at the Library Path (rule 13). MediaLayer
  does not rename the file, and does not copy the file again.
- Rules: 13, Part 1 "The path model", statement 6.

**S59. The Server cannot hold a Library Path.**
- Setup: Dean's setup. Proton has the file `AC:DC/Back in Black.flac`.
  In this scenario, Mac 1 reaches the Server through an SMB share. The
  SMB share refuses the character `:`.
- Event: A Sync runs.
- Result:
  1. MediaLayer cannot write `AC:DC/Back in Black.flac` to the Server.
     MediaLayer does not write the file to the Server with a different
     name.
  2. MediaLayer shows the Server as "incomplete", and shows: "Server
     cannot hold 1 path. Rename `AC:DC` in the Library."
  3. Dean renames the folder to `AC-DC` in MediaLayer. In the next Sync,
     MediaLayer moves the copies on the SSD and Drive to `AC-DC` (rule
     8). MediaLayer copies the file to the Server at
     `AC-DC/Back in Black.flac` (rule 12). Then MediaLayer shows the
     Server as "synced".
- Rules: 8 and 12, Part 1 "The path model", statement 7.

**S60. Proton cannot hold the path of a file that MediaLayer imports.**
- Setup: Dean's setup. The Server has the file `What?/01 Intro.flac` at
  a New Path. No Library file has the File Hash of that file. Proton
  refuses the character `?`.
- Event: A Sync runs.
- Result:
  1. MediaLayer imports the file to Proton at `What_/01 Intro.flac`.
     MediaLayer shows the two paths to Dean.
  2. The Server file `What?/01 Intro.flac` is now a copy of a Library
     file, at a different path. The Server does not have the file at
     `What_/01 Intro.flac`. So MediaLayer moves the Server file to
     `What_/01 Intro.flac` (rule 15).
- Rules: 15 and 18, Part 1 "The path model", statement 7.

**S61. Dean changes only the case of a folder name on Proton.**
- Setup: Dean's setup. The Library has the folder `blue`. The SSD
  ignores case. The Server and Drive do not ignore case.
- Event: Dean renames the folder `blue` to `Blue` in the Proton Drive
  web app. Then a Sync runs.
- Result:
  1. On the Primary, `blue` and `Blue` are different names. So the
     files moved from `blue` to `Blue`.
  2. MediaLayer renames the folder to `Blue` on the SSD, on the Server
     and on Drive (rule 8). No data goes over the network.
- Rules: 8, Part 1 "The path model", statement 7.

### Delete and the Trash view

**S62. Dean deletes an album, and finds the album in the Trash view.**
- Setup: Dean's setup. The Library has the album `Live` by the artist
  `The Band`, with 10 tracks.
- Event: On Mac 1, Dean selects the album `Live`, and selects "Delete".
- Result:
  1. MediaLayer does not ask for a confirmation. MediaLayer moves the 10
     files on Proton to the Trash of Proton, removes the 10 tracks from
     the Catalog, and adds 10 entries to the Deletions Log.
  2. The Library views do not show the album `Live`.
  3. Dean selects "Trash" in the sidebar, and then the artist
     `The Band`. The Trash view shows the album `Live`, with "Deleted
     2026-11-28, 30 days left".
  4. In the next Sync, MediaLayer moves the copies on the SSD, the
     Server and Drive to the Trash of each Secondary.
- Rules: 7, Part 3 "Delete, the Trash view and Restore from Trash".

**S63. Dean restores an album after one Secondary was offline.**
- Setup: Dean deleted the album `Live` 10 days ago. The SSD was not
  connected then. The Server and Drive have the files of `Live` in
  their Trashes. The SSD has the files of `Live` at the old paths.
- Event: Dean connects the SSD. The connection starts a Sync (R21).
  After that Sync, Dean selects the album `Live` in the Trash view, and
  selects "Restore".
- Result:
  1. In the Sync, MediaLayer moves the files of `Live` on the SSD to the
     Trash of the SSD (rule 16).
  2. "Restore from Trash" moves the 10 files from the Trash of Proton
     back to the old paths on Proton. MediaLayer adds the 10 tracks to
     the Catalog again with the same file ids, and removes the 10
     entries from the Deletions Log.
  3. In the next Sync, MediaLayer moves the files from the Trash of the
     SSD, the Server and Drive back to the old paths on each of these
     Secondaries (rule 12). No data goes over the network.
  4. The playlist `Road Trip` on iPhone D shows the tracks of `Live`
     again (R16).
- Rules: 12 and 16, R16, R21, Part 3 "Delete, the Trash view and
  Restore from Trash".

**S64. Dean restores a track, and the path is not free now.**
- Setup: Dean deleted `Blue/01 Song.flac`. Later, Dean added a
  different file at `Blue/01 Song.flac`.
- Event: Dean selects the deleted track in the Trash view, and selects
  "Restore".
- Result: MediaLayer restores the file to `Blue/01 Song (2).flac` on
  Proton. MediaLayer tells Dean the new path. In the next Sync,
  MediaLayer puts the file at `Blue/01 Song (2).flac` on each Secondary.
- Rules: 12, Part 3 "Delete, the Trash view and Restore from Trash".

**S65. Dean uses "Empty Trash" while the SSD is offline.**
- Setup: Dean's setup. The Trash view shows 40 tracks. The Trash of the
  SSD has copies of these tracks. The SSD is not connected.
- Event: Dean selects "Empty Trash".
- Result:
  1. MediaLayer lists Proton and applies rules 1 and 9. Nothing is
     wrong.
  2. MediaLayer asks: "Delete 40 tracks permanently from each Source?
     You cannot undo this." Dean confirms.
  3. MediaLayer records the time of "Empty Trash" in the 40 entries.
     MediaLayer deletes the copies in the Trashes of Proton, the Server
     and Drive permanently. The Trash view is empty.
  4. When Dean connects the SSD, MediaLayer deletes the copies in the
     Trash of the SSD permanently, because MediaLayer moved these
     copies to that Trash before the time of "Empty Trash".
  5. The 40 entries stay in the Deletions Log. So a copy of one of these
     files that appears later goes to a Trash again (rule 16).
- Rules: 1, 9 and 16, Part 3 "Delete, the Trash view and Restore from
  Trash".

**S66. The 30 days end for a deleted album.**
- Setup: Dean deleted the album `Live` 30 days ago. Each Source was
  online at that time. The Trash view shows "0 days left".
- Event: A Sync runs.
- Result: MediaLayer deletes the files of `Live` from the Trash of each
  Source permanently. The activity list shows the deletes. The Trash
  view does not show the album `Live`. MediaLayer does not delete a file
  whose File Hash is in the File History of a Missing Track.
- Rules: 4, R22, Part 3 "Delete, the Trash view and Restore from
  Trash".

**S67. Dean's daughter does not see the Trash view.**
- Setup: Dean's setup. Dean deleted the album `Live`.
- Event: Dean's daughter opens MediaLayer on iPhone D.
- Result: iPhone D is a Reader, so iPhone D does not show the item
  "Trash" in the sidebar. iPhone D does not show the album `Live`.
- Rules: R24.

## Part 8. Open questions and decisions

1. **Imports from a shared Secondary.** Recommendation: imports are off
   for a Secondary that a Writer shares with Readers. Imports are on for
   all other Secondaries. A Writer can change this setting for each
   Secondary.
2. **"Far fewer files".** Recommendation: MediaLayer stops when the
   listing of the Primary has at least 10% fewer files than the Catalog,
   or at least 500 fewer files. MediaLayer uses the smaller of the two
   numbers. When MediaLayer stops, the user can select "This is correct,
   continue".
   Then MediaLayer applies rule 9 to each file that is gone.
3. **Edits while the Primary is not reachable.** Recommendation:
   MediaLayer refuses these edits (R10). The other choice is a queue of
   edits that MediaLayer writes later. A queue needs rules for
   conflicts.
4. **Shared playlists.** Decided: the Library holds no playlists. Each
   playlist is in the Personal Databases in one Personal Folder (R23).
5. **Import limit.** Recommendation: 100 files in one day for each
   Secondary, after the first Sync of that Secondary.
6. **Trash and storage space.** The Trash of each Source uses space on
   that Source for 30 days. Recommendation: MediaLayer shows the size of
   each Trash in the Trash view. "Empty Trash" (Part 3, "Delete, the
   Trash view and Restore from Trash") frees the space of the deleted
   tracks. Other files in a Trash stay for their 30 days. When a
   Source is full, MediaLayer stops the Sync of that Source and shows a
   message.
7. **What Readers can see.** A Reader can read the list of Sources, the
   Deletions Log and the names of the devices of the Writers.
   Recommendation: Dean accepts that a Reader can read this data. To
   hide this data, MediaLayer must put a smaller copy of the Catalog on a
   shared Secondary.
8. **The order of the principles.** "No surprises" is the last
   principle, after "The Primary is the Library". So MediaLayer replaces
   a changed file on a Secondary, even when the replacement surprises
   the user. Recommendation: keep this order. The other choice is to put
   "No surprises" second. Then MediaLayer asks before MediaLayer
   replaces a changed file on a Secondary.
9. **One Personal Folder on two devices.** Decided: each Installation
   that uses the same Personal Folder reads the files of the other
   Installations, and joins the data (R23).

## Part 9. Decisions made while building

The engine is in `internal/library` (planner, executor, driver, Catalog
database, Trash actions, references), `internal/personal` (Personal
Databases) and `internal/core/host*.go` (the Host Helper). These are the
places where the rules above did not decide, or where the code does
something more exact than the text. Each one is tested.

**Paths and names**
1. A Secondary that cannot hold a Library Path (a name too long, a
   character it refuses, a Windows name ending in a space or a dot) is
   incomplete. MediaLayer does not rename the file on that Secondary.
2. When two names on a Secondary are the same after case folding or
   NFC, and neither one is byte for byte the Library Path, the Secondary
   is incomplete for that path. MediaLayer does not guess which file is
   the copy.
3. An import that clashes on the Primary is keyed with the Primary's own
   rules, so a case-only clash on Proton gets a suffix ` (2)`, ` (3)`
   before the extension.
4. Temporary files are under `.medialayer/tmp/`, never next to the
   music, so a listing never shows half a file at a Library Path.

**Which folder is a Secondary (rule 2)**
4a. The first Sync of a Secondary writes `.medialayer/repo.json` with
    the Library id. After that, a folder with no `.medialayer` (an empty
    mount point, another disk with the same name) or with the
    `.medialayer` of another Library is offline: MediaLayer reads nothing
    from it (no restore, no copy, no Trash copy in the Trash view) and
    writes nothing to it (no purge).

**Matching files**
5. Rules 15 and 16 match an older version of a track only when it has
   the same Audio Hash as the current version (a retag). An older
   version with other audio (a replaced recording) counts only at the
   track's own path. This keeps rule 16 from deleting a different
   recording.
6. When a file must be copied for a track, MediaLayer prefers a copy of
   the current version, then the Source with the best rank, then a file
   that is not in a Trash.
7. A file whose hash is in the Deletions Log comes back to the Catalog
   with its old file id and history (rule 12), and the Deletions Log
   entry goes, so references and play counts follow it.
8. A Missing Track does not own its path. A new file at that path is a
   new track, unless it is the Missing Track's own file (then the track
   comes back). When rule 9 finds a copy of the Missing Track, the copy
   never goes over a file on the Primary: it takes the path with a
   suffix. When the file at the Missing Track's path is not Settled,
   rule 9 waits, because the file may be the track's own file put back;
   a copy of the Missing Track on a Secondary is kept, never imported.
   A copy that is byte for byte the track's current version is restored
   even when it does not decode; an older version must decode.
   MediaLayer reads a copy of a Missing lossless track whose decode it
   does not know, so rule 9 can use it. A copy that rule 9 can use is
   kept on a Secondary, also at another track's Library Path, until the
   track is restored, relinked or deleted; one it can't use is treated
   as any other file (and its Trash copy is kept while the track is
   Missing).
8a. Rule 7 does not trash a file whose bytes are a Library file at
    another path that the Secondary lacks; rule 15 moves it there, so no
    data goes over the network. The result is the same. When a copy
    moves to a Library Path, the other file there goes to the Trash
    first, and nothing is copied over it.
8b. A copy from another Secondary uses the place where that Secondary's
    own actions in the same Sync put the file, and never a file they
    trash or replace. The executor compares the hash of each copy with
    the expected hash before the copy goes to its path.

**Waiting and fresh facts**
9. A Library file that is gone from a listing is "gone" only after two
   listings at least 2 minutes apart (rule 3 applies to absence too).
   While any file on the Primary is not settled, or lacks an Audio Hash,
   rule 9 waits, because the gone file may be a renamed file.
10. A destructive step (a trash, a replacement) needs fresh facts: a hash
    MediaLayer read itself, a hash the Source's listing gives, or an
    Inventory row that answers MediaLayer's own fresh-scan request. An
    Inventory row that is only current is enough for a copy, not for a
    replacement.
11. A replacement on a Secondary also waits until the track passed the
    Check (Verified). No replacement goes over another file that the
    Secondary keeps at that path (not Settled, not read yet, not
    imported).
11a. A file that MediaLayer wrote to the Primary and that fails the Check
    is never a new version (rule 11): the next Sync moves it to the
    Trash and writes the copy again. With no copy, the track is
    damaged. (The spec did not say what a failed Check does.)

**Damage**
12. Rule 10 restores a damaged FLAC or ALAC from a Secondary or from a
    Trash, before rule 11 can take the damaged file as a new version.
    MP3 and AAC damage is not detected (no decode check); those files
    follow rule 11. This is a gap to close later.

**Trash**
13. A Trash copy belongs to a Deletions Log entry by its hash, not by its
    path, so a Trash copy of a moved file still counts.
14. MediaLayer does not purge a Trash copy that a pending restore needs:
    the source of a copy in this Sync, and any copy of a track that is
    missing, damaged or not yet Verified.
15. MediaLayer purges nothing when the device clock is not trusted, or
    when the clock went back since the last Sync.
16. Empty Trash refuses while a restore on the Primary is pending (rules
    9, 10 and 14), because that restore may need a Trash copy. For the
    same reason no Sync purges, and Empty Trash refuses, while a Library
    file on the Primary waits (rule 3), must be read first, or is paused
    for the user; a Trash copy of a paused track is kept.
16a. Each file that goes to a Trash gets its own Trash folder, and
    MediaLayer never writes over a file in a Trash, so one path trashed
    twice in one Sync keeps both files.
17. A Restore from Trash on the Primary is a move inside the Primary's
    Trash when the Primary has the copy (no data over the network); the
    restored track is Verified at once. A restore from a Secondary is a
    copy, then the Check. Each Secondary then moves its own Trash copy
    back, so no data goes over the network for a Secondary that kept one.
    One Trash copy of two deleted tracks with the same bytes is moved
    once; the second track is a copy of the first. The same holds in a Sync:
    when rules 9 and 10 restore two tracks from one file in the
    Primary's Trash, the first moves it and the second copies it. A Restore that can't
    restore each selected entry changes nothing.

**Limits**
18. "Far fewer files" (rule 1): at least 3, at most 500, else 10% of the
    Catalog.
19. The pause for many changed files on one Secondary: 5% of the tracks
    (at least 1) below 600 tracks, else 30.

**Personal Databases**
20. Each Installation writes `<installation id>.sqlite` in the Personal
    Folder, through a temporary name that does not end in `.sqlite`, so
    other Installations never read half a file.
21. A play has an id `<installation id>:<number>`, so a play that two
    files hold is counted once. A reset counts from its time.
22. When two Installations changed the same rating or playlist, the newer
    change wins; a tie goes to the larger Installation id.
23. An Installation whose working copy is gone, but whose file is in the
    Personal Folder, or whose file is newer than the working copy, starts
    with a new Installation id (it was restored from a backup), and joins
    its old file as another Installation's file.
23a. When the file of an Installation in the Personal Folder is there
    but can't be read (a cloud file not downloaded), the Installation
    takes a new id, so it never writes over a file that may be newer.
23b. When an old reference and a current one name the same track, the
    newer rating stays.
24. A rating from another Library's reference, matched by R16 steps after
    step 1, is shown as "possible", not applied.

**Host Helper**
25. The Host Helper primes a folder that has no `.medialayer`: it makes
    `.medialayer` (group writable) and `.medialayer/host/`, and no
    `repo.json`. A primed folder is not a Source.
26. Inventory format 2 has a row for each file (not only Audio Files),
    with SHA-256, SHA-1 and MD5. A change of the change time removes all
    of a file's hashes.

**The app's Sync (`internal/core/libsync.go`)**
27. The app's checks before a Sync stay as they were (sync.md, "Checks
    before anything is written"): the probe file, the Library id and
    Generation, a folder inside the Primary. Then one engine Sync covers
    the Primary and every Secondary that passed; `member.json` still
    says `copying` until it ends, and `synced` or `paused` after.
28. The first Catalog is made from the index, with the index's file ids,
    so the app's ids name the Catalog's tracks. A track of that Catalog
    has the index's SHA-256 when it has one, and no Audio Hash until the
    file is read: the first read of the same file (by File Hash) gives
    it one, so a later retag is not an outside change.
29. A Secondary's file whose facts are not fresh is read before it is
    replaced (rule 15), in the same Sync, as rules 16 and 17 already
    did.
30. The user's yes to a pause is for that pause only: the pause is named
    by rule 1's reason, or by the files a rule 10 or 11 pause holds, and
    a yes to one that has changed since is not used. The yes is used by
    planning again from the same listings (`Syncer.Decide`).
31. Outside changes count once, in the Sync that takes them. While they
    wait for the user they are not counted again.
32. A Trash view action (Delete, Restore, Empty Trash) is done at the
    start of the next Sync, on its own, from the saved Catalog; the Sync
    then lists again and plans from what it did. Planning from the
    listings made before the action would undo it (a deleted file still
    listed on the Primary is a person putting it back). A Sync that rule
    1 stops does not do the action, and says so.
33. The index keeps a deleted track's row, marked missing (the app
    hides it), so a Restore keeps its id and its places in playlists.
34. A track the Sync has not read (no File Hash) can't be deleted yet:
    without a hash, the copies on the Secondaries could not be found.
35. A demoted primary (the app's ReviewFirst) holds every replace (a
    copy to a path where a file is), move and trash on it until the
    user's yes; its imports go on. The mark is cleared by the yes, or by
    a Sync that leaves it Synced with nothing held.
36. What a copy cut short left is removed at the end of a Sync: files
    under `.medialayer/tmp/` on any Source, and rclone's partial uploads
    on a Secondary. A partial upload on the Primary is left alone.
37. The first Sync of a Secondary is the one before its `member.json`
    first says `synced`; the import limit starts after it. A yes to the
    import pause lets that Secondary's imports go on for 24 hours. The
    counts of imports and of outside changes are kept on each device,
    not in the Library.
38. Each pause has its own yes: rule 1's stop and rule 10 or 11's pause
    (for the Library), the import pause (for a Secondary), and the
    demoted primary's hold. A Source shows the first that applies; a yes
    is for that one only. A pause of the Library shows on the Primary
    too, so a Library with no Secondary can be answered. A rule 1 stop
    for another reason (the Primary can't be listed) shows as an error.
39. The Catalog counts its saves, and a Sync plans from the newer of the
    Primary's copy and this device's. A copy that can't be read stops the
    Sync; the Catalog is made from the index only when there is neither.
40. A Trash view action names its entries by file id and time of the
    delete, not by the entry's id, which counts in one Catalog only. An
    entry that changed since the view was shown is an error, and nothing
    is done. An action that a Sync could not begin waits for the next.
41. A new file on the Primary that has the same file name, size and
    modification time as exactly one Library file gone from its path
    (and the other way round) is asked about before it is read: "Did
    you move N files?". Yes takes the facts this device kept for the old
    path, so rule 8 finds the move by File Hash with nothing read; no
    reads the files. Facts taken this way are not fresh, which rule 8
    does not need. A move that MediaLayer makes (rule 8 on a Secondary,
    or to a Trash) keeps the file's facts for its new path. See
    sync.md, "When a sync asks first".

**Not built yet**
- The Personal Folder checks in the app's "Add a Source".
- "Restore the old files", the second answer to a rule 10 or 11 pause:
  the app offers only "Accept the changes".
- "Restore the Library to the Primary" for a rule 1 stop: the app offers
  only "This is correct, continue".
- The first-Sync preview of a new Secondary (counts and size before it
  starts).
- The Trash view is as the last Sync saw it: it is empty after the app
  starts until a Sync ends.
- "Not this track" for a suggested R16 match.
- Damage detection for MP3 and AAC.
- The rest of `repo.json` (the name of the Primary, the Generation, the
  list of Sources) and `member.json`: the engine writes and reads only
  the Library id; the app keeps writing the rest as before.
- The executor takes a Secondary's case rules from rclone, not from the
  Source's path rules.
- The executor copies one file at a time; the old engine copied four at
  a time.
