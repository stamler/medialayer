import CMLCore
import Foundation

/// The Go core's status, decoded from MLStatus's JSON.
struct CoreStatus: Decodable, Equatable {
    struct Job: Decodable, Equatable {
        var phase: String = "idle"
        var done: Int64 = 0
        var total: Int64 = 0
        var failed: Int64 = 0
        var current: String?
        /// While mirroring: listing, checking (reading files for their
        /// hashes), importing, copying, renaming, trashing, purging or
        /// saving. While it changes files, done and total count only the
        /// kind step names.
        var step: String?
        /// While importing: files left for the next batches.
        var waiting: Int64?
        var error: String?
        var holder: String? // the device syncing, while this one waits
        var failures: [String]?
        var finished: String? // when the last sync ended
    }

    /// One of the library's folders; the primary comes first.
    struct Source: Decodable, Equatable, Identifiable {
        var id: String
        var type: String // rclone backend: "drive", "local", ...
        var remote: String
        var folder: String
        var primary = false
        var state: String? // secondaries: syncing, synced, paused, error
        var copies = 0
        var replaces = 0
        var deletes = 0
        var tagOnly: Int? // of replaces, files only retagged (same audio)
        var moves: Int? // files renamed into place on the folder's own storage
        var imports: Int? // files imported from the folder into the library
        var notImported: Int? // files kept on it and not imported; the list says why
        var restores: Int? // library files missing from the primary, copied back from it
        var plan: Int? // names the sync's plan that pendingChanges lists
        var choose: Bool? // an added folder's card: its changes can be applied in part, by kind
        var recent: Int? // when paused: files removed or replaced in the last day
        var limit: Int? // when paused: how many a day allows without asking
        var error: String?
        /// While syncing, once a sync ended: what it waits for, settling
        /// (files changed in the last minutes) or checking (files to read).
        var activity: String?
        var synced: String?
        var version: Int? // the index version a synced secondary matches
        /// Sync matches this secondary's paths ignoring case.
        var caseBlind: Bool?
        /// Files among the last few streamed that were read from it.
        var playing: [String]?

        var name: String { (folder as NSString).lastPathComponent }
    }

    var connected = false
    var folder = ""
    var dbPath = ""
    var dbEpoch: Int64 = 0
    var artDir = ""
    var streamBase = ""
    var tracks: Int64 = 0
    var job = Job()
    var sources: [Source]? = []
    var accounts: [String]? = []
    /// The Google accounts' addresses, where known.
    var accountEmails: [GoogleAccount]?
    struct GoogleAccount: Decodable, Equatable, Hashable {
        var remote: String
        var email: String
    }
    var protonAccounts: [ProtonAccount]? = []
    var notice: String?
    /// The folder that keeps this device's playlists (its Personal
    /// Folder); empty until one is picked.
    var personalFolder: String?
    /// A sync waits to ask whether the user moved this many files on the
    /// primary.
    struct Moves: Decodable, Equatable { var count: Int }
    var moves: Moves?
    var error: String?
    /// The background audio-hash pass's progress.
    var audioHashes: AudioHashes?
    /// A cloud that asked us to slow down (HTTP 429 or 503)
    /// in the last two minutes; its requests are retried after a wait.
    struct Throttle: Decodable, Equatable {
        var service: String
        var count: Int64
    }
    var throttled: [Throttle]?
    /// Debug logging: on until turned off in the Library menu.
    var debug: Bool? = false
    /// How many files a sync copies or imports at once.
    var transfers: Int?
    var logPath: String?

    /// A connected Proton account: at most one.
    struct ProtonAccount: Decodable, Equatable, Hashable {
        var remote: String
        var user: String
        var signedIn = false // false once Proton ended the session
    }

    var smbServers: [SMBServer]? = []
    /// An SMB server and user the core has a remote for. The password is
    /// in the keychain (SMBPassword), and given to the core at launch.
    struct SMBServer: Decodable, Equatable, Hashable {
        var remote: String
        var host: String
        var port = 445
        var user: String
        var domain: String?
        var hasPassword = false
    }

    struct AudioHashes: Decodable, Equatable {
        var running = false
        var hashed: Int64 = 0
        var total: Int64 = 0
        var failed: Int64 = 0 // couldn't hash this session
        var damaged: Int64 = 0 // marked damaged in the index
        var current: String? // the file being checked, from the library folder
        var position: Int64? // files before it this pass, of total
        var fileHashed: Int64? // File Hashes made this session, where the cloud listed none
    }

    var isBusy: Bool {
        ["opening", "listing", "indexing", "publishing", "mirroring", "promoting", "moving", "splitting"].contains(job.phase)
    }
}

struct CoreError: LocalizedError {
    let message: String
    var errorDescription: String? { message }
}

/// A thin Swift face on the C functions in cmd/mlcore. Every string the
/// core returns is copied and freed here.
enum Core {
    /// Takes ownership of a string the core returned.
    private static func take(_ p: UnsafeMutablePointer<CChar>?) -> String? {
        guard let p else { return nil }
        defer { MLFree(p) }
        return String(cString: p)
    }

    private static func check(_ p: UnsafeMutablePointer<CChar>?) throws {
        if let message = take(p) { throw CoreError(message: message) }
    }

    /// Starts the core, its saved sign-ins encrypted with configKey.
    static func start(dataDir: URL, configKey: String) throws {
        try check(dataDir.path.withCString { d in
            configKey.withCString { k in
                MLInit(UnsafeMutablePointer(mutating: d), UnsafeMutablePointer(mutating: k))
            }
        })
    }

    static func status() -> CoreStatus {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        guard let json = take(MLStatus()), let data = json.data(using: .utf8),
              let status = try? decoder.decode(CoreStatus.self, from: data)
        else { return CoreStatus(error: "the core returned an unreadable status") }
        return status
    }

    /// Opens Google's sign-in page in the browser and waits for the user.
    static func connectGoogleDrive() async throws {
        try await Task.detached { try check(MLConnectGoogleDrive()) }.value
    }

    /// Signs in to another Google account for a secondary; returns its
    /// remote name.
    static func addGoogleAccount() async throws -> String {
        struct Reply: Decodable { var remote: String?; var error: String? }
        return try await Task.detached {
            let json = take(MLAddGoogleAccount()) ?? "{}"
            let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
            if let error = reply.error { throw CoreError(message: error) }
            return reply.remote ?? ""
        }.value
    }

    /// What a Proton sign-in asks for next, besides the username and
    /// password.
    enum ProtonNeed: String { case twoFA = "2fa", mailbox, pin }

    struct ProtonSignInError: LocalizedError {
        let message: String
        let need: ProtonNeed?
        var or: ProtonNeed? = nil // asked for instead of need, if given
        var errorDescription: String? { message }
    }

    /// Signs in to Proton Drive; returns the remote's name. Throws
    /// ProtonSignInError, whose `need` says when a 2FA code or the
    /// mailbox password is needed too.
    /// pin is the security key's, and goes to the key only; nothing keeps it.
    static func connectProton(user: String, password: String, mailbox: String, code: String, pin: String) async throws -> String {
        struct Reply: Decodable { var remote: String?; var error: String?; var need: String?; var or: String? }
        return try await Task.detached {
            let json = user.withCString { u in
                password.withCString { p in
                    mailbox.withCString { m in
                        code.withCString { c in
                            pin.withCString { k in
                                take(MLConnectProton(UnsafeMutablePointer(mutating: u), UnsafeMutablePointer(mutating: p),
                                                     UnsafeMutablePointer(mutating: m), UnsafeMutablePointer(mutating: c),
                                                     UnsafeMutablePointer(mutating: k)))
                            }
                        }
                    }
                }
            } ?? "{}"
            let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
            if let error = reply.error {
                throw ProtonSignInError(message: error, need: reply.need.flatMap(ProtonNeed.init(rawValue:)),
                                        or: reply.or.flatMap(ProtonNeed.init(rawValue:)))
            }
            return reply.remote ?? ""
        }.value
    }

    /// What a Proton sign-in waits for its security key's touch for.
    enum KeyTouch: Int32 { case idle = 0, toPick = 1, toSign = 2 }
    static var protonKeyWaiting: KeyTouch { KeyTouch(rawValue: Int32(MLProtonKeyWaiting())) ?? .idle }

    /// Why a security key PIN can't be right, or nil. A YubiKey touched
    /// early types a 44-letter one-time code, which would cost a PIN try.
    static func securityKeyPINProblem(_ pin: String) -> String? {
        // A run of 32 or more modhex letters, in either case, anywhere in it.
        var run = 0
        for c in pin.lowercased() {
            run = "cbdefghijklnrtuv".contains(c) ? run + 1 : 0
            if run >= 32 {
                return "That has the code your key types when touched in it. Type the PIN alone, click Continue, and touch the key only when MediaLayer asks."
            }
        }
        if pin.count < 4 { return "A security key PIN has at least 4 characters." }
        return nil
    }

    /// Gives up the Proton sign-in under way.
    static func cancelProtonSignIn() { MLCancelProtonSignIn() }

    /// Lists folders on a connected account ("" for the primary's).
    static func listFolders(remote: String = "", in dir: String) async throws -> [String] {
        struct Reply: Decodable { var folders: [String]?; var error: String? }
        return try await Task.detached {
            let json = remote.withCString { r in
                dir.withCString { d in
                    take(MLListFolders(UnsafeMutablePointer(mutating: r), UnsafeMutablePointer(mutating: d)))
                }
            } ?? "{}"
            let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
            if let error = reply.error { throw CoreError(message: error) }
            return reply.folders ?? []
        }.value
    }

    static func setFolder(_ folder: String) throws {
        try check(folder.withCString { MLSetFolder(UnsafeMutablePointer(mutating: $0)) })
    }

    /// Picks the library folder on a connected remote, such as an SMB
    /// server's ("share/path").
    static func setFolder(_ folder: String, on remote: String) throws {
        try check(remote.withCString { r in
            folder.withCString { f in
                MLSetFolderOn(UnsafeMutablePointer(mutating: r), UnsafeMutablePointer(mutating: f))
            }
        })
    }

    /// Connects to an SMB server (port 0 for 445), checking the user
    /// name and password; returns the remote's name. The core keeps the
    /// password in memory only.
    static func addSMBServer(host: String, port: Int, user: String, domain: String, password: String) async throws -> String {
        struct Reply: Decodable { var remote: String?; var error: String? }
        return try await Task.detached {
            let json = host.withCString { h in
                user.withCString { u in
                    domain.withCString { d in
                        password.withCString { p in
                            take(MLAddSMBServer(UnsafeMutablePointer(mutating: h), Int32(port), UnsafeMutablePointer(mutating: u),
                                                UnsafeMutablePointer(mutating: d), UnsafeMutablePointer(mutating: p)))
                        }
                    }
                }
            } ?? "{}"
            let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
            if let error = reply.error { throw CoreError(message: error) }
            return reply.remote ?? ""
        }.value
    }

    /// Gives the core an SMB remote's password for this session.
    static func setSMBPassword(remote: String, password: String) {
        remote.withCString { r in
            password.withCString { p in
                MLSetSMBPassword(UnsafeMutablePointer(mutating: r), UnsafeMutablePointer(mutating: p))
            }
        }
    }

    /// Adds a secondary: a folder on a connected account, or with an empty
    /// remote, a local folder.
    static func addSecondary(remote: String, folder: String) throws {
        try check(remote.withCString { r in
            folder.withCString { f in
                MLAddSecondary(UnsafeMutablePointer(mutating: r), UnsafeMutablePointer(mutating: f))
            }
        })
    }

    static func removeSecondary(_ id: String) throws {
        try check(id.withCString { MLRemoveSecondary(UnsafeMutablePointer(mutating: $0)) })
    }

    /// One file in the last sync's plan for a source (MLPendingChanges).
    struct PendingChange: Decodable {
        var list: String // import, rename, copy, replace, trash, restore, not imported
        var path: String?
        var to: String?
        var reason: String?
    }

    /// The last sync's plan for a source, file by file.
    static func pendingChanges(_ id: String) throws -> (changes: [PendingChange], plan: Int) {
        struct Reply: Decodable { var changes: [PendingChange]?; var plan: Int?; var error: String? }
        let json = id.withCString { take(MLPendingChanges(UnsafeMutablePointer(mutating: $0))) } ?? "{}"
        let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
        if let error = reply.error { throw CoreError(message: error) }
        return (reply.changes ?? [], reply.plan ?? 0)
    }

    /// Applies a paused source's changes; except lists the kinds an
    /// added folder's card leaves out ("rename", "copy", "replace",
    /// "trash", "import"), which its card then shows again.
    static func approveChanges(_ id: String, except: [String] = []) throws {
        if except.isEmpty {
            try check(id.withCString { MLApproveChanges(UnsafeMutablePointer(mutating: $0)) })
            return
        }
        let json = String(decoding: try JSONEncoder().encode(except), as: UTF8.self)
        try check(id.withCString { i in
            json.withCString { j in
                MLApproveChangesExcept(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: j))
            }
        })
    }

    /// Answers the status's question about moved files.
    static func answerMoves(_ yes: Bool) throws {
        try check(MLAnswerMoves(yes ? 1 : 0))
    }

    static func promote(_ id: String) throws {
        try check(id.withCString { MLPromote(UnsafeMutablePointer(mutating: $0)) })
    }

    static func moveSource(_ id: String, into: String, name: String) throws {
        try check(id.withCString { i in
            into.withCString { d in
                name.withCString { n in
                    MLMoveSource(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: d),
                                 UnsafeMutablePointer(mutating: n))
                }
            }
        })
    }

    /// Gets the core ready to quit, within timeout seconds: the running
    /// job stops and frees the sync lock for other devices.
    static func quit(timeout: TimeInterval) {
        MLQuit(Int32(timeout * 1000))
    }

    static func startSync() throws {
        try check(MLStartSync())
    }

    static func setDebug(_ on: Bool) throws {
        try check(MLSetDebug(on ? 1 : 0))
    }

    static func setTransfers(_ n: Int) throws {
        try check(MLSetTransfers(Int32(n)))
    }

    /// Looks up a track's cloud file in the background, ahead of playing it.
    static func prepare(_ fileID: String) {
        fileID.withCString { MLPrepare(UnsafeMutablePointer(mutating: $0)) }
    }

    // MARK: Playlists
    //
    // The core keeps playlists in this device's file in the Personal
    // Folder, joined with other devices' files in the same folder; the
    // library opens only once one is picked. Positions count from 0 over
    // all of a playlist's items, including ones whose file is missing;
    // `before` is the position to insert or move in front of, -1 for the end.

    /// The playlists from the Personal Folder. `on` is false while no
    /// folder is picked.
    static func playlists() -> (on: Bool, lists: [Playlist], error: String?) {
        struct Item: Decodable { var id: String; var name: String; var items: [String]? }
        struct Reply: Decodable { var on: Bool?; var playlists: [Item]?; var error: String? }
        guard let json = take(MLPlaylists()), let data = json.data(using: .utf8),
              let reply = try? JSONDecoder().decode(Reply.self, from: data)
        else { return (false, [], "The core's playlists couldn't be read.") }
        let lists = (reply.playlists ?? []).map { Playlist(id: $0.id, name: $0.name, items: $0.items ?? []) }
        return (reply.on ?? false, lists, reply.error)
    }

    /// Picks the folder that keeps the playlists, and moves the index's
    /// playlists there the first time.
    static func setPersonalFolder(_ path: String) throws {
        try check(path.withCString { MLSetPersonalFolder(UnsafeMutablePointer(mutating: $0)) })
    }

    private static func json<T: Encodable>(_ value: T) -> String {
        (try? JSONEncoder().encode(value)).map { String(decoding: $0, as: UTF8.self) } ?? "[]"
    }

    /// Makes an empty playlist and returns its id.
    static func createPlaylist(name: String) throws -> String {
        struct Reply: Decodable { var id: String?; var error: String? }
        let json = name.withCString { take(MLCreatePlaylist(UnsafeMutablePointer(mutating: $0))) } ?? "{}"
        let reply = try JSONDecoder().decode(Reply.self, from: Data(json.utf8))
        if let error = reply.error { throw CoreError(message: error) }
        guard let id = reply.id else { throw CoreError(message: "the core returned no playlist id") }
        return id
    }

    static func renamePlaylist(_ id: String, to name: String) throws {
        try check(id.withCString { i in
            name.withCString { n in
                MLRenamePlaylist(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: n))
            }
        })
    }

    static func deletePlaylist(_ id: String) throws {
        try check(id.withCString { MLDeletePlaylist(UnsafeMutablePointer(mutating: $0)) })
    }

    /// Removes the items whose file is missing from the library.
    static func removeMissingFromPlaylist(_ id: String) throws {
        try check(id.withCString { MLRemoveMissingFromPlaylist(UnsafeMutablePointer(mutating: $0)) })
    }

    static func addToPlaylist(_ id: String, fileIDs: [String], before: Int = -1) throws {
        let ids = json(fileIDs)
        try check(id.withCString { i in
            ids.withCString { f in
                MLAddToPlaylist(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: f), Int32(before))
            }
        })
    }

    static func removeFromPlaylist(_ id: String, positions: [Int]) throws {
        let list = json(positions)
        try check(id.withCString { i in
            list.withCString { p in
                MLRemoveFromPlaylist(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: p))
            }
        })
    }

    static func movePlaylistItems(_ id: String, positions: [Int], before: Int) throws {
        let list = json(positions)
        try check(id.withCString { i in
            list.withCString { p in
                MLMovePlaylistItems(UnsafeMutablePointer(mutating: i), UnsafeMutablePointer(mutating: p), Int32(before))
            }
        })
    }

    // MARK: Delete and the Trash
    //
    // A delete, a Restore and Empty Trash each wait for a sync, which the
    // core starts; the Trash view is as the last sync saw it.

    /// The newest entries of the activity log, newest first.
    static func activity(limit: Int = 500) -> [ActivityEntry] {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        decoder.dateDecodingStrategy = .iso8601withFraction
        guard let json = take(MLActivity(Int32(limit))), let data = json.data(using: .utf8),
              let entries = try? decoder.decode([ActivityEntry].self, from: data)
        else { return [] }
        return entries
    }

    /// The deleted tracks, by path.
    static func trash() -> [TrashEntry] {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        decoder.dateDecodingStrategy = .iso8601withFraction
        guard let json = take(MLTrash()), let data = json.data(using: .utf8),
              let entries = try? decoder.decode([TrashEntry].self, from: data)
        else { return [] }
        return entries
    }

    /// Deletes files from the library: each goes to the trash of every
    /// source, for 30 days.
    static func deleteTracks(fileIDs: [String]) throws {
        let ids = json(fileIDs)
        try check(ids.withCString { MLDeleteTracks(UnsafeMutablePointer(mutating: $0)) })
    }

    /// Splits the files of these cue sheets' tracks into a file per track:
    /// the next sync writes them, then moves each file to every source's
    /// trash.
    static func splitTracks(_ trackIDs: [String]) throws {
        let ids = json(trackIDs)
        try check(ids.withCString { MLSplitTracks(UnsafeMutablePointer(mutating: $0)) })
    }

    static func restoreFromTrash(_ ids: [Int64]) throws {
        let list = json(ids)
        try check(list.withCString { MLRestoreFromTrash(UnsafeMutablePointer(mutating: $0)) })
    }

    /// Deletes these tracks from every source's trash, for good.
    static func emptyTrash(_ ids: [Int64]) throws {
        let list = json(ids)
        try check(list.withCString { MLEmptyTrash(UnsafeMutablePointer(mutating: $0)) })
    }
}

/// One entry of the activity log: what MediaLayer did, and when.
struct ActivityEntry: Decodable, Equatable, Hashable, Identifiable {
    var at: Date
    /// sync, index, save, error, notice, user, recover or lock.
    var kind: String
    var text: String
    var details: [String]?

    /// Stays the same as newer entries arrive, so an opened row stays open.
    var id: String { "\(at.timeIntervalSince1970)|\(kind)|\(text)" }
}

/// A deleted track in the Trash view (core.TrashEntry).

struct TrashEntry: Decodable, Equatable, Identifiable, Hashable {
    var id: Int64
    var path: String
    var title: String?
    var artist: String?
    var album: String?
    var genre: String?
    var composer: String?
    var deletedAt: Date
    var device: String?
    /// How long the newest copy stays in a trash.
    var daysLeft: Int
    /// How many trashes hold a copy.
    var copies: Int
    /// No source with a copy can be reached now, so Restore waits.
    var offline: Bool?
}

extension JSONDecoder.DateDecodingStrategy {
    /// RFC 3339 times as Go writes them, with or without a fraction.
    static let iso8601withFraction = custom { decoder in
        let s = try decoder.singleValueContainer().decode(String.self)
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = f.date(from: s) { return d }
        f.formatOptions = [.withInternetDateTime]
        if let d = f.date(from: s) { return d }
        throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "not a time: \(s)"))
    }
}
