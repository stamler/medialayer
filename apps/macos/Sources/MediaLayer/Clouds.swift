import SwiftUI

// The Clouds column: which of the library's sources hold a track.
//
// Nothing per source is stored per track. Every change to the index
// becomes a new published version, so writing sync results into it would
// make a new version after every sync. Instead the column follows from
// what is already known:
//
// - The primary holds every track the index lists: the index is made
//   from the primary's files.
// - A secondary holds every track of the index version the core reports
//   for it: the version its last good sync copied (on this launch, or
//   an earlier one by its own member.json), while it is synced. The app
//   reads the index's own version (and whether its files have changed
//   since: a playlist edit alone changes no file) in the same
//   transaction as the tracks. When they match, the secondary holds
//   every listed track, except the paths that sync leaves alone
//   (docs/sync.md, Known gaps): paths that collide in Unicode NFC, and
//   on local folders and Proton also ignoring case (the source's
//   caseBlind). CloudIndex finds those among the indexed paths.
// - Any other secondary (syncing, paused, failed, offline, or at an
//   older version) may lack some tracks, and which ones isn't known
//   without listing it. Its icon is dimmed on every row.

/// What the Clouds column needs from one read of the index.
struct CloudIndex: Equatable {
    var version = IndexVersion()
    /// Tracks whose paths collide with another's in Unicode NFC.
    var clashes: Set<Track.ID> = []
    /// Tracks whose paths collide in NFC ignoring case, as on a local disk.
    var foldedClashes: Set<Track.ID> = []

    init() {}

    init(tracks: [Track], version: IndexVersion) {
        self.version = version
        // Swift compares Strings by canonical equivalence, so two paths
        // with one NFC form are already one key.
        clashes = Self.colliding(tracks) { $0 }
        foldedClashes = Self.colliding(tracks) { $0.precomposedStringWithCanonicalMapping.lowercased() }
    }

    /// The tracks whose paths share a key with another file's path. The
    /// tracks of one cue sheet share their file's path, which is no clash.
    private static func colliding(_ tracks: [Track], key: (String) -> String) -> Set<Track.ID> {
        var byKey: [String: (file: String, ids: [Track.ID], clash: Bool)] = [:]
        for t in tracks {
            let k = key(t.path)
            if var e = byKey[k] {
                e.ids.append(t.id)
                e.clash = e.clash || e.file != t.fileID
                byKey[k] = e
            } else {
                byKey[k] = (t.fileID, [t.id], false)
            }
        }
        return Set(byKey.values.filter(\.clash).flatMap(\.ids))
    }
}

/// One source's icon in a track's Clouds cell.
struct TrackCloud: Identifiable {
    let source: CoreStatus.Source
    /// The source certainly holds the track; otherwise it may not yet.
    let holds: Bool
    let help: String
    var id: String { source.id }
}

/// Everything the Clouds column shows besides the track: the sources'
/// state and what the index says.
struct CloudState: Equatable {
    var sources: [CoreStatus.Source] = []
    var index = CloudIndex()

    /// The sources for a track's Clouds cell, primary first.
    func clouds(for track: Track) -> [TrackCloud] {
        sources.map { (s) -> TrackCloud in
            let place = "“\(s.name)” (\(SourceIcon.label(s.type)))"
            if s.primary { return TrackCloud(source: s, holds: true, help: "On the primary, \(place)") }
            // The core reports a version only for a secondary it counts
            // as holding it, the same rule its streams read by.
            let current = index.version.version > 0
                && s.version == index.version.version && index.version.filesMatchVersion
            if current {
                let clash = ((s.caseBlind ?? s.remote.isEmpty) ? index.foldedClashes : index.clashes).contains(track.id)
                if !clash { return TrackCloud(source: s, holds: true, help: "On \(place), up to date") }
                return TrackCloud(source: s, holds: false,
                                  help: "Not kept on \(place): its path can't be told apart there from another track's")
            }
            let why = switch s.state {
            case "syncing" where s.activity == "settling": "waiting for changed files to settle before copying to \(place)"
            case "syncing": "the sync to \(place) isn't done yet"
            case "paused": "the sync to \(place) is paused"
            case "error": "the last sync to \(place) failed"
            case "offline": "\(place) isn't connected"
            case "synced": "\(place) has an earlier version of the library; the next sync updates it"
            default: "\(place) hasn't been synced since MediaLayer opened"
            }
            return TrackCloud(source: s, holds: false, help: "May not be on \(place) yet: \(why)")
        }
    }
}
