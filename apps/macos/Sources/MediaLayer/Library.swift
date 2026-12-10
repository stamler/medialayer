import AppKit
import Foundation
import ImageIO
import SQLite3

/// One row of the Songs table. Text fields are "" when the file has no
/// such tag, so every column sorts. A file a cue sheet splits shows as
/// one row for each of its tracks (`part` 1 and up), with the id
/// "<file id>-<part>"; any other file is one row, `part` 0.
struct Track: Identifiable, Hashable {
    let id: String
    let path: String
    let format: String
    let size: Int64
    let durationMS: Int64
    let sampleRate: Int
    let bitDepth: Int
    let title: String
    let artist: String
    let albumArtist: String
    let album: String
    let genre: String
    let composer: String
    let trackNumber: Int
    let discNumber: Int
    let year: String
    let artSHA: String? // hex SHA-256 of the cover, front cover first
    let mtimeMS: Int64 // the file's modification time on the primary
    /// When the file entered the library (the index's added_at), in Unix
    /// ms; 0 if the index doesn't say.
    var addedMS: Int64 = 0
    /// Lowercase hex SHA-256 of the whole file, as the cloud lists it, and
    /// of its audio alone (tags skipped); "" until known.
    var fileSHA = ""
    var audioSHA = ""
    /// Why the audio doesn't decode, when the hash pass found the file
    /// damaged; "" otherwise.
    var audioError = ""
    /// When the audio was last checked (hashed or found damaged), in Unix
    /// ms; 0 if never.
    var audioCheckedMS: Int64 = 0
    /// The track's number in its file's cue sheet; 0 for a whole file.
    var part = 0

    /// What the hash pass found: the Integrity column.
    enum AudioCheck: Int, Comparable {
        case damaged, unchecked, verified // in sort order: damaged first

        static func < (a: AudioCheck, b: AudioCheck) -> Bool { a.rawValue < b.rawValue }
    }

    /// A hash wins over a damage mark: a device on an older release
    /// records a hash without clearing the mark.
    var audioCheck: AudioCheck {
        if !audioSHA.isEmpty { return .verified }
        return audioError.isEmpty ? .unchecked : .damaged
    }

    /// The artist the Artists column groups by, as iTunes does.
    var browseArtist: String { albumArtist.isEmpty ? artist : albumArtist }
    var displayTitle: String { title.isEmpty ? (path as NSString).lastPathComponent : title }
    /// Average bit rate in kbit/s, from the file's size, so it includes
    /// tags and cover art.
    var bitRate: Int64 { durationMS > 0 ? size * 8 / durationMS : 0 }
}

// Debug copies of tracks, for MEDIALAYER_FAKE_TRACKS (AppModel). A copy's
// id is its original's, a mark and the copy's number, so every row is
// distinct; anything that goes to the core uses fileID, the original's.
extension Track {
    static let fakeMark: Character = "\u{1F}" // never in a file id

    /// The id the core knows this track's file by.
    var fileID: String { Track.fileID(of: id) }
    /// The id the core knows this track by: its file's, or for a track of
    /// a cue sheet, "<file id>-<part>".
    var coreID: String { Track.coreID(of: id) }

    static func coreID(of id: String) -> String {
        guard let i = id.firstIndex(of: fakeMark) else { return id }
        return String(id[..<i])
    }

    /// File ids are ULIDs, which never hold "-".
    static func fileID(of id: String) -> String {
        let core = coreID(of: id)
        guard let i = core.firstIndex(of: "-") else { return core }
        return String(core[..<i])
    }

    /// Copy `n` of this track. Its artist, album artist and album get the
    /// number too, so the column browser grows as a real library would.
    func fakeCopy(_ n: Int) -> Track {
        func numbered(_ s: String) -> String { s.isEmpty ? s : "\(s) \(n)" }
        return Track(
            id: "\(id)\(Track.fakeMark)\(n)", path: path, format: format, size: size, durationMS: durationMS,
            sampleRate: sampleRate, bitDepth: bitDepth, title: title, artist: numbered(artist),
            albumArtist: numbered(albumArtist), album: numbered(album), genre: genre, composer: composer,
            trackNumber: trackNumber, discNumber: discNumber, year: year, artSHA: artSHA, mtimeMS: mtimeMS,
            addedMS: addedMS, fileSHA: fileSHA, audioSHA: audioSHA, audioError: audioError,
            audioCheckedMS: audioCheckedMS, part: part
        )
    }
}

/// The index's version, read with the tracks. `dirty` means the index has
/// changed since that version was made.
struct IndexVersion: Equatable {
    var version = 0
    var dirty = false
    /// The changes since that version include file rows.
    var filesDirty = false
    /// The files are as that version has them.
    var filesMatchVersion: Bool { !dirty || !filesDirty }
}

/// Reads the index the Go core writes. The database is in WAL mode, so
/// reading here never blocks the indexer.
final class LibraryDB {
    private var db: OpaquePointer?

    init(path: String) throws {
        guard sqlite3_open_v2(path, &db, SQLITE_OPEN_READONLY | SQLITE_OPEN_FULLMUTEX, nil) == SQLITE_OK else {
            let message = db.map { String(cString: sqlite3_errmsg($0)) } ?? "cannot open"
            sqlite3_close(db)
            db = nil // deinit must not close it again
            throw CoreError(message: "open \(path): \(message)")
        }
        sqlite3_busy_timeout(db, 2000)
    }

    deinit { sqlite3_close(db) }

    private static let tagColumns = ["TITLE", "ARTIST", "ALBUMARTIST", "ALBUM", "GENRE", "COMPOSER",
                                     "TRACKNUMBER", "DISCNUMBER", "DATE"]

    /// Whether a query finds a row: for what an index made by an older
    /// core lacks.
    private func exists(_ sql: String) -> Bool {
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else { return false }
        defer { sqlite3_finalize(stmt) }
        return sqlite3_step(stmt) == SQLITE_ROW
    }

    /// Whether the index's file table has added_at. An index the core
    /// hasn't opened since that column came in lacks it.
    private func hasAddedAt() -> Bool {
        exists("SELECT 1 FROM pragma_table_info('file') WHERE name = 'added_at'")
    }

    /// Whether the index has the tables of cue sheets' tracks.
    private func hasParts() -> Bool {
        exists("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'part_tag'")
    }

    func tracks() throws -> [Track] {
        let added = hasAddedAt() ? "f.added_at" : "NULL"
        func tag(_ key: String) -> String {
            "(SELECT value FROM tag WHERE file_id = f.id AND key = '\(key)' ORDER BY seq LIMIT 1)"
        }
        let common = """
            (SELECT hex(art_sha256) FROM file_art WHERE file_id = f.id ORDER BY role <> 3, role LIMIT 1),
              f.mtime, lower(hex(f.sha256)), lower(hex(f.audio_sha256)), f.audio_error, f.audio_checked, \(added)
            """
        var sql = """
            SELECT f.id, f.path, f.format, f.size, f.duration_ms, f.sample_rate, f.bit_depth,
              \(Self.tagColumns.map(tag).joined(separator: ", ")), \(common), 0
            FROM file f WHERE f.missing = 0
            """
        if hasParts() {
            // A cue sheet's track: its own tags, then its file's; its length
            // from its start to the next track's (CD frames, 1/75 s), and a
            // share of the file's size in proportion.
            let partTags = Self.tagColumns.map {
                "coalesce((SELECT value FROM part_tag WHERE file_id = f.id AND number = p.number AND key = '\($0)' " +
                    "ORDER BY seq LIMIT 1), \(tag($0)))"
            }.joined(separator: ", ")
            sql = """
                WITH pt AS (SELECT q.file_id, q.number, CASE WHEN q.end_frame IS NULL
                    THEN max(coalesce(f.duration_ms, 0) - q.start_frame * 1000 / 75, 0)
                    ELSE (q.end_frame - q.start_frame) * 1000 / 75 END AS ms
                  FROM part q JOIN file f ON f.id = q.file_id)
                \(sql) AND NOT EXISTS (SELECT 1 FROM part q WHERE q.file_id = f.id)
                UNION ALL
                SELECT f.id || '-' || p.number, f.path, f.format,
                  CASE WHEN f.duration_ms > 0 THEN f.size * p.ms / f.duration_ms ELSE 0 END,
                  p.ms, f.sample_rate, f.bit_depth, \(partTags), \(common), p.number
                FROM pt p JOIN file f ON f.id = p.file_id WHERE f.missing = 0
                """
        }
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, sql, -1, &stmt, nil) == SQLITE_OK else {
            throw CoreError(message: String(cString: sqlite3_errmsg(db)))
        }
        defer { sqlite3_finalize(stmt) }
        func text(_ i: Int32) -> String {
            sqlite3_column_text(stmt, i).map { String(cString: $0) } ?? ""
        }
        func leadingInt(_ s: String) -> Int { Int(s.prefix { $0.isNumber }) ?? 0 }
        var out: [Track] = []
        var rc = sqlite3_step(stmt)
        while rc == SQLITE_ROW {
            let art = text(16)
            out.append(Track(
                id: text(0), path: text(1), format: text(2),
                size: sqlite3_column_int64(stmt, 3), durationMS: sqlite3_column_int64(stmt, 4),
                sampleRate: Int(sqlite3_column_int(stmt, 5)), bitDepth: Int(sqlite3_column_int(stmt, 6)),
                title: text(7), artist: text(8), albumArtist: text(9), album: text(10),
                genre: text(11), composer: text(12),
                trackNumber: leadingInt(text(13)), discNumber: leadingInt(text(14)),
                year: String(text(15).prefix(4)), artSHA: art.isEmpty ? nil : art,
                mtimeMS: sqlite3_column_int64(stmt, 17), addedMS: sqlite3_column_int64(stmt, 22),
                fileSHA: text(18), audioSHA: text(19), audioError: text(20),
                audioCheckedMS: sqlite3_column_int64(stmt, 21), part: Int(sqlite3_column_int(stmt, 23))
            ))
            rc = sqlite3_step(stmt)
        }
        guard rc == SQLITE_DONE else { throw CoreError(message: String(cString: sqlite3_errmsg(db))) }
        return out
    }

    /// The tracks and the index version they belong to, read in one
    /// transaction so the indexer can't change the index in between.
    func tracksWithVersion() throws -> (tracks: [Track], version: IndexVersion) {
        guard sqlite3_exec(db, "BEGIN", nil, nil, nil) == SQLITE_OK else {
            throw CoreError(message: String(cString: sqlite3_errmsg(db)))
        }
        defer {
            // A transaction left open would pin this read's snapshot, and
            // the app would never see the index change again.
            if sqlite3_exec(db, "COMMIT", nil, nil, nil) != SQLITE_OK {
                sqlite3_exec(db, "ROLLBACK", nil, nil, nil)
            }
        }
        var version = IndexVersion()
        var stmt: OpaquePointer?
        guard sqlite3_prepare_v2(db, "SELECT key, value FROM meta WHERE key IN ('version', 'dirty', 'files_dirty')",
                                 -1, &stmt, nil) == SQLITE_OK else {
            throw CoreError(message: String(cString: sqlite3_errmsg(db)))
        }
        while sqlite3_step(stmt) == SQLITE_ROW {
            let key = sqlite3_column_text(stmt, 0).map { String(cString: $0) } ?? ""
            let value = sqlite3_column_text(stmt, 1).map { String(cString: $0) } ?? ""
            if key == "version" { version.version = Int(value) ?? 0 }
            if key == "dirty" { version.dirty = value == "1" }
            if key == "files_dirty" { version.filesDirty = value != "0" }
        }
        sqlite3_finalize(stmt)
        return (try tracks(), version)
    }

    /// Where an image lives in the art packs.
    func artLocation(sha: String) -> (pack: String, offset: Int64, length: Int64)? {
        var stmt: OpaquePointer?
        guard let blob = Data(hex: sha),
              sqlite3_prepare_v2(db, "SELECT pack, pack_offset, pack_length FROM art WHERE sha256 = ?",
                                 -1, &stmt, nil) == SQLITE_OK else { return nil }
        defer { sqlite3_finalize(stmt) }
        let transient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)
        _ = blob.withUnsafeBytes { sqlite3_bind_blob(stmt, 1, $0.baseAddress, Int32(blob.count), transient) }
        guard sqlite3_step(stmt) == SQLITE_ROW, let pack = sqlite3_column_text(stmt, 0) else { return nil }
        return (String(cString: pack), sqlite3_column_int64(stmt, 1), sqlite3_column_int64(stmt, 2))
    }
}

/// Loads covers from the art packs and keeps small thumbnails in memory.
/// The cache is bounded by the bytes of its decoded images. Requests for
/// one image at one size share a single decode, and a request nobody
/// waits for any more (its row scrolled away) is cancelled before it runs.
@MainActor
final class ArtCache {
    private let cache: NSCache<NSString, NSImage> = {
        let c = NSCache<NSString, NSImage>()
        c.totalCostLimit = 32 << 20 // decoded bytes; a 36-pixel thumbnail is about 5 KB
        c.countLimit = 4000
        return c
    }()
    private let queue: OperationQueue = {
        let q = OperationQueue()
        q.maxConcurrentOperationCount = 4
        q.qualityOfService = .userInitiated
        return q
    }()

    /// A decode under way and the callers waiting for it.
    private struct Request {
        let op: Operation
        var waiters: [Int: CheckedContinuation<NSImage?, Never>]
    }
    private var requests: [String: Request] = [:]
    private var nextWaiter = 0

    var db: LibraryDB?
    var artDir = ""

    private static func key(_ sha: String, _ size: Int) -> String { "\(sha)-\(size)" }

    func cached(_ sha: String, size: Int) -> NSImage? {
        cache.object(forKey: Self.key(sha, size) as NSString)
    }

    /// A thumbnail at most `size` pixels on its long side, or nil if there
    /// is none or the calling task was cancelled.
    func image(_ sha: String, size: Int) async -> NSImage? {
        let key = Self.key(sha, size)
        if let hit = cache.object(forKey: key as NSString) { return hit }
        guard let libraryDB = db, !artDir.isEmpty else { return nil }
        // The decode runs off the main actor. NSCache is thread-safe, and
        // LibraryDB only reads, through a connection opened read-only with
        // SQLITE_OPEN_FULLMUTEX; neither type is marked Sendable.
        nonisolated(unsafe) let db = libraryDB
        nonisolated(unsafe) let cache = self.cache
        let dir = artDir
        let waiter = nextWaiter
        nextWaiter += 1
        return await withTaskCancellationHandler {
            await withCheckedContinuation { (done: CheckedContinuation<NSImage?, Never>) in
                if Task.isCancelled { return done.resume(returning: nil) }
                if requests[key] != nil {
                    requests[key]!.waiters[waiter] = done
                    return
                }
                let op = BlockOperation()
                op.addExecutionBlock { [weak op] in
                    guard let op, !op.isCancelled else { return }
                    let image = Self.decode(db: db, dir: dir, sha: sha, size: size)
                    if let image { cache.setObject(image, forKey: key as NSString, cost: size * size * 4) } // at most
                    DispatchQueue.main.async {
                        MainActor.assumeIsolated { self.finish(key, op: op, image: image) }
                    }
                }
                requests[key] = Request(op: op, waiters: [waiter: done])
                queue.addOperation(op)
            }
        } onCancel: {
            Task { @MainActor in self.cancel(key, waiter: waiter) }
        }
    }

    private func finish(_ key: String, op: Operation, image: NSImage?) {
        guard let r = requests[key], r.op === op else { return } // cancelled, or replaced since
        requests[key] = nil
        for done in r.waiters.values { done.resume(returning: image) }
    }

    private func cancel(_ key: String, waiter: Int) {
        guard var r = requests[key], let done = r.waiters.removeValue(forKey: waiter) else { return }
        done.resume(returning: nil)
        if r.waiters.isEmpty {
            r.op.cancel()
            requests[key] = nil
        } else {
            requests[key] = r
        }
    }

    nonisolated private static func decode(db: LibraryDB, dir: String, sha: String, size: Int) -> NSImage? {
        guard let loc = db.artLocation(sha: sha),
              let fh = FileHandle(forReadingAtPath: (dir as NSString).appendingPathComponent(loc.pack))
        else { return nil }
        defer { try? fh.close() }
        try? fh.seek(toOffset: UInt64(loc.offset))
        guard let data = try? fh.read(upToCount: Int(loc.length)),
              let src = CGImageSourceCreateWithData(data as CFData, nil),
              let cg = CGImageSourceCreateThumbnailAtIndex(src, 0, [
                  kCGImageSourceCreateThumbnailFromImageAlways: true,
                  kCGImageSourceThumbnailMaxPixelSize: size,
                  kCGImageSourceCreateThumbnailWithTransform: true,
              ] as CFDictionary)
        else { return nil }
        return NSImage(cgImage: cg, size: .zero)
    }
}

extension Data {
    /// Decodes a hex string, as SQLite's hex() writes it.
    init?(hex: String) {
        guard hex.count % 2 == 0 else { return nil }
        var bytes = [UInt8]()
        bytes.reserveCapacity(hex.count / 2)
        var it = hex.makeIterator()
        while let a = it.next(), let b = it.next() {
            guard let byte = UInt8(String([a, b]), radix: 16) else { return nil }
            bytes.append(byte)
        }
        self.init(bytes)
    }
}
