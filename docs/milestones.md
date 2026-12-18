# Milestones

The built-in player comes first, and the macOS app comes first among the
players. The full reasoning is in the architecture proposal:
https://claude.ai/artifact/4F35w22KCPz88bmpWkrhjK

## Shape of the apps

- One Go core, built on rclone's backends, compiled for every platform.
- macOS, iPhone and iPad share one multiplatform SwiftUI project. A shared
  Swift package (MediaLayerKit) reads the SQLite index with GRDB, plays
  through AVFoundation, and bridges to the Go core. gomobile builds the
  core into one xcframework with macOS, iOS and simulator slices.
- macOS only: Consolidate, write mode and full-file audio hashing, a menu
  bar control, the 10% cache cap with offline albums, the optional
  mount for Tauon and the localhost Subsonic endpoint. It ships as a
  download with Sparkle updates, because the Mac App Store sandbox does
  not allow the mount or the local server.
- No paid Apple Developer Program. MediaLayer is open source and its
  builds don't depend on that membership, so: the Mac download isn't
  notarized (a first launch needs Open Anyway in System Settings,
  Privacy & Security), nothing uses an entitlement that needs a
  provisioning profile (such as iCloud Keychain sync), and the iPhone
  and iPad app is installed from Xcode with a free Apple ID (which
  expires after 7 days and must be installed again) rather than through
  TestFlight or the App Store. The Mac app is always free and stays
  this way. If the iPhone app is ever sold, the paid program may be
  joined for it then, which would bring TestFlight, the App Store and
  iCloud Keychain sync to iOS.
  Builds are signed with one stable self-signed identity rather than
  ad hoc, so the keychain keeps trusting the app across updates instead
  of asking again after each one.
- Later: Android in Kotlin with Jetpack Compose, using a gomobile AAR and
  Media3. Windows and Linux are decided when we get there, leaning toward
  one shared Go desktop app (such as Wails) with libmpv.

## Setup

Open the app, connect one or more clouds, pick the music folder, and choose
the primary. No command line.

- Google Drive signs in through MediaLayer's own OAuth client (users never
  create client IDs). Proton signs in with the account's password (and
  2FA code), through rclone's backend, keeping only the session; SMB uses
  a username and password; iCloud Drive on Apple devices needs nothing.
- If the folder already has a `.medialayer` repository, the library appears
  in seconds. Otherwise indexing starts automatically, on any device,
  iPhone included, and resumes if interrupted.
- The primary is the truth. Changes flow one way, primary to secondaries.
  Deletes go to a `.medialayer/trash` folder on secondaries for 30 days; a
  mass change (over 5% of files or 30 files in a day, whichever is
  smaller, not counting tag edits) pauses sync; a file changed on a
  secondary outside MediaLayer is moved to trash and replaced from the
  primary. One device syncs at a time, holding a lease in the primary's
  `.medialayer`.
- Every cloud's `.medialayer` holds the library's metadata and database
  plus a primary record: library id, which cloud is primary, a generation
  number raised on every change of primary (with time and device), and the
  member clouds. The highest generation wins, so clock skew can't pick the
  wrong primary. Connecting a secondary first shows where the primary is
  and offers "connect the primary" (recommended) or "make this the
  primary"; meanwhile the library plays read-only from the secondary. If
  two offline devices promote different clouds to the same generation,
  the later time then the higher device id wins everywhere, and the user is
  warned. A replaced primary's late changes are kept in trash and flagged,
  never synced over the new primary.

## Feel

The app must feel buttery smooth: scrolling, resizing the window, typing
in search, and showing or hiding the sidebar stay at the display's frame
rate with a 10,000-track library, with no dropped frames or beachballs. The
Mac player is measured against this (see [ui-framework.md](ui-framework.md))
and work on it continues after the AppKit table.

## Next

1. **Core library and connecting a cloud.** A Go package with a small
   interface: connect a cloud, index a folder, sync the index and packs,
   sync primary to secondaries, get a stream for a track. Built into the
   xcframework and a Mac test binary. Google sign-in with MediaLayer's own
   OAuth client in Google's testing mode; test whether a folder picked with
   the `drive.file` scope covers its contents.
2. **Automatic indexing.** Starts when a folder is picked, resumable,
   writes the SQLite index, header packs and art packs to `.medialayer` on
   the primary. Gate: the 407-file test library indexes without reading
   audio, and a second device opens it in seconds.
3. **macOS player, first version.** The setup flow, then a design modelled
   on the iTunes 11/12 Songs view, in light and dark mode: a toolbar with
   transport controls, a now-playing display and search; a column browser
   (Genres, Composers, Artists, Albums) above a sortable, customisable track
   table with an album art column and a Clouds column; a status bar with
   count, time and size; a collapsible sidebar for the library and
   playlists. Playback with Now Playing and media keys. The track table may
   need AppKit's `NSTableView` for the art column and for speed. Gate: a new
   user goes from opening the app to playing a track with no other steps, a
   track starts within about 2 seconds, and a 10,000-track table scrolls
   smoothly.
4. **Secondary sources.** (Done, 13 December 2026.) Add a second folder (another Google Drive
   folder or account, a folder on the Mac or a disk, then Proton or SMB) as
   a secondary and sync from the primary with the rules above, starting as
   soon as it is added. The status bar shows each source with an icon for
   its cloud and highlights the primary. Gate: a secondary built from
   scratch matches the primary file for file, a mass change pauses and
   asks, and switching the primary works. The proof of concept does the
   one-way sync, trash, pause, generation check and switching the primary
   (Make Primary), holds the sync lease, and counts the daily limit
   (the smaller of 5% and 30 files over a rolling 24 hours, with tag
   edits told apart by audio hashes: decoded samples for FLAC and ALAC,
   audio bytes for MP3 and AAC, made by a background pass over every
   track). Proton Drive works as a secondary, signing in with the
   account's password and 2FA code and keeping only the session, and a
   synced Proton secondary can be made the primary; one Proton account
   is connected at a time. SMB comes next. How it works now: [sync.md](sync.md).

   Gate met on the real library: `mlverify` (read-only; it compares
   paths, sizes and SHA-1s from each side's listing, inventory or a
   local read, and reads a few samples from both sides) found all
   19,205 files (479.6 GiB) on the Proton primary on the external SSD
   secondary with the same path, size and SHA-1, and 10 samples
   downloaded from Proton matched. The SSD's only extras were 3,056
   files left in its old `flac/` folder after import: artwork in
   folders without music, types the app doesn't import (m3u, lrc, nfo,
   APE...), 5 FLAC tracks that don't decode, and 53 covers, logs and cue
   sheets whose album's tracks were moved out first, so they never
   followed the music into `audio/music/`. That last gap is fixed: covers,
   logs, cue sheets, scans and booklets in an album's subfolders, PDFs and
   `.lrc` lyrics now follow their album, including one imported in an
   earlier batch or already in the Library.

   An idea for SMB, to be worked out: a small helper installed on the
   machine that serves the share pre-generates the library there, all of
   it or the slow parts (the index from file headers, art packs, perhaps
   audio hashes), reading files at disk speed instead of over the
   network. Onboarding a large SMB library would then take a fraction of
   the time, and the helper might also do some rudimentary sync, such as
   noticing changes on the share as they happen. The design, with
   Tailscale and the keychain: [smb.md](smb.md).
5. **macOS desktop features.** Menu bar control, cache cap with offline
   albums, write-mode toggle, the optional Tauon mount, a signed (not
   notarized) build with Sparkle updates.
6. **Sharing a library read-only.** The owner shares the library folder
   view-only with another account, such as a child's, and that person's
   copy of the app plays it: the build from milestone 5 on a
   Mac, and the iOS app of milestone 7, which has this mode from its first
   version. Setup offers "Open a library shared with me", which lists the
   account's shared folders. The core opens the folder through a wrapper
   that refuses every write, so a folder shared with edit rights by
   mistake is left alone too. A reader never indexes, publishes, runs the
   hash pass (which would download the whole library) or takes or waits
   for the sync lock; it needs none of them, since the lock only guards
   writes and the owner's snapshots carry the index, art packs and
   `audio_sha256`. The reader's own playlists, and later play counts and
   ratings, go in a local overlay.
   - The reader takes the folder's newest snapshot and art packs, and
     looks for a newer snapshot at app start and on Update Library. It
     shows the library as the owner's last sync left it; files the owner
     adds appear after the owner's device syncs. A track whose file has
     gone fails to play until the next snapshot. New work: today a
     snapshot is restored only into an empty index, only inside a sync
     under the lock, and a folder that is a secondary is refused.
   - The primary is the best folder to share. It keeps two snapshots and
     uploads art packs before each snapshot, so a reader always finds a
     whole version. A shared secondary keeps one snapshot and changes its
     files during a sync, so the reader waits while its `member.json`
     says `copying` and retries if the snapshot vanishes. After Make
     Primary, a shared old primary still holds a whole library, current
     again once its first sync as a secondary succeeds; the reader
     doesn't follow `repo.json` to a primary it can't reach. A shared
     folder the owner stops syncing looks just like a library that hasn't
     changed, so telling the reader would need each sync to stamp the
     folder even when nothing changed.
   - The overlay is a SQLite database on the reader's device, per library
     id, attached to the index (SQLite ATTACH) so the app can join them.
     The owner's playlists show read-only beside the reader's. Rows name
     tracks by file id, which survives retags and most moves and renames,
     and also keep the track's path and `audio_sha256`, to find a track
     the owner indexed again under a new id once the owner's hash pass
     has hashed it. A reader on a different hash version than the owner
     would clear those hashes, so sync.md's rule (change the version only
     with a release every device takes) covers readers too. Backing the
     overlay up to the reader's own cloud, so it survives a reinstall and
     follows them to another device, comes later.
   - Google Drive is reachable through rclone: the drive backend opens a
     folder shared with the account (`shared_with_me`, or the folder's id
     as `root_folder_id`, with `resource_key` for old link-shared
     folders). The owner must not turn off downloads for viewers (Drive's
     `copyRequiresWriterPermission`, set per file). MediaLayer asks for
     the full `drive` scope, which covers shared folders; if milestone 1
     moves to `drive.file`, a shared folder works only if picking it in
     Google's picker grants its contents. In Google's testing mode each
     reader's account must be a test user, and a child's supervised
     account may need a parent's approval to sign in.
   - Proton Drive is not reachable today. rclone's Proton backend, on the
     Proton-API-Bridge library, opens only the account's own main share,
     so neither a folder shared with a Proton member nor a public link
     can be opened. That needs upstream work in rclone's backend and in
     Proton-API-Bridge. Until then, a Proton library is shared through a
     Google Drive secondary.
   - An SMB share with a read-only account, or a disk, opens the same way.
     A view-only iCloud Drive shared folder appears in the file system on
     Apple devices and should open as a local folder; untested.

   Gate: a second Google account with view-only access opens the test
   library in seconds and starts a track within about 2 seconds. It makes
   a playlist, which is still there after the owner adds a track and syncs
   and the reader takes the new snapshot and shows that track. A file set
   so viewers can't download fails with a clear message. The shared
   folder is unchanged afterwards, and in the tests the wrapper saw no
   write. Make Primary on the owner's device doesn't stop the reader
   playing.
7. **iOS from the same project.** The iOS player check (framework size, 30
   minutes of locked-screen playback, an install from Xcode with a free
   Apple ID, as there is no TestFlight without the paid program), then the
   iPhone and iPad app, which can open a library a Mac built or set one up
   on its own.
8. **Tag editing with MusicBrainz (desktop, write mode).** Tagging works
   an album at a time: the unit is a MusicBrainz release, and the lookup,
   the review and the write cover all of its tracks together. Selecting
   one track tags it in the context of its album: the app gathers the
   tracks that share its album and album-artist tags, or its folder when
   those tags are missing, shows the whole release, and writes only the
   tracks the user leaves ticked. A release is found three ways: by its
   tags, by track lengths (for a ripped CD), or by AcoustID, for files
   whose tags are missing or wrong. AcoustID fingerprints the audio with
   Chromaprint and looks the fingerprints up (several to a request) on
   AcoustID's service, which returns MusicBrainz recordings and the
   releases that hold them; the release holding most of the album's
   recordings comes first, and the user picks between candidates. The
   files are downloaded (or taken from the cache) once, before the
   lookup, and the same copies are rewritten after approval, checked
   unchanged by size and modification time first. Files are matched to
   the release's tracks by AcoustID recording where a file has one on
   the release, then by disc and track number, then by length; the
   review shows each pairing, flags where the fingerprint and the tag
   numbers disagree, a file left unmatched or a track with no file, and
   lets the user move a file to another track. It shows current and
   proposed tags side by side with the Cover Art Archive cover, and
   nothing is written until the user approves. MediaLayer rewrites the
   FLAC metadata blocks (files in other formats are shown but left
   alone until their writers exist), uploads each file to the primary,
   updates the index and packs, and sync carries it to every secondary.
   MusicBrainz IDs (and the AcoustID, as `ACOUSTID_ID`) use Picard's tag
   names. MusicBrainz lookups keep to one request per second with a
   User-Agent naming MediaLayer, and AcoustID's to three a second with
   MediaLayer's own application key. Indexing and the hash pass still
   never fingerprint. Gate: retagging the test album leaves
   `audio_sha256` unchanged and every secondary matches the primary; an
   album with its tags stripped is found by AcoustID and every file lands
   on the right track; and tagging one selected track writes no other
   file.
9. **Merging a library on another source.** Add a folder on a different
   source that already holds music, or already has its own `.medialayer`
   library, and merge the two libraries into one. The design, for any
   number of sources: [consolidate.md](consolidate.md). Today such a folder is refused as a secondary, because sync
   would overwrite it (see "Checks before anything is written" in
   [sync.md](sync.md)). Open questions:
   - Which library id and primary survive, and what happens to the other
     library's primary record and generation, which may be higher.
   - How the same track in both folders is recognised (path, tags, or
     `audio_sha256` once both libraries are hashed) and which copy wins.
   - Whether files are copied into the primary's folder layout or keep
     their own paths.
   - What the added folder becomes afterwards. As a secondary, any file
     not first copied to the primary would go to trash, and the merge
     would trip the daily limit.
   - What happens to the other library's secondaries, and to devices
     holding its index, since both name a library id that no longer
     exists.
   - How playlists and other library data are combined, and whether a
     library nested below the folder's top is covered.
   - How the user previews and approves the merge before anything is
     written, as tag editing does.
   - Files a source keeps as "not imported" (playlists, `.nfo` files,
     checksums, images in folders without music, audio that doesn't
     decode or isn't a type MediaLayer reads). The spec gives the user
     Import or Move to Trash for each one; the app only lists them (and
     exports the list). Build both actions, with one choice for a whole
     folder or for every file of a kind (all `.m3u` playlists, say), so
     an old format folder such as `flac/` can be emptied after its import.

   Gate: to be decided.
10. **Source speed and availability.** A prerequisite for instant start
    (milestone 11). Today the player streams every track from the
    primary (`streamServer.object` opens the file on the library's own
    remote). This milestone lets each device play from, and later fill
    its start cache from, whichever source is fastest from where it is.
    - **Measuring.** The core measures each connected source's latency
      (time to first byte of a small ranged read) and bandwidth (bytes
      per second while a stream or a fill is reading), once per refresh
      of the library and from real reads in between, and keeps a moving
      average over time (recent samples weigh more, so a home network
      seen from a café ages out quickly). A source that fails or times
      out is marked unavailable until a later probe answers. The probes
      are tiny and never run while a stream is starting.
    - **Per device, never shared.** The numbers describe this device's
      network, so they stay in the app's data folder, not in
      `.medialayer` on the clouds. A device that has never connected to
      a source has no numbers for it: it uses the primary first and
      learns the others as it goes. A change of network (Wi-Fi to
      cellular, a new Wi-Fi network) starts a fresh average, keeping the
      old one to return to.
    - **Choosing a source.** For each read the core picks the fastest
      available source that holds a current copy of the file. A
      secondary counts as current only for files that a sync completed
      on this launch found matching the primary's (the same size and
      content check sync already makes); anything else, or a secondary
      not yet synced this launch, streams from the primary. If the
      chosen source fails mid-track the stream carries on from the next
      fastest at the same byte, without a gap the player can hear.
    - **Stopping a source by hand.** The Sources list gets "Stop playing
      from this source" for each source, for a disk or a server about to
      be unplugged or shut down. Streams already reading from it move to
      another source at once, nothing new is read from it, and it stays
      stopped until turned back on. Sync to it, if it is a secondary, is
      paused too. The primary can be stopped only while another source
      is current.
    - **Shown to the user.** The Sources list shows each source's latency,
      bandwidth and state (available, unavailable, stopped, not current),
      and Now Playing shows which source the track is coming from.

    Gate: with the test library on Google Drive (primary) and a local
    disk (secondary), after a sync the disk is chosen and a track starts
    faster than from Drive; unplugging the disk mid-track carries on from
    Drive with no audible gap; a file changed on the primary after the
    sync streams from Drive, never the disk's stale copy; stopping a
    source moves playback off it within a second; a new device starts
    on the primary with no stored numbers; and the Feel targets above
    still hold.
11. **Instant start from a local start cache.** Every track in the
    library starts playing at once, before the cloud answers, because
    each device keeps the first few seconds of every track locally. The
    cache is one large file per device in the app's data folder, with
    an index (a small SQLite table, or a table of offsets at the front)
    from each track to its bytes, so a lookup is one read. It holds the
    track's own first bytes up to a set length, 6 seconds by default,
    lossless as the file is: for FLAC that is the header, seek table and
    the first frames, ending on a frame boundary, and other formats
    keep their own first bytes too rather than being re-encoded (lossy
    audio gains nothing as FLAC and would no longer join the stream
    byte for byte). It is milestone 1's header packs carried further,
    and the spike's overlay already answers reads inside stored bytes
    locally and goes to the cloud only past them.
    - **Kept up to date the way the library is.** An entry is used only
      while it still describes the file: same size, same modification
      time, and same quick content hash where the cloud lists one,
      exactly as the header store checks (see [spike.md](spike.md)).
      Opening or syncing the library compares the index's file rows with
      the cache, drops entries for changed or deleted files, and fills
      new and changed ones in the background, slowly, never while a
      stream is playing, and resumably. An entry that fails the check
      at play time is skipped and the track streams as today.
    - **Seamless hand-off.** Playback starts from the cached bytes and
      the stream is opened at the same moment, as a ranged read from
      the byte where the cache ends, on the fastest available source
      (milestone 10), so the player sees one continuous
      file and there is no gap, click or re-buffer at the join. With
      today's `AVPlayer` the core's localhost stream serves the cached
      bytes first and then the cloud's; milestone 12's engine, which
      reads the stream itself, does the same.
    - **Filled from the fastest source.** The cache is filled from the
      fastest available source (milestone 10), even a secondary, but
      only for files whose copy there is current on this launch.
    - **Knowing when to start.** Using milestone 10's latency and
      bandwidth for the source it will stream from: if the rest of
      the track will arrive before playback catches up with it, play
      starts at once; if not, it waits just long enough that the cached
      seconds plus the download keep ahead, and on a very slow link
      falls back to buffering as today. The same estimate can lengthen
      or shorten how much each new entry keeps.
    - **Size.** Six seconds of CD-quality FLAC is about 0.5 to 0.8 MB,
      so Dean's library of about 19,000 tracks needs roughly 10 to 15 GB.
      On the Mac it counts against milestone 5's cache cap, with the
      length per track a setting; on iOS it is shorter, or kept only for
      some of the library (recently played, playlists, what is in view),
      with the rest starting as today. The cache is local to each device
      and never uploaded; it can be rebuilt from the clouds at any time.

    Gate: with the test library on Google Drive and Proton Drive, any
    cached track starts within about 0.2 seconds of a press, plays
    through the hand-off with no audible join (the decoded audio matches
    the file's sample for sample), a retagged or replaced file is never
    played from a stale entry, filling the cache never stalls playback,
    and the Feel targets above still hold.
12. **Tempo, pitch and beat matching.** Three playback controls on the
    Mac and iOS players. Time stretching changes speed without changing
    pitch; pitch shifting changes key without changing speed, in
    semitones; beat matching brings the next track to the current track's
    tempo and lines up their beats through a crossfade. `AVPlayer` can
    stretch time but can't shift pitch on its own or play two tracks in
    sync, so playback moves to `AVAudioEngine` with `AVAudioUnitTimePitch`.
    The engine can't play the core's localhost stream as a URL, so the app
    fetches and decodes the stream itself and handles seeking, buffering
    and (on iOS) interruptions and route changes. Beat matching needs each
    track's tempo and beat grid, measured from the audio when the track
    plays (or is cached, on the Mac), with a BPM tag as a hint. The
    candidate analyser is Desert Ant Labs' Groove
    (https://desertant.com/models/groove/), an on-device model with Swift
    and Kotlin SDKs: it reports the tempo, every beat with the bar starts
    marked, drum hits, energy over time and sections that snap to bar
    lines, from a 1.4 MB Core ML model said to take about 0.1 s for a
    three-minute song on an iPhone 16 Pro. Its weights download from
    Hugging Face on first use and are free up to 100k monthly active
    devices, so check that its licence fits an open source app before
    building on it; aubio or Essentia are the fallbacks. It can report a
    fast song at double tempo, so a BPM tag, when present, is passed in.
    These measurements stay in a cache on each device rather than in the
    shared index, so listening never republishes the index; sharing them
    is a later choice. Indexing still never reads audio. Gate: a track stretched
    from 0.5x to 2x keeps its pitch, a shift of plus or minus 12 semitones
    keeps its speed, two tracks from the test library mix with beats that
    stay aligned through the crossfade, a track still starts within about
    2 seconds, and the Feel targets above still hold.
13. **Smart playlists.** A playlist defined by rules instead of a list of
    tracks. Rules such as "genre is Jazz", "year before 1980", "added in
    the last 30 days" or "played more than 10 times" combine with all or
    any, with an optional limit
    and sort order, and the playlist updates by itself as the library
    changes. Like other playlists it lives in the personal database (see
    "Personal data" in [library-data.md](library-data.md)), but it keeps
    only its rules, with a ULID, `updated_at` and tombstone so the later
    sync covers it too. The app evaluates the rules as a query over the
    catalog joined to the personal database, so rules on ratings and
    play counts use this installation's own. Date added is the index's
    `file.added_at`, the time a file was first indexed, which a retag or
    a detected move keeps (the saved Catalog's own `added_at` is sync
    bookkeeping, not this). Tracks in the library before the column
    existed carry the time a release with it first opened the index,
    9 December 2026 for Dean's library. A writer can share one,
    which publishes its rules (not its tracks) into
    `.medialayer/playlists/shared.sqlite`; each installation that shows
    it evaluates them with its own ratings and counts, so the same shared
    playlist can list different tracks for different people, as intended.
    Gate: a smart playlist shows a track added on any writer once the new
    catalog version opens and drops a track that no longer matches after
    a retag; a shared play-count playlist shows each installation's own
    results; and the Feel targets above still hold.
14. **Prefetching the next track.** While a track plays, the core
    downloads the track that would play next into a local cache, keyed
    by the file's size and modification time so a retagged file isn't
    served stale. Today the player already asks the core to `prepare`
    the next track, which only looks up its cloud object; this goes on
    to fetch the audio. The fetch starts once the current track's
    stream has been read to the end, or has enough lead, and pauses
    while that stream is reading, so it never stalls what is playing.
    Playing another track or skipping past the next one cancels it. The
    player also prepares the next item ahead (an `AVQueuePlayer`, or the
    engine of milestone 12 if that comes first), so the hand-off isn't
    left waiting on a new stream. On the Mac prefetched files count
    against milestone 5's cache cap; on iOS only the next track is kept.
    It follows shuffle and repeat once the player has them. Gate: with
    the test library on Google Drive, the next track starts within about
    half a second of the last one ending or of a skip to it, the current
    track never pauses for the prefetch, and the Feel targets above
    still hold.
15. **Crossfades and automatic DJ sets.** Builds on milestone 12's
    engine and analysis. Three steps, each usable alone:
    - **Crossfades.** A setting (off, or 1 to 12 seconds) that fades each
      track into the next, in any queue, playlist or shuffle. Gapless
      albums (tracks that run into each other, such as a live album) are
      left gapless rather than faded. Needs milestone 14's prefetch so the
      next track is ready before the fade starts.
    - **Beat-matched transitions.** With beat matching on, the fade
      starts on a bar line near the end of a section of the outgoing
      track and brings the next track in on its first downbeat, at the
      outgoing track's tempo, then eases back to its own tempo. Tracks
      too far apart in tempo (more than about 8%, before trying half or
      double) fall back to a plain crossfade.
    - **Automatic DJ sets.** Pick a starting point (a playlist, a smart
      playlist, a genre, or the whole library) and a length, and the app
      orders the tracks so neighbours are close in tempo and energy, with
      an optional energy shape (steady, build, or build and cool down),
      then plays them with beat-matched transitions. The tempo and energy
      also become a BPM column and sort, and rules for smart playlists
      (milestone 13), such as "BPM between 120 and 128". Only analysed
      tracks can be placed, so the Mac analyses a set's tracks ahead
      (cached tracks first); on iOS a set draws from tracks already
      analysed, plus the next few, fetched ahead. Key detection, for
      harmonic mixing, isn't in Groove and would need another analyser;
      it is left for later.

    Gate: with a 6-second crossfade, every track in a 20-track playlist
    fades into the next with no silent gap and no stall;
    in a one-hour automatic set from the test library, every transition
    lands on a downbeat with beats staying aligned through the fade,
    neighbouring tracks stay within the tempo limit, and the Feel targets
    above still hold.

16. **Proton's official Drive SDK.** Proton now publishes a Drive SDK
    (https://developer.proton.me/drive-sdk, v0.25 in December 2026):
    JavaScript and C#, with Kotlin and Swift bindings, and no Go. Only
    the JavaScript SDK is documented so far, and the page names no
    licence. rclone's Proton backend, which MediaLayer uses today, is
    built on Proton-API-Bridge, which Proton doesn't maintain. Two of
    the SDK's features are worth adopting:
    - **The events feed** ("Sync with events"). Instead of listing the
      whole folder each refresh (about 6 minutes for Dean's 19,000
      files), a sync asks Proton what changed since the last event it
      saw, then lists only those folders. A full listing still runs
      when the feed can't answer (too old, or reset) and as a periodic
      check.
    - **Partial-file streaming.** Its documented reads of part of a
      file, decrypted block by block, give faster start and seek when
      Proton is the primary or the fastest source (milestone 10), and
      fill the start cache (milestone 11) without downloading whole
      files.

    Open questions: how a Go core uses it (the Swift and Kotlin bindings
    in the apps beside the core, a C# build exposed as a C library, or
    porting the two features into the Go bridge with the SDK as the
    reference for Proton's API); whether its licence suits an open
    source app; and whether it also opens shares, which the bridge
    can't (see "Open items" in [proton.md](proton.md)). Wait for its
    Swift and Kotlin bindings to be documented before choosing. Gate: to
    be decided.

## To evaluate

Two ways to speed up a long import to Proton Drive, measured on Dean's
import from the SSD in December 2026 and not built yet. With Files at
Once at 8 the import averaged about 3.3 to 4.0 MiB/s overall and about
5.8 to 6.2 MiB/s while files were moving, on a 90 Mbit/s uplink (about
10.7 MiB/s). One connection to Proton's storage carries about 0.8 MiB/s,
so filling the uplink takes about 13 4 MB blocks in flight at once.

- **Less time between batches.** An import goes in batches of 500 files
  (`importBatch`). Each batch first opens, lists, indexes and publishes
  the library, which took about 10 to 20 minutes (listing 2 to 7,
  indexing 1 to 8, publishing about 2), against 40 to 60 minutes of
  uploading. That is about a fifth of the wall time with nothing
  uploading. Bigger batches would spend it less often but publish the
  library less often too, so more is lost when a batch is cut short.
  Alternatively, a batch that follows another of the same import could
  reuse the last listing and index instead of reading them again.
  Evaluate how much of that time each saves, and what a cut-short batch
  then costs.
- **Read-back checks in their own slots.** A Files at Once slot is held
  through a file's upload, about 9 s of Proton bookkeeping after it
  (find the file, compare its hash, move it into place), and, for the
  check that follows, a download of the whole file one block at a time
  at 2 to 4 MiB/s. In one batch at 6 slots a song held a slot for about
  44 s and uploaded for about 25 of them, so about 3.4 uploads ran at
  once. Giving the checks a small pool of their own would let Files at
  Once count uploads. Evaluate it against simply raising Files at Once
  (now at most 8): going from 6 to 8 raised the speed while files were
  moving from about 3.5 to 6.2 MiB/s.
