import AppKit
import SwiftUI

/// Lets the core stop its job and free the sync lock before the app
/// quits, without holding the quit up for long.
final class AppDelegate: NSObject, NSApplicationDelegate {
    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        DispatchQueue.global(qos: .userInitiated).async {
            Core.quit(timeout: 3)
            DispatchQueue.main.async { sender.reply(toApplicationShouldTerminate: true) }
        }
        return .terminateLater
    }
}

@main
struct MediaLayerApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    // @State, not @StateObject: the scene doesn't observe the model, so a
    // change to it doesn't rebuild the scene and its menus. The menus
    // that show the model's state observe it themselves.
    @State private var model = AppModel()

    var body: some Scene {
        WindowGroup("MediaLayer") {
            ContentView()
                .environmentObject(model)
                .environmentObject(model.statusModel)
                .environmentObject(model.browse)
                .environmentObject(model.player)
                .environmentObject(model.player.clock)
                .frame(minWidth: ToolbarLayout.windowMinWidth, minHeight: 480)
        }
        .commands {
            SidebarCommands()
            PlaylistCommands(model: model, core: model.statusModel)
            LibraryCommands(model: model, core: model.statusModel)
            CommandGroup(after: .toolbar) { ColumnsMenu(columns: model.columns) }
            CommandMenu("Controls") {
                // Space is handled by AppModel's key monitor; a bare-Space
                // menu shortcut could take spaces from text fields.
                Button("Play/Pause") { model.player.toggle() }
                Button("Next") { model.player.next() }
                    .keyboardShortcut(.rightArrow)
                Button("Previous") { model.player.previous() }
                    .keyboardShortcut(.leftArrow)
            }
        }
    }
}

/// Edit > Find and the Library menu, which depend on the core's status.
struct LibraryCommands: Commands {
    @ObservedObject var model: AppModel
    @ObservedObject var core: StatusModel

    var body: some Commands {
        CommandGroup(after: .textEditing) {
            Button("Find") { model.focusSearch() }
                .keyboardShortcut("f")
                .disabled(core.status.folder.isEmpty)
        }
        CommandMenu("Library") {
            Button("Update Library") { model.resync() }
                .keyboardShortcut("r")
                .disabled(core.status.folder.isEmpty || core.status.isBusy)
            Button("Choose Music Folder…") { model.choosingFolder = true }
                .disabled(!core.status.connected || core.status.isBusy)
            Button("Choose Playlists Folder…") {
                do { try model.choosePersonalFolder() } catch { model.playlistError = error.localizedDescription }
            }
            .disabled(!model.showsLibrary)
            Button("Add Source…") { model.addingSource = true }
                .disabled(core.status.folder.isEmpty || core.status.isBusy)
            Picker("Files at Once", selection: Binding(get: { core.status.transfers ?? 3 }, set: { n in
                do { try Core.setTransfers(n) } catch { NSSound.beep() }
                model.refresh()
            })) {
                ForEach([1, 2, 3, 4, 6, 8], id: \.self) { n in Text("\(n)").tag(n) }
            }
            .help("How many files a sync uploads or copies at once. Takes effect from the next sync.")
            Divider()
            Toggle("Debug Logging", isOn: Binding(get: { core.status.debug ?? false }, set: { on in
                do { try Core.setDebug(on) } catch { NSSound.beep() }
                model.refresh()
            }))
            Button("Show Log in Finder") {
                if let p = core.status.logPath {
                    NSWorkspace.shared.activateFileViewerSelecting([URL(fileURLWithPath: p)])
                }
            }
            .disabled(core.status.logPath == nil)
        }
    }
}

struct ContentView: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel

    var body: some View {
        if let error = model.startError {
            ContentUnavailableView("MediaLayer could not start", systemImage: "exclamationmark.triangle",
                                   description: Text(error))
        } else if !core.status.connected {
            ConnectView()
        } else if core.status.folder.isEmpty || model.choosingFolder {
            FolderPicker()
        } else if (core.status.personalFolder ?? "").isEmpty {
            PersonalFolderSetup()
        } else {
            LibraryView().modifier(MovesQuestion())
        }
    }
}

/// Asks whether the user moved files on the primary: a sync found new
/// files with the same name, size and time as library files gone from
/// their paths, and waits for the answer before reading them.
struct MovesQuestion: ViewModifier {
    @EnvironmentObject var core: StatusModel
    @State private var answered = false // until the core's status catches up
    @State private var error: String?

    func body(content: Content) -> some View {
        let n = core.status.moves?.count ?? 0
        content
            .alert("Did you move \(n) \(n == 1 ? "file" : "files")?",
                   isPresented: Binding(get: { n > 0 && !answered }, set: { _ in })) {
                Button("Yes, I Moved Them") { answer(true) }
                Button("No, Check Them") { answer(false) }
            } message: {
                Text("\(n == 1 ? "A file" : "\(n) files") on the primary \(n == 1 ? "has" : "have") the same name, size and date as \(n == 1 ? "a song" : "songs") gone from \(n == 1 ? "its" : "their") old place. If you moved them, MediaLayer keeps what it knows of them and doesn't download them again to check. If not, each is downloaded and checked.")
            }
            // After a failed answer, the question comes back once this is
            // dismissed.
            .alert("Couldn't answer", isPresented: Binding(get: { error != nil },
                                                           set: { if !$0 { error = nil; answered = false } })) {
            } message: { Text(error ?? "") }
            .onChange(of: n) { _, now in if now == 0 { answered = false } }
    }

    private func answer(_ yes: Bool) {
        answered = true
        do { try Core.answerMoves(yes) } catch { self.error = error.localizedDescription }
    }
}

// MARK: - Setup

/// Asks for the Personal Folder, which keeps this Mac's playlists, play
/// history and play counts, before the library opens (spec R23).
struct PersonalFolderSetup: View {
    @EnvironmentObject var model: AppModel
    @State private var error: String?

    var body: some View {
        ContentUnavailableView {
            Label("Choose a folder for your playlists", systemImage: "folder.badge.person.crop")
        } description: {
            Text("MediaLayer keeps your playlists, play history and play counts there. A folder in iCloud Drive keeps them on your other devices too. It can't be inside a music folder.")
        } actions: {
            Button("Choose Folder…") {
                do { try model.choosePersonalFolder() } catch { self.error = error.localizedDescription }
            }
            .keyboardShortcut(.defaultAction)
        }
        .alert("Couldn't use that folder", isPresented: Binding(get: { error != nil }, set: { if !$0 { error = nil } })) {
        } message: { Text(error ?? "") }
    }
}

struct ConnectView: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel
    @State private var working = false
    @State private var smb = false
    @State private var error: String?

    /// The primary is on an SMB server and only its password is missing.
    private var smbPrimary: CoreStatus.SMBServer? {
        let primary = core.status.sources?.first { $0.primary }?.remote
        return core.status.smbServers?.first { $0.remote == primary }
    }

    var body: some View {
        Group {
            if let server = smbPrimary {
                signInAgain(server)
            } else {
                welcome
            }
        }
        .sheet(isPresented: $smb) { SMBPrimarySheet() }
    }

    private func signInAgain(_ server: CoreStatus.SMBServer) -> some View {
        VStack(spacing: 16) {
            Image(systemName: "server.rack").font(.system(size: 56)).foregroundStyle(.secondary)
            Text("Sign in to \(server.host)").font(.largeTitle)
            Text("Your library is on this network share, and MediaLayer needs the password for \(server.user).")
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .frame(maxWidth: 460)
            Button {
                smb = true
            } label: {
                Label("Sign In", systemImage: "server.rack").frame(minWidth: 220)
            }
            .controlSize(.large)
            .buttonStyle(.borderedProminent)
        }
        .padding(40)
    }

    private var welcome: some View {
        VStack(spacing: 16) {
            Image(systemName: "music.note.house").font(.system(size: 56)).foregroundStyle(.secondary)
            Text("Welcome to MediaLayer").font(.largeTitle)
            Text("Connect the cloud or the network share that holds your music.")
                .foregroundStyle(.secondary)
            Button {
                working = true
                error = nil
                Task {
                    do { try await model.connect() } catch { self.error = error.localizedDescription }
                    working = false
                }
            } label: {
                Label(working ? "Waiting for Google…" : "Connect Google Drive", systemImage: "icloud")
                    .frame(minWidth: 220)
            }
            .controlSize(.large)
            .buttonStyle(.borderedProminent)
            .disabled(working)
            Button {
                error = nil
                smb = true
            } label: {
                Label("Use a network share (SMB)", systemImage: "server.rack").frame(minWidth: 220)
            }
            .controlSize(.large)
            .disabled(working)
            if let error { Text(error).foregroundStyle(.red).textSelection(.enabled) }
        }
        .padding(40)
    }
}

/// Makes a folder on an SMB share the primary: signs in to the server,
/// then picks the folder. When the primary is on a share already and
/// only its password is missing, signing in is all it takes.
struct SMBPrimarySheet: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel
    @Environment(\.dismiss) private var dismiss
    @State private var server: CoreStatus.SMBServer?

    var body: some View {
        if let server {
            DriveFolderPicker(
                remote: server.remote,
                rootName: server.host,
                title: "Pick your music folder",
                message: "Pick a folder inside one of the server's shares. MediaLayer reads tags and covers from it and keeps its index in a hidden .medialayer folder inside it.",
                onCancel: { self.server = nil }
            ) { folder in
                try model.useFolder(folder, on: server.remote)
                dismiss()
            }
            .frame(width: 560, height: 480)
        } else {
            // The primary's server when the primary is on a share and only
            // its password is missing; otherwise the first one known.
            let primary = core.status.sources?.first { $0.primary }?.remote
            let saved = core.status.smbServers?.first { $0.remote == primary } ?? core.status.smbServers?.first
            SMBSignInView(host: saved?.host ?? "", port: saved?.port ?? 445, user: saved?.user ?? "",
                          domain: saved?.domain ?? "", onCancel: { dismiss() }) { remote in
                let s = Core.status()
                if s.connected && !s.folder.isEmpty {
                    // The primary was on this server: back to the library,
                    // with the sync launch skipped while it couldn't open.
                    model.resync()
                    dismiss()
                } else {
                    server = s.smbServers?.first { $0.remote == remote }
                        ?? CoreStatus.SMBServer(remote: remote, host: "Network share", user: "")
                }
            }
            .frame(width: 460)
        }
    }
}

/// Picks the primary music folder.
struct FolderPicker: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel

    /// The primary's SMB server, if it is on one: the folder is picked
    /// there, not in Google Drive.
    private var smb: CoreStatus.SMBServer? {
        let primary = core.status.sources?.first { $0.primary }?.remote
        return core.status.smbServers?.first { $0.remote == primary }
    }

    var body: some View {
        DriveFolderPicker(
            remote: smb?.remote ?? "",
            rootName: smb?.host ?? "My Drive",
            title: "Pick your music folder",
            message: "MediaLayer reads tags and covers from this folder and keeps its index in a hidden .medialayer folder inside it.",
            onCancel: model.choosingFolder ? { model.choosingFolder = false } : nil
        ) { folder in
            try model.useFolder(folder, on: smb?.remote)
            model.choosingFolder = false
        }
    }
}

/// Browses the folders of a connected account and picks one.
struct DriveFolderPicker: View {
    var remote = "" // "" for the primary's account
    /// The name of the top of the drive.
    var rootName = "My Drive"
    let title: String
    let message: String
    var onCancel: (() -> Void)?
    /// Offer to make a new folder inside the current one; MediaLayer
    /// creates it when it first writes there.
    var allowNew = false
    /// The top of the drive can be picked too.
    var allowRoot = false
    /// Moving a folder: the name it takes inside the folder picked.
    var moveName: Binding<String>?
    let onPick: (String) throws -> Void

    @State private var newName = ""
    @State private var path: [String] = [] // folder names from the top of the drive
    @State private var folders: [String] = []
    @State private var loading = false
    @State private var error: String?

    private var current: String { path.joined(separator: "/") }
    private var trimmedName: String { newName.trimmingCharacters(in: .whitespacesAndNewlines) }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(title).font(.title)
            Text(message).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            HStack(spacing: 4) {
                Button(rootName) { path = [] }.buttonStyle(.link)
                ForEach(path.indices, id: \.self) { i in
                    Image(systemName: "chevron.right").foregroundStyle(.tertiary)
                    Button(path[i]) { path = Array(path[...i]) }.buttonStyle(.link)
                }
            }
            List(folders, id: \.self) { full in
                Button {
                    path = full.split(separator: "/").map(String.init)
                } label: {
                    Label((full as NSString).lastPathComponent, systemImage: "folder")
                }
                .buttonStyle(.plain)
            }
            // In a sheet, which sizes to its content, a List with no
            // height of its own shrinks to a row or two.
            .frame(minHeight: 120, idealHeight: 360)
            .overlay { if loading { ProgressView() } }
            if let error { Text(error).foregroundStyle(.red).textSelection(.enabled) }
            if allowNew {
                HStack {
                    TextField("New folder in “\(path.last ?? rootName)”", text: $newName)
                        .textFieldStyle(.roundedBorder)
                    Button("Use New Folder") {
                        do { try onPick(path.isEmpty ? trimmedName : current + "/" + trimmedName) }
                        catch { self.error = error.localizedDescription }
                    }
                    .disabled(["", ".", ".."].contains(trimmedName) || trimmedName.contains("/"))
                }
            }
            if let moveName {
                TextField("Name", text: moveName).textFieldStyle(.roundedBorder)
                let name = moveName.wrappedValue.trimmingCharacters(in: .whitespacesAndNewlines)
                Text("It becomes “\(path.last ?? rootName)/\(name)”.")
                    .font(.callout).foregroundStyle(.secondary)
            }
            HStack {
                if let onCancel { Button("Cancel", action: onCancel).keyboardShortcut(.cancelAction) }
                Spacer()
                Button(moveName == nil ? "Use “\(path.last ?? rootName)”" : "Move Into “\(path.last ?? rootName)”") {
                    do { try onPick(current) } catch { self.error = error.localizedDescription }
                }
                .buttonStyle(.borderedProminent)
                .disabled((path.isEmpty && !allowRoot) ||
                          moveName?.wrappedValue.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == true)
            }
        }
        .padding(24)
        .frame(maxWidth: 640)
        .task(id: current) {
            loading = true
            error = nil
            let dir = current
            do {
                let list = try await Core.listFolders(remote: remote, in: dir)
                guard !Task.isCancelled else { return } // the user moved on
                folders = list
            } catch {
                guard !Task.isCancelled else { return }
                folders = []
                self.error = error.localizedDescription
            }
            loading = false
        }
    }
}

// MARK: - Library

/// The library window. It observes AppModel only, which changes on user
/// actions and library reloads: the search, the status poll and the
/// playback clock redraw only the views that show them, and the table
/// follows the model by itself (SongsTable.swift).
struct LibraryView: View {
    @EnvironmentObject var model: AppModel
    @State private var selection = Set<Track.ID>()
    /// The detail column's width, which sizes the toolbar items above it.
    /// Seeded with the narrowest case, so the first toolbar pass fits.
    @State private var toolbar = ToolbarLayout(detailWidth: ToolbarLayout.windowMinWidth - ToolbarLayout.sidebarMaxWidth - 12,
                                               sidebarHidden: false)
    /// The status bar's height, which the songs table keeps clear of.
    @State private var statusBarHeight: CGFloat = 0

    var body: some View {
        NavigationSplitView(columnVisibility: $model.sidebarVisibility) {
            SidebarView()
                // ToolbarLayout.windowMinWidth leaves the detail room for the
                // toolbar items with the sidebar at its widest.
                .navigationSplitViewColumnWidth(min: 160, ideal: 200, max: ToolbarLayout.sidebarMaxWidth)
        } detail: {
            detail
            // Nothing wraps the VSplitView in a frame: a frame around it kept
            // the floating sidebar's safe-area inset from reaching its panes,
            // which then drew under the sidebar.
            .safeAreaInset(edge: .bottom, spacing: 0) {
                // The status bar spans the detail's visible width, beside the
                // sidebar, which is the room the toolbar items share. It
                // starts at the window's edge when the sidebar is hidden,
                // however it was hidden. (Measured on macOS 26. Should an
                // older macOS report the detail's own space here, the items
                // only come out narrower, never into the overflow menu.)
                StatusBar().modifier(NoMinimumWidth())
                    .background(GeometryReader { g in
                        let layout = ToolbarLayout(detailWidth: g.size.width,
                                                   sidebarHidden: g.frame(in: .global).minX < 20)
                        Color.clear.onChange(of: layout, initial: true) { _, t in toolbar = t }
                            .onChange(of: g.size.height, initial: true) { _, h in statusBarHeight = h }
                    })
            }
            // On the detail column, so the items sit in its part of the
            // toolbar, after the sidebar's toggle.
            // The window title would take toolbar room from the transport,
            // now playing and search, which must stay visible.
            .modifier(HiddenWindowTitle())
            .toolbar {
                ToolbarItemGroup(placement: .navigation) { TransportControls() }
                NowPlayingItem(width: toolbar.nowPlayingWidth)
                SearchToolbarItem(width: toolbar.searchWidth)
            }
        }
        .onChange(of: model.sidebarSelection) { selection = [] }
        .onAppear {
            LayoutProbe.startIfRequested {
                model.sidebarVisibility = model.sidebarVisibility == .detailOnly ? .all : .detailOnly
            }
        }
        .sheet(isPresented: $model.addingSource) { AddSourceSheet() }
        // Here, not in the sidebar, so it shows with the sidebar collapsed.
        .alert("Couldn't change the playlist",
               isPresented: Binding(get: { model.playlistError != nil }, set: { if !$0 { model.playlistError = nil } })) {
        } message: { Text(model.playlistError ?? "") }
        .modifier(DeleteDialogs(trash: model.trash))
    }

    /// The Trash, or the library's songs: the column browser (not for a
    /// playlist) above the table.
    @ViewBuilder private var detail: some View {
        if model.sidebarSelection == .trash {
            TrashView(trash: model.trash)
        } else {
            VSplitView {
                if model.selectedPlaylistID == nil { // playlists show without the browser, as in iTunes
                    ColumnBrowser()
                        .frame(minHeight: 120, idealHeight: 190, maxHeight: 400)
                        .modifier(NoMinimumWidth())
                }
                // Return plays and Delete removes from a playlist: the
                // table handles both keys.
                SongsTable(model: model, selection: $selection, bottomBar: statusBarHeight)
                    .frame(minHeight: 200)
                    .modifier(NoMinimumWidth())
                    .onChange(of: selection) { _, ids in
                        // Look up the selected track's cloud file now, so pressing
                        // play doesn't wait for it.
                        if ids.count == 1, let id = ids.first { Core.prepare(Track.fileID(of: id)) }
                    }
            }
        }
    }
}

struct TransportControls: View {
    @EnvironmentObject var player: Player
    var body: some View {
        Button { player.previous() } label: { Image(systemName: "backward.fill") }
        Button { player.toggle() } label: {
            Image(systemName: player.isPlaying ? "pause.fill" : "play.fill")
        }
        Button { player.next() } label: { Image(systemName: "forward.fill") }
    }
}

/// The now-playing display in the toolbar: a cover framed by a squarer left
/// end, then the title, artist, album and progress, inside a shape whose
/// right end is a full capsule curve.
struct NowPlayingDisplay: View {
    @EnvironmentObject var player: Player
    @EnvironmentObject var clock: PlaybackClock

    static let height: CGFloat = 48
    static let inset: CGFloat = 4 // around the cover, on all sides
    static let coverRadius: CGFloat = 5
    /// The left corners are concentric with the cover's.
    static let leftRadius = coverRadius + inset

    static var shape: UnevenRoundedRectangle {
        UnevenRoundedRectangle(topLeadingRadius: leftRadius, bottomLeadingRadius: leftRadius,
                               bottomTrailingRadius: height / 2, topTrailingRadius: height / 2,
                               style: .continuous)
    }

    var body: some View {
        HStack(spacing: 10) {
            ArtView(sha: player.current?.artSHA, size: Self.height - 2 * Self.inset,
                    cornerRadius: Self.coverRadius)
            VStack(spacing: 1) {
                if let t = player.current {
                    MarqueeText(text: t.displayTitle, font: .system(size: 12, weight: .medium), height: 15)
                    MarqueeText(text: [t.artist, t.album].filter { !$0.isEmpty }.joined(separator: " — "),
                                font: .system(size: 11), height: 14)
                        .foregroundStyle(.secondary)
                    Scrubber(duration: player.duration, position: clock.position) { player.seek(to: $0) }
                        .padding(.top, 2)
                } else {
                    Text("MediaLayer").font(.system(size: 12)).foregroundStyle(.secondary)
                }
            }
            .frame(maxWidth: .infinity)
            if let e = player.error {
                Image(systemName: "exclamationmark.triangle").foregroundStyle(.red).help(e)
            }
        }
        .padding(.leading, Self.inset)
        .padding(.trailing, Self.height / 2) // clear of the right end's curve
        .frame(height: Self.height)
        .modifier(TransportBackground(shape: Self.shape))
    }
}

/// The playback position as a thin line between elapsed and remaining
/// time. Click or drag anywhere on it to seek; the seek happens when the
/// mouse is released, so dragging doesn't start a cloud request per step.
struct Scrubber: View {
    let duration: Double // seconds
    let position: Double
    let seek: (Double) -> Void
    // Resets by itself if the drag is cancelled (the window loses focus).
    @GestureState private var dragFraction: Double?

    private var fraction: Double {
        dragFraction ?? (duration > 0 ? min(max(position / duration, 0), 1) : 0)
    }

    var body: some View {
        HStack(spacing: 6) {
            Text(clock(fraction * duration)).frame(width: long ? 44 : 34, alignment: .trailing)
            GeometryReader { g in
                ZStack(alignment: .leading) {
                    Capsule().fill(.quaternary).frame(height: 3)
                    Capsule().fill(.secondary).frame(width: g.size.width * fraction, height: 3)
                    Circle().fill(.primary)
                        .frame(width: 7, height: 7)
                        .offset(x: g.size.width * fraction - 3.5)
                        .opacity(dragFraction == nil ? 0 : 1)
                }
                .frame(maxHeight: .infinity)
                .contentShape(Rectangle())
                .gesture(DragGesture(minimumDistance: 0)
                    .updating($dragFraction) { v, state, _ in
                        guard duration > 0, g.size.width > 0 else { return }
                        state = min(max(v.location.x / g.size.width, 0), 1)
                    }
                    .onEnded { v in
                        guard duration > 0, g.size.width > 0 else { return }
                        let f = min(max(v.location.x / g.size.width, 0), 1)
                        // Not the very end: the tagged length can run past the
                        // audio, and seeking there would skip the track.
                        seek(min(f * duration, max(duration - 0.5, 0)))
                    })
            }
            .frame(height: 10)
            Text("-" + clock(max(duration - fraction * duration, 0)))
                .frame(width: long ? 48 : 38, alignment: .leading)
        }
        .font(.system(size: 9).monospacedDigit())
        .foregroundStyle(.secondary)
    }

    private var long: Bool { duration >= 3600 } // h:mm:ss needs more room

    private func clock(_ seconds: Double) -> String { formatDuration(Int64(seconds * 1000)) }
}

/// Liquid Glass on macOS 26, a material before it.
struct TransportBackground<S: InsettableShape>: ViewModifier {
    let shape: S

    func body(content: Content) -> some View {
        if #available(macOS 26.0, *) {
            content.glassEffect(.regular, in: shape)
        } else {
            content.background(.regularMaterial, in: shape)
                .overlay(shape.strokeBorder(.separator, lineWidth: 0.5))
        }
    }
}

/// The toolbar item for NowPlayingDisplay. On macOS 26 the toolbar would wrap it
/// in its own capsule; hide that, since NowPlayingDisplay draws its own shape.
struct NowPlayingItem: ToolbarContent {
    let width: CGFloat
    var body: some ToolbarContent {
        if #available(macOS 26.0, *) {
            ToolbarItem(placement: .principal) { item }.sharedBackgroundVisibility(.hidden)
        } else {
            ToolbarItem(placement: .principal) { item }
        }
    }

    // A fixed width from ToolbarLayout: the toolbar sizes an item by its
    // ideal width and hides items that don't fit, so a flexible frame here
    // pushed the transport and search into the overflow menu. Text that
    // doesn't fit scrolls (MarqueeText).
    private var item: some View { NowPlayingDisplay().frame(width: width) }
}

/// Widths for the toolbar items over the detail column. The toolbar
/// doesn't shrink SwiftUI items; it hides items that don't fit in its
/// overflow menu, search first, then the transport. So the now-playing
/// display and search take fixed widths that leave room for all of them
/// at every window width.
struct ToolbarLayout: Equatable {
    /// The sidebar's widest. The split view draws it a few points wider.
    static let sidebarMaxWidth: CGFloat = 260
    /// Room for the transport (3 × ~40), the narrowest search and now
    /// playing, and the toolbar's spacing, beside the widest sidebar.
    static let windowMinWidth: CGFloat = 840
    static let transportWidth: CGFloat = 125
    static let spacing: CGFloat = 100 // item spacing and the toolbar's margins
    /// With the sidebar hidden, the window buttons and the sidebar toggle
    /// move into the detail's part of the toolbar.
    static let chromeWidth: CGFloat = 130

    let nowPlayingWidth: CGFloat
    let searchWidth: CGFloat

    init(detailWidth: CGFloat, sidebarHidden: Bool) {
        // Steps of 8 points, so a window resize redraws the toolbar now
        // and then, not every frame.
        let d = (detailWidth / 8).rounded(.down) * 8
        let room = d - Self.transportWidth - Self.spacing - (sidebarHidden ? Self.chromeWidth : 0)
        // Now playing grows first; search widens only once it is full width.
        searchWidth = min(200, max(150, room - 460))
        nowPlayingWidth = min(460, max(180, room - searchWidth))
    }
}

/// Lets a view's frame be narrower than its contents' minimum. Without it
/// the split view takes the contents' minimum, plus the floating sidebar's
/// inset counted at each level, as its own: narrower than that, it laid
/// out wider than the window and centred itself, cutting off the sidebar on
/// the left and the table on the right. The window's minimum leaves the
/// contents their own minimum width, so nothing needs clipping.
struct NoMinimumWidth: ViewModifier {
    func body(content: Content) -> some View {
        content.frame(minWidth: 0, maxWidth: .infinity)
    }
}

struct ColumnBrowser: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var browse: BrowseSignal

    var body: some View {
        // Equatable, so a column whose values and choice are unchanged
        // isn't rebuilt when another column changes.
        HStack(spacing: 0) {
            BrowserColumn(title: "Genres", values: model.genres, selection: $model.genre).equatable()
            columnDivider
            BrowserColumn(title: "Composers", values: model.composers, selection: $model.composer).equatable()
            columnDivider
            BrowserColumn(title: "Artists", values: model.artists, selection: $model.artist).equatable()
            columnDivider
            BrowserColumn(title: "Albums", values: model.albums, selection: $model.album).equatable()
        }
    }

    /// Dividers start below the header row: one that met the toolbar's
    /// bottom edge read as a stray tick under the now-playing display.
    private var columnDivider: some View {
        Divider().padding(.top, BrowserColumn.headerHeight)
    }
}

struct BrowserColumn: View, Equatable {
    static let headerHeight: CGFloat = 22
    let title: String
    let values: [String]
    @Binding var selection: String?
    /// The choice when this view was made. A Binding reads the live value,
    /// so == compares this instead.
    let selected: String?

    init(title: String, values: [String], selection: Binding<String?>) {
        self.title = title
        self.values = values
        _selection = selection
        selected = selection.wrappedValue
    }

    static func == (a: BrowserColumn, b: BrowserColumn) -> Bool {
        a.title == b.title && a.selected == b.selected && a.values == b.values
    }

    var body: some View {
        VStack(spacing: 0) {
            Text(title).font(.caption.bold()).foregroundStyle(.secondary)
                .frame(maxWidth: .infinity).frame(height: Self.headerHeight)
            Divider()
            BrowserList(title: title, values: values, selection: $selection)
        }
        .frame(minWidth: 90)
    }
}

/// A browser column's list: "All (n Genres)", then the values. An
/// NSTableView with reused AppKit cells: a SwiftUI List made a hosting
/// view per row, and rebuilt them all when the values changed.
struct BrowserList: NSViewRepresentable {
    let title: String
    let values: [String]
    @Binding var selection: String?

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeNSView(context: Context) -> NSScrollView { context.coordinator.scrollView }

    func updateNSView(_ view: NSScrollView, context: Context) {
        context.coordinator.selection = $selection
        context.coordinator.show(title: title, values: values, selected: selection)
    }

    @MainActor
    final class Coordinator: NSObject, NSTableViewDataSource, NSTableViewDelegate {
        static let cellID = NSUserInterfaceItemIdentifier("BrowserList.cell")

        let scrollView = NSScrollView()
        var selection: Binding<String?>?
        private let table = NSTableView()
        private var title = ""
        private var values: [String] = []
        /// Each value's row; row 0 is All.
        private var rowOf: [String: Int] = [:]
        /// Set while this code changes the table, so its selection
        /// callbacks don't write back to the model.
        private var updating = false

        override init() {
            super.init()
            let column = NSTableColumn(identifier: NSUserInterfaceItemIdentifier("value"))
            column.minWidth = 40
            column.width = 120
            column.resizingMask = .autoresizingMask
            table.addTableColumn(column)
            table.headerView = nil
            table.style = .plain
            table.usesAutomaticRowHeights = false
            table.rowHeight = 20
            table.columnAutoresizingStyle = .lastColumnOnlyAutoresizingStyle
            table.allowsMultipleSelection = false
            table.allowsEmptySelection = false
            table.allowsTypeSelect = true
            table.dataSource = self
            table.delegate = self
            scrollView.documentView = table
            scrollView.hasVerticalScroller = true
            scrollView.autohidesScrollers = true
            scrollView.borderType = .noBorder
        }

        /// Reloads only when the values change, then selects the model's
        /// choice, or All.
        func show(title: String, values: [String], selected: String?) {
            if title != self.title || values != self.values {
                self.title = title
                self.values = values
                var rows = [String: Int](minimumCapacity: values.count)
                for (i, v) in values.enumerated() where rows[v] == nil { rows[v] = i + 1 }
                rowOf = rows
                updating = true
                table.reloadData()
                updating = false
            }
            let row = selected.flatMap { rowOf[$0] } ?? 0
            if table.selectedRow != row {
                updating = true
                table.selectRowIndexes(IndexSet(integer: row), byExtendingSelection: false)
                updating = false
            }
        }

        func numberOfRows(in tableView: NSTableView) -> Int { values.count + 1 }

        func tableView(_ tableView: NSTableView, viewFor tableColumn: NSTableColumn?, row: Int) -> NSView? {
            let cell = (tableView.makeView(withIdentifier: Self.cellID, owner: nil) as? TextCell)
                ?? TextCell(identifier: Self.cellID, numeric: false)
            cell.textField?.stringValue = text(row)
            return cell
        }

        private func text(_ row: Int) -> String {
            if row == 0 { return "All (\(values.count) \(values.count == 1 ? String(title.dropLast()) : title))" }
            return values.indices.contains(row - 1) ? values[row - 1] : ""
        }

        func tableView(_ tableView: NSTableView, typeSelectStringFor tableColumn: NSTableColumn?, row: Int) -> String? {
            row == 0 ? nil : text(row)
        }

        func tableViewSelectionDidChange(_ notification: Notification) {
            guard !updating, table.selectedRow >= 0 else { return }
            let row = table.selectedRow
            let new: String? = row == 0 || !values.indices.contains(row - 1) ? nil : values[row - 1]
            if selection?.wrappedValue != new { selection?.wrappedValue = new }
        }
    }
}

struct ArtView: View {
    @EnvironmentObject var model: AppModel
    let sha: String?
    let size: CGFloat
    var cornerRadius: CGFloat = 2
    @State private var image: NSImage?

    var body: some View {
        Group {
            if let image {
                Image(nsImage: image).resizable().aspectRatio(contentMode: .fill)
            } else {
                Rectangle().fill(.quaternary)
                    .overlay(Image(systemName: "music.note").font(.system(size: size * 0.45)).foregroundStyle(.tertiary))
            }
        }
        .frame(width: size, height: size)
        .clipShape(RoundedRectangle(cornerRadius: cornerRadius, style: .continuous))
        .task(id: sha) {
            guard let sha else { image = nil; return }
            let px = Int(size * 2) // Retina
            if let hit = model.art.cached(sha, size: px) { image = hit; return }
            image = nil
            let loaded = await model.art.image(sha, size: px)
            if !Task.isCancelled { image = loaded } // not a cover since replaced
        }
    }
}

struct StatusBar: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel
    @EnvironmentObject var browse: BrowseSignal // the summary follows the search

    var body: some View {
        let s = model.visibleSummary
        HStack(spacing: 10) {
            // What MediaLayer is doing is in the Activity window; the bar
            // shows only what needs the user.
            ActivityButton(now: jobLine, problem: problem != nil)
            if let p = problem {
                Text(p.text).foregroundStyle(p.color).lineLimit(1).help(p.help)
            } else if core.status.job.phase == "waiting", let line = jobLine {
                // Not busy, and not a problem, but not syncing either.
                Text(line).foregroundStyle(.secondary).lineLimit(1)
            }
            if let ts = core.status.throttled, !ts.isEmpty {
                Label("\(ts.map(\.service).joined(separator: " and ")) \(ts.count == 1 ? "is" : "are") slowing us down", systemImage: "tortoise")
                    .foregroundStyle(.orange).lineLimit(1)
                    .help(ts.map { "\($0.service) asked MediaLayer to slow down \($0.count == 1 ? "once" : "\($0.count) times") since it opened. Each request is retried after a wait, so syncing goes on, more slowly." }
                        .joined(separator: "\n"))
            }
            // The sources are in the sidebar; with it hidden, one that needs
            // attention still shows here, and a click brings the sidebar back.
            if model.sidebarVisibility == .detailOnly,
               let attention = core.status.sources?.first(where: { $0.needsReview || $0.state == "error" && ($0.primary || $0.stopped != true) }) {
                Button { model.sidebarVisibility = .all } label: {
                    Image(systemName: attention.state == "paused" ? "pause.circle.fill" : "exclamationmark.triangle.fill")
                        .foregroundStyle(attention.state == "paused" ? Color.orange : Color.red)
                }
                .buttonStyle(.borderless)
                .help("“\(attention.name)” \(attention.state == "paused" ? "is waiting for you to review its changes" : "couldn't sync"). Click to show the sources.")
                .accessibilityLabel("Show Sources")
            }
            if let n = core.status.notice, !core.status.isBusy {
                Image(systemName: "exclamationmark.circle").foregroundStyle(.orange).help(n)
            }
            Spacer()
            Text("\(s.count) \(s.count == 1 ? "song" : "songs"), \(formatLong(s.durationMS)), \(ByteCountFormatter.string(fromByteCount: s.bytes, countStyle: .file))")
                .lineLimit(1).truncationMode(.middle)
                .layoutPriority(1) // over the job text, so a narrow bar keeps the counts
            Spacer()
            StartLatency()
        }
        .font(.caption)
        // Clear of the window's rounded bottom corners (large on macOS 26).
        .padding(.horizontal, 22)
        .padding(.vertical, 8)
        .background(.bar)
    }

    private var hashing: Bool { !core.status.isBusy && core.status.audioHashes?.running == true }

    private var settling: Bool {
        !core.status.isBusy && (core.status.sources ?? []).contains { $0.state == "syncing" && $0.activity == "settling" }
    }

    /// The background hash pass's progress: the file it is checking, as
    /// n of m, and how many it found damaged.
    private func hashText(_ h: CoreStatus.AudioHashes) -> String {
        let n = min((h.position ?? h.hashed + h.damaged) + 1, h.total)
        let damaged = h.damaged > 0 ? ", \(h.damaged) damaged" : ""
        let file = h.current.map { ": " + ($0 as NSString).lastPathComponent } ?? ""
        return "Checking audio \(n) of \(h.total)\(damaged)\(file)"
    }

    /// The primary's cloud, as the status line names it.
    private var primaryCloud: String {
        let type = core.status.sources?.first { $0.primary }?.type ?? "drive"
        return type == "local" ? "this Mac" : SourceIcon.label(type)
    }

    /// Something the user should see without opening the Activity window.
    private var problem: (text: String, help: String, color: Color)? {
        let j = core.status.job
        if let e = model.libraryError ?? core.status.error {
            return ("Can't read the library: \(e)", e, .red)
        }
        switch j.phase {
        case "error": return ("Update failed: \(j.error ?? "")", j.error ?? "", .red)
        case "done" where j.failed > 0:
            return ("\(j.failed) files could not be read", (j.failures ?? []).joined(separator: "\n"), .orange)
        default: return nil
        }
    }

    /// What MediaLayer is doing now, for the Activity button, or nil.
    private var jobLine: String? {
        let j = core.status.job
        switch j.phase {
        case "opening": return "Opening library from \(primaryCloud)…"
        case "listing": return "Listing \(core.status.folder)… \(j.done) files"
        case "indexing": return "Indexing \(j.done) of \(j.total)" + (j.failed > 0 ? ", \(j.failed) failed" : "")
        case "publishing": return "Saving the library to \(primaryCloud)…"
        case "promoting": return "Switching the primary…"
        case "moving": return "Moving “\(j.current ?? "")”…"
        case "splitting": return "Splitting into tracks… \(j.done + 1) of \(j.total)"
        case "waiting": return "Syncing on \(j.holder ?? "another device"). This Mac will sync after it."
        case "mirroring":
            let count = j.total > 0 ? " \(j.done) of \(j.total)" : ""
            switch j.step {
            case "checking": return "Checking files…" + count
            case "importing" where j.total > 0:
                let more = (j.waiting ?? 0) > 0 ? ", \((j.waiting ?? 0).formatted()) more after these" : ""
                return "Adding files to the library…" + count + more
            case "renaming" where j.total > 0: return "Renaming files to match the library…" + count
            case "copying" where j.total > 0: return "Copying files…" + count
            case "trashing" where j.total > 0: return "Moving files to the Trash…" + count
            case "purging" where j.total > 0: return "Deleting old files from the Trash…" + count
            case "saving": return "Saving the library to each source…"
            default: return "Looking for changes…"
            }
        case _ where settling: return "Waiting for changed files to settle…"
        case _ where hashing: return hashText(core.status.audioHashes!)
        default: return nil
        }
    }
}

/// The bar's Activity button: a still log icon, a dot for a problem, and
/// a click opens the timestamped log of what it did.
struct ActivityButton: View {
    var now: String?
    var problem: Bool
    @State private var showing = false

    var body: some View {
        Button { showing.toggle() } label: {
            ZStack(alignment: .topTrailing) {
                // Always still, even while MediaLayer works: a spinner
                // reads as something to wait for.
                Image(systemName: "list.bullet.rectangle").foregroundStyle(.secondary)
                if problem {
                    Circle().fill(.red).frame(width: 6, height: 6).offset(x: 3, y: -2)
                }
            }
            .frame(width: 16, height: 16)
        }
        .buttonStyle(.borderless)
        .help(now ?? "Activity: what MediaLayer did, and when")
        .accessibilityLabel("Activity")
        .popover(isPresented: $showing, arrowEdge: .top) {
            ActivityView(now: now)
        }
    }
}

/// The activity log, newest first, with what is going on now above it.
struct ActivityView: View {
    var now: String?
    @State private var entries: [ActivityEntry] = []
    private let refresh = Timer.publish(every: 3, on: .main, in: .common).autoconnect()

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack {
                Text("Activity").font(.headline)
                Spacer()
                if let now {
                    ProgressView().controlSize(.mini)
                    Text(now).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
            }
            .padding(12)
            Divider()
            if entries.isEmpty {
                Text("Nothing yet. What MediaLayer does shows here.")
                    .foregroundStyle(.secondary).frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 8) {
                        ForEach(entries) { ActivityRow(entry: $0) }
                    }
                    .padding(12)
                }
            }
        }
        .frame(width: 520, height: 440)
        .onAppear { load() }
        .onReceive(refresh) { _ in load() }
    }

    private func load() {
        DispatchQueue.global(qos: .userInitiated).async {
            let got = Core.activity()
            DispatchQueue.main.async { entries = got }
        }
    }
}

struct ActivityRow: View {
    var entry: ActivityEntry

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: icon).foregroundStyle(color).frame(width: 14)
            VStack(alignment: .leading, spacing: 2) {
                if let details = entry.details, !details.isEmpty {
                    DisclosureGroup {
                        VStack(alignment: .leading, spacing: 2) {
                            ForEach(Array(details.enumerated()), id: \.offset) { _, d in
                                Text(d).font(.caption).foregroundStyle(.secondary).textSelection(.enabled)
                            }
                        }
                    } label: {
                        Text(entry.text).textSelection(.enabled)
                    }
                } else {
                    Text(entry.text).textSelection(.enabled)
                }
                Text(entry.at.formatted(date: .abbreviated, time: .standard))
                    .font(.caption2).foregroundStyle(.tertiary)
            }
        }
    }

    private var icon: String {
        switch entry.kind {
        case "error": return "exclamationmark.triangle.fill"
        case "notice": return "exclamationmark.circle"
        case "user": return "person.crop.circle"
        case "recover": return "arrow.uturn.backward.circle"
        case "lock": return "lock"
        case "save": return "icloud.and.arrow.up"
        case "index": return "list.bullet"
        default: return "arrow.triangle.2.circlepath"
        }
    }

    private var color: Color {
        switch entry.kind {
        case "error": return .red
        case "notice": return .orange
        default: return .secondary
        }
    }
}

/// How long the last play took to start. Apart from StatusBar because it
/// observes the playback clock, which ticks four times a second.
struct StartLatency: View {
    @EnvironmentObject var clock: PlaybackClock

    var body: some View {
        if let l = clock.startLatency {
            Text(String(format: "started in %.1f s", l)).foregroundStyle(.secondary)
        }
    }
}

func formatDuration(_ ms: Int64) -> String {
    let s = ms / 1000
    return s >= 3600 ? String(format: "%d:%02d:%02d", s / 3600, s / 60 % 60, s % 60)
        : String(format: "%d:%02d", s / 60, s % 60)
}

func formatLong(_ ms: Int64) -> String {
    let minutes = ms / 60_000
    if minutes < 60 { return "\(minutes) minutes" }
    let hours = Double(minutes) / 60
    return hours < 48 ? String(format: "%.1f hours", hours) : String(format: "%.1f days", hours / 24)
}

// MARK: - Sources

/// The library's folders, stacked at the bottom of the sidebar: an icon
/// for each folder's cloud, the primary highlighted, the state of each
/// secondary, and a + to add one last.
struct SourcesList: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel
    @EnvironmentObject var player: Player
    @State private var approving: CoreStatus.Source?
    @State private var choosing: CoreStatus.Source? // an added folder's card, applied by kind
    @State private var promoting: CoreStatus.Source?
    @State private var moving: CoreStatus.Source?
    @State private var moveName = ""
    @State private var error: String?

    var body: some View {
        if !(core.status.sources ?? []).isEmpty || !core.status.folder.isEmpty { list }
    }

    private var list: some View {
        VStack(alignment: .leading, spacing: 2) {
            ForEach(core.status.sources ?? []) { source in
                row(source).font(.callout)
            }
            if !core.status.folder.isEmpty {
                // Its own +, centred under the sources as the playlists' is
                // above them.
                Button { model.addingSource = true } label: { Image(systemName: "plus") }
                    .buttonStyle(.borderless)
                    .frame(maxWidth: .infinity)
                    .padding(.top, 4)
                    .disabled(core.status.isBusy)
                    .help("Add Source: a folder that keeps a copy of the library")
                    .accessibilityLabel("Add Source")
            }
        }
        .padding(.horizontal, 10)
        .padding(.top, 6)
        .padding(.bottom, 10)
        .overlay(alignment: .top) { Divider().padding(.horizontal, 10) }
        .confirmationDialog(approving.map { "Apply changes to “\($0.name)”?" } ?? "",
                            isPresented: Binding(get: { approving != nil }, set: { if !$0 { approving = nil } }),
                            presenting: approving) { source in
            Button("Apply Changes", role: .destructive) {
                do { try model.approveChanges(source.id) } catch { self.error = error.localizedDescription }
            }
            Button("Save Lists as CSV…") { saveLists(source) }
        } message: { source in
            Text(approvalMessage(source))
        }
        .confirmationDialog(promoting.map { "Make “\($0.name)” the primary?" } ?? "",
                            isPresented: Binding(get: { promoting != nil }, set: { if !$0 { promoting = nil } }),
                            presenting: promoting) { source in
            Button("Make Primary") {
                do { try model.promote(source.id) } catch { self.error = error.localizedDescription }
            }
        } message: { source in
            Text("“\(source.name)” becomes the library's source of truth, and the current primary becomes a copy that follows it. Nothing is moved: the copy already holds every file. You can switch back the same way once the old primary shows as synced.")
        }
        .sheet(item: $choosing) { source in
            ApplyInPartSheet(source: source, why: source.error ?? "",
                             onSave: { saveLists(source) },
                             onCancel: { choosing = nil }) { except in
                choosing = nil
                do { try model.approveChanges(source.id, except: except) } catch { self.error = error.localizedDescription }
            }
        }
        .sheet(item: $moving) { source in
            DriveFolderPicker(
                remote: source.remote,
                rootName: rootName(source),
                title: "Move “\(source.name)” To…",
                message: "Open the folder it should go in, and give it a name. The whole folder, with everything in it, is moved there under that name. \(SourceIcon.label(source.type)) moves it on its own servers, so nothing is copied, and the library keeps syncing from its new place.",
                onCancel: { moving = nil },
                allowRoot: source.type != "smb",
                moveName: $moveName
            ) { into in
                try model.moveSource(source.id, into: into, name: moveName.trimmingCharacters(in: .whitespacesAndNewlines))
                moving = nil
            }
            .frame(width: 560)
        }
        .alert("Couldn't change the source", isPresented: Binding(get: { error != nil }, set: { if !$0 { error = nil } })) {
        } message: { Text(error ?? "") }
    }

    /// Whether the playing track streams from this source.
    private func playingFrom(_ source: CoreStatus.Source) -> Bool {
        guard let id = player.current?.fileID else { return false }
        return source.playing?.contains(id) == true
    }

    private func row(_ source: CoreStatus.Source) -> some View {
        HStack(spacing: 6) {
            SourceIcon(type: source.type).frame(width: 16)
            VStack(alignment: .leading, spacing: 1) {
                Text(source.name).fontWeight(source.primary ? .semibold : .regular)
                    .lineLimit(1).truncationMode(.middle)
                if let speed = speed(source) {
                    Text(speed).font(.caption2).monospacedDigit().foregroundStyle(.secondary)
                        .lineLimit(1).minimumScaleFactor(0.8)
                }
            }
            Spacer(minLength: 4)
            if playingFrom(source) {
                Image(systemName: "play.circle.fill").foregroundStyle(.green)
                    .help("The playing track streams from here")
            }
            if source.stopped == true {
                Image(systemName: "stop.circle.fill").foregroundStyle(.secondary)
            }
            if source.primary ? source.needsReview : source.stopped != true { badge(source) }
        }
        .padding(.horizontal, 7)
        .padding(.vertical, 3)
        .foregroundStyle(source.primary ? AnyShapeStyle(.tint) : AnyShapeStyle(.secondary))
        .background {
            if source.primary { RoundedRectangle(cornerRadius: 6, style: .continuous).fill(.tint.opacity(0.15)) }
        }
        .contentShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
        .help(help(source))
        .contextMenu {
            if source.needsReview {
                Button("Review Changes…") { review(source) }
            }
            Button(source.stopped == true ? "Resume Playing from This Source" : "Stop Playing from This Source") {
                do { try model.setStopped(source.id, source.stopped != true) } catch { self.error = error.localizedDescription }
            }
            if ["drive", "protondrive", "smb", "local"].contains(source.type) {
                Button("Move To…") { move(source) }
                    .disabled(core.status.isBusy || source.state == "offline")
            }
            if !source.primary {
                Button("Make Primary…") { promoting = source }
                    .disabled(source.state != "synced" || source.stopped == true || core.status.isBusy)
                Button("Stop Syncing to “\(source.name)”") {
                    do { try model.removeSecondary(source.id) } catch { self.error = error.localizedDescription }
                }
                .disabled(core.status.isBusy)
            }
        }
        .onTapGesture { if source.needsReview { review(source) } }
    }

    /// Opens a paused source's card: an added folder's lets the user
    /// pick the kinds of change to apply.
    private func review(_ source: CoreStatus.Source) {
        if source.choose == true { choosing = source } else { approving = source }
    }

    /// Move To…: where on the source's own account, and the name.
    private func move(_ source: CoreStatus.Source) {
        guard source.type == "local" else {
            moveName = source.name
            moving = source
            return
        }
        let panel = NSSavePanel()
        panel.canCreateDirectories = true
        panel.prompt = "Move"
        panel.nameFieldLabel = "Name:"
        panel.nameFieldStringValue = source.name
        panel.message = "Choose where “\(source.name)” goes and its name. The whole folder is moved there; it must stay on the same disk, so nothing is copied. Pick a name not in use there: if macOS offers to replace a folder, MediaLayer replaces nothing and refuses the move."
        panel.directoryURL = URL(fileURLWithPath: source.folder).deletingLastPathComponent()
        guard panel.runModal() == .OK, let url = panel.url else { return }
        do {
            try model.moveSource(source.id, into: url.deletingLastPathComponent().path, name: url.lastPathComponent)
        } catch { self.error = error.localizedDescription }
    }

    /// The name of the top of a source's account, for the folder picker.
    private func rootName(_ source: CoreStatus.Source) -> String {
        switch source.type {
        case "protondrive": "Proton Drive"
        case "smb": core.status.smbServers?.first { $0.remote == source.remote }?.host ?? "Network share"
        default: "My Drive"
        }
    }

    /// The source's measured speed, to at most one decimal, and latency,
    /// rounded to two digits; nil until measured.
    private func speed(_ source: CoreStatus.Source) -> String? {
        var parts: [String] = []
        if let bps = source.bps {
            let (value, unit) = bps > 1_000_000 ? (Double(bps) / 1_000_000, "Mbps")
                : bps >= 1000 ? (Double(bps) / 1000, "kbps") : (Double(bps), "bps")
            parts.append("\(value.formatted(.number.precision(.fractionLength(0...1)))) \(unit)")
        }
        if let ms = source.latencyMs {
            parts.append("\(Double(ms).formatted(.number.precision(.significantDigits(1...2)))) ms")
        }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }

    @ViewBuilder private func badge(_ source: CoreStatus.Source) -> some View {
        switch source.state {
        case "syncing" where !core.status.isBusy && source.activity == "settling":
            Image(systemName: "clock").font(.caption).foregroundStyle(.secondary)
        case "syncing": ProgressView().controlSize(.mini)
        case "paused": Image(systemName: "pause.circle.fill").foregroundStyle(.orange)
        case "error": Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.red)
        case "offline": Image(systemName: "powerplug").font(.caption).foregroundStyle(.secondary)
        case "synced": Image(systemName: "checkmark").font(.caption2).foregroundStyle(.tertiary)
        default: EmptyView()
        }
    }

    private func help(_ s: CoreStatus.Source) -> String {
        let place = "\(SourceIcon.label(s.type)): \(s.folder)"
        if s.stopped == true, !(s.primary && s.needsReview) {
            return "Stopped: nothing plays from here\(s.primary ? " while another source has the track" : ", and it isn't synced"). Right-click to resume. \(place)"
        }
        if s.primary {
            if s.state == "paused" { return "Primary: the sync is paused. \(approvalMessage(s)) Click to review. \(place)" }
            return "Primary, the library's source of truth. \(place)"
        }
        switch s.state {
        case "paused": return "Paused: \(approvalMessage(s)) Click to review. \(place)"
        case "error": return "Couldn't sync: \(s.error ?? ""). \(place)"
        case "offline": return "Offline: its disk isn't connected. MediaLayer syncs it again when it is. \(place)"
        case "syncing":
            let why = (s.error ?? "").isEmpty ? "" : "\n\(s.error!)\n"
            switch s.activity {
            case "settling": return "Waiting for changed files to settle; MediaLayer copies them in a few minutes.\(why) \(place)"
            case "checking": return "Some files are still to be read; the next sync goes on.\(why) \(place)"
            default: return (core.status.isBusy ? "Syncing." : "Not up to date yet; the next sync goes on.") + "\(why) \(place)"
            }
        case "synced": return "Copy of the primary, up to date. \(place)"
        default: return "Copy of the primary. \(place)"
        }
    }

    /// Why the sync waits for the user, and what going on would do.
    private func approvalMessage(_ s: CoreStatus.Source) -> String {
        var message = ""
        if let why = s.error, !why.isEmpty {
            message = why.prefix(1).uppercased() + why.dropFirst() + "."
        }
        var parts: [String] = []
        if s.deletes > 0 { parts.append("move \(s.deletes) files deleted from the library to its trash") }
        if s.replaces > 0 {
            let retagged = (s.tagOnly ?? 0) > 0 ? " (\(s.tagOnly ?? 0) only retagged)" : ""
            parts.append("replace \(s.replaces) files that differ\(retagged), keeping the old ones in its trash")
        }
        if let n = s.imports, n > 0 { parts.append("import \(n) files the library lacks into it") }
        if let n = s.restores, n > 0 { parts.append("copy \(n) library files missing from the primary back to it") }
        if let n = s.moves, n > 0 { parts.append("rename \(n) files into place on the folder's own storage, uploading nothing") }
        if s.copies > 0 { parts.append("copy \(s.copies) files") }
        if !parts.isEmpty { message += " Going on would " + parts.joined(separator: ", ") + "." }
        if let n = s.notImported, n > 0 {
            message += " \(n) files stay where they are and aren't imported; the not-imported list says why for each."
        }
        return message + " The trash keeps files for 30 days. Save Lists as CSV writes each list, file by file; open this card again afterwards to apply."
    }

    /// Writes each list of a paused source's plan (imports, renames,
    /// copies, replacements, trash, not imported) as a CSV file into a
    /// folder the user picks.
    private func saveLists(_ source: CoreStatus.Source) {
        let changes: [Core.PendingChange]
        do {
            let got = try Core.pendingChanges(source.id)
            guard got.plan == (source.plan ?? 0) else {
                self.error = "A sync has run since this card opened, so its lists have changed. Open the card again to see and save the current ones."
                return
            }
            changes = got.changes
        } catch {
            self.error = error.localizedDescription
            return
        }
        guard !changes.isEmpty else {
            self.error = "There are no files to list for “\(source.name)”."
            return
        }
        let panel = NSOpenPanel()
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.canCreateDirectories = true
        panel.prompt = "Save Here"
        panel.message = "Choose a folder for the lists of “\(source.name)”: one CSV file for each list."
        guard panel.runModal() == .OK, let dir = panel.url else { return }
        let lists: [(key: String, file: String)] = [
            ("import", "imports"), ("rename", "renames"), ("copy", "copies"), ("replace", "replacements"),
            ("trash", "trash"), ("restore", "restores"), ("not imported", "not imported"),
        ]
        func field(_ s: String?) -> String {
            var s = s ?? ""
            // A spreadsheet would take a name starting so for a formula.
            if let c = s.first, "=+-@".contains(c) { s = "'" + s }
            guard s.contains(where: { $0 == "," || $0 == "\"" || $0.isNewline }) else { return s }
            return "\"" + s.replacingOccurrences(of: "\"", with: "\"\"") + "\""
        }
        let stamp = DateFormatter()
        stamp.dateFormat = "yyyy-MM-dd HHmm"
        let name = source.name.isEmpty ? rootName(source) : source.name
        let prefix = "\(name) (\(SourceIcon.label(source.type))) \(stamp.string(from: Date()))"
        do {
            for list in lists {
                let rows = changes.filter { $0.list == list.key }
                if rows.isEmpty { continue }
                var csv = "\u{FEFF}path,to,reason\r\n" // the mark tells Excel it is UTF-8
                for r in rows { csv += [field(r.path), field(r.to), field(r.reason)].joined(separator: ",") + "\r\n" }
                let url = dir.appendingPathComponent("\(prefix) - \(list.file).csv")
                try csv.write(to: url, atomically: true, encoding: .utf8)
            }
        } catch { self.error = error.localizedDescription }
    }
}

/// An added folder's card: what applying its changes would do, a
/// checkbox for each kind of change, all ticked at first. The kinds left
/// unticked wait, and the card shows them again after the sync.
struct ApplyInPartSheet: View {
    let source: CoreStatus.Source
    let why: String
    let onSave: () -> Void
    let onCancel: () -> Void
    let onApply: ([String]) -> Void
    @State private var off: Set<String> = []

    init(source: CoreStatus.Source, why: String, onSave: @escaping () -> Void,
         onCancel: @escaping () -> Void, onApply: @escaping ([String]) -> Void) {
        self.source = source
        self.why = why
        self.onSave = onSave
        self.onCancel = onCancel
        self.onApply = onApply
    }

    /// The kinds of change on the card, with their counts.
    private var kinds: [(key: String, label: String)] {
        var out: [(String, String)] = []
        if let n = source.moves, n > 0 { out.append(("rename", "Rename \(n) files into place on the folder's own storage, uploading nothing")) }
        if let n = source.imports, n > 0 { out.append(("import", "Import \(n) files the library lacks")) }
        if source.copies > 0 { out.append(("copy", "Copy \(source.copies) library files the folder lacks")) }
        if source.replaces > 0 { out.append(("replace", "Replace \(source.replaces) files that differ, keeping the old ones in its trash")) }
        if source.deletes > 0 { out.append(("trash", "Move \(source.deletes) files to its trash")) }
        return out
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Apply changes to “\(source.name)”?").font(.headline)
            if !why.isEmpty {
                Text(why.prefix(1).uppercased() + why.dropFirst() + ".")
                    .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            }
            VStack(alignment: .leading, spacing: 6) {
                ForEach(kinds, id: \.key) { kind in
                    Toggle(kind.label, isOn: Binding(get: { !off.contains(kind.key) },
                                                     set: { if $0 { off.remove(kind.key) } else { off.insert(kind.key) } }))
                }
            }
            VStack(alignment: .leading, spacing: 4) {
                if let n = source.restores, n > 0 {
                    Text("\(n) library files missing from the primary are copied back to it.")
                }
                if let n = source.notImported, n > 0 {
                    Text("\(n) files stay where they are and aren't imported; the not-imported list says why for each.")
                }
                Text("What you leave unticked waits: the card shows it again after the sync. The trash keeps files for 30 days.")
            }
            .font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            HStack {
                Button("Save Lists as CSV…", action: onSave)
                Spacer()
                Button("Cancel", role: .cancel, action: onCancel).keyboardShortcut(.cancelAction)
                Button("Apply") { onApply(kinds.map(\.key).filter { off.contains($0) }) }
                    .keyboardShortcut(.defaultAction)
                    .disabled(!kinds.isEmpty && kinds.allSatisfy { off.contains($0.key) })
            }
        }
        .padding(20)
        .frame(width: 520)
    }
}

/// An icon for a source's cloud.
struct SourceIcon: View {
    let type: String
    var size: CGFloat = 12

    var body: some View {
        if type == "drive" {
            DriveGlyph().stroke(style: StrokeStyle(lineWidth: 1.3, lineJoin: .round))
                .frame(width: size, height: size * 0.87)
        } else {
            Image(systemName: Self.symbol(type)).font(.system(size: size * 0.95))
        }
    }

    static func symbol(_ type: String) -> String {
        switch type {
        case "local": "externaldrive"
        case "iclouddrive": "icloud"
        case "protondrive": "lock.icloud"
        case "dropbox": "shippingbox"
        case "smb": "server.rack"
        default: "cloud"
        }
    }

    static func label(_ type: String) -> String {
        switch type {
        case "drive": "Google Drive"
        case "local": "Folder on this Mac"
        case "iclouddrive": "iCloud Drive"
        case "protondrive": "Proton Drive"
        case "dropbox": "Dropbox"
        case "smb": "Network share"
        default: type
        }
    }
}

/// A plain triangle of three bands, standing for Google Drive.
struct DriveGlyph: Shape {
    func path(in r: CGRect) -> Path {
        var p = Path()
        let top = CGPoint(x: r.midX, y: r.minY)
        let left = CGPoint(x: r.minX, y: r.maxY)
        let right = CGPoint(x: r.maxX, y: r.maxY)
        p.move(to: top)
        p.addLine(to: right)
        p.addLine(to: left)
        p.closeSubpath()
        // The inner triangle that splits it into three bands.
        let a = CGPoint(x: r.minX + r.width * 0.25, y: r.midY)
        let b = CGPoint(x: r.maxX - r.width * 0.25, y: r.midY)
        let c = CGPoint(x: r.midX, y: r.maxY)
        p.move(to: a)
        p.addLine(to: b)
        p.addLine(to: c)
        p.closeSubpath()
        return p
    }
}

/// Adds a secondary: a folder on a Google or Proton account or on this
/// Mac, which then gets a copy of the library and follows the primary.
struct AddSourceSheet: View {
    @EnvironmentObject var model: AppModel
    @EnvironmentObject var core: StatusModel
    @Environment(\.dismiss) private var dismiss
    /// The service picked in the first step, whose accounts the second
    /// step lists.
    private enum Service { case google, proton, smb }
    @State private var service: Service?
    @State private var account: String? // the remote whose folders to browse
    /// Signing in to Proton, with this username filled in.
    @State private var protonSignIn: String?
    /// The account being browsed is a Proton one.
    @State private var browsingProton = false
    /// Signing in to an SMB server, with these filled in.
    @State private var smbSignIn: CoreStatus.SMBServer?
    @State private var working = false
    @State private var error: String?

    var body: some View {
        if let account {
            let proton = browsingProton || (core.status.protonAccounts?.contains { $0.remote == account } ?? false)
            let smbHost = core.status.smbServers?.first { $0.remote == account }?.host
            DriveFolderPicker(
                remote: account,
                rootName: smbHost ?? (proton ? "Proton Drive" : "My Drive"),
                title: "Pick the folder for the copy",
                message: "MediaLayer copies the library here and keeps it in step with the primary, one way. A folder that already holds music is fine: before anything changes there, you see what MediaLayer would import from it, rename into place and copy. Files it removes or replaces go to the folder's .medialayer/trash for 30 days.",
                onCancel: { self.account = nil; browsingProton = false },
                allowNew: true
            ) { folder in
                try model.addSecondary(remote: account, folder: folder)
                dismiss()
            }
            .frame(width: 560, height: 480)
        } else if let user = protonSignIn {
            ProtonSignInView(user: user, onCancel: { protonSignIn = nil }) { remote in
                protonSignIn = nil
                service = .proton // the folder picker's Cancel comes back to Proton's step
                browsingProton = true
                account = remote
            }
            .frame(width: 460)
        } else if let server = smbSignIn {
            SMBSignInView(host: server.host, port: server.port, user: server.user, domain: server.domain ?? "",
                          onCancel: { smbSignIn = nil }) { remote in
                smbSignIn = nil
                service = .smb
                account = remote
            }
            .frame(width: 460)
        } else {
            switch service {
            case .google: googleStep.frame(width: 460)
            case .proton: protonStep.frame(width: 460)
            case .smb: smbStep.frame(width: 460)
            case nil: chooser.frame(width: 460)
            }
        }
    }

    private var primaryRemote: String? { core.status.sources?.first { $0.primary }?.remote }

    /// The first step: which service the copy goes to.
    private var chooser: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Add a source").font(.title2)
            Text("A second source holds a full copy of your library. The primary stays the source of truth, and every sync makes the copy match it.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            option(icon: "drive", title: "Google Drive", detail: "A folder in one of your Google accounts") {
                error = nil
                service = .google
            }
            option(icon: "protondrive", title: "Proton Drive", detail: "A folder in your Proton account") {
                error = nil
                if core.status.protonAccounts?.isEmpty ?? true {
                    protonSignIn = "" // none connected yet: sign in first
                } else {
                    service = .proton
                }
            }
            option(icon: "smb", title: "A network share (SMB)", detail: "A folder on a server or NAS, at home or over Tailscale") {
                error = nil
                if core.status.smbServers?.isEmpty ?? true {
                    smbSignIn = CoreStatus.SMBServer(remote: "", host: "", user: "") // none yet: sign in first
                } else {
                    service = .smb
                }
            }
            option(icon: "local", title: "A folder on this Mac or a disk", detail: "Such as an external drive") {
                pickLocal()
            }
            footer(back: false)
        }
        .padding(24)
    }

    /// The second step for Google Drive: the connected accounts, by
    /// address, and signing in to another.
    private var googleStep: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Google Drive").font(.title2)
            Text("Pick the account that holds the folder for the copy.")
                .foregroundStyle(.secondary)
            ForEach(core.status.accounts ?? [], id: \.self) { remote in
                let email = core.status.accountEmails?.first { $0.remote == remote }?.email
                option(icon: "drive", title: email ?? "Google account",
                       detail: remote == primaryRemote ? "The primary's account: another folder in it"
                           : email == nil ? "Connected earlier. Its address shows once Google tells it." : "Connected") {
                    account = remote
                }
            }
            option(icon: "drive", title: "Another Google account", detail: "Your browser opens to sign in") {
                working = true
                error = nil
                Task {
                    do { account = try await Core.addGoogleAccount() } catch { self.error = error.localizedDescription }
                    working = false
                }
            }
            .disabled(working)
            if working { Text("Waiting for Google…").foregroundStyle(.secondary) }
            footer(back: true)
        }
        .padding(24)
    }

    /// The second step for Proton Drive: the connected account, and
    /// signing in again, to it or another one.
    private var protonStep: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Proton Drive").font(.title2)
            Text("MediaLayer connects one Proton account at a time.")
                .foregroundStyle(.secondary)
            ForEach(core.status.protonAccounts ?? [], id: \.self) { a in
                option(icon: "protondrive", title: a.user,
                       detail: a.signedIn ? "Signed in" : "Signed out: sign in again to use it") {
                    if a.signedIn {
                        browsingProton = true
                        account = a.remote
                    } else {
                        protonSignIn = a.user
                    }
                }
            }
            option(icon: "protondrive", title: "Sign in again, or to another account",
                   detail: "If its folders can't be opened, or to switch accounts") {
                protonSignIn = core.status.protonAccounts?.first?.user ?? ""
            }
            footer(back: true)
        }
        .padding(24)
    }

    /// The second step for SMB: the servers signed in to before, and
    /// another one.
    private var smbStep: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Network share").font(.title2)
            Text("Pick the server that holds the folder for the copy.")
                .foregroundStyle(.secondary)
            ForEach(core.status.smbServers ?? [], id: \.self) { s in
                option(icon: "smb", title: "\(s.user) on \(s.host)",
                       detail: s.hasPassword ? "Signed in" : "Needs its password") {
                    if s.hasPassword {
                        account = s.remote
                    } else {
                        smbSignIn = s
                    }
                }
            }
            option(icon: "smb", title: "Another server or user", detail: "Sign in with a user name and password") {
                smbSignIn = CoreStatus.SMBServer(remote: "", host: "", user: "")
            }
            footer(back: true)
        }
        .padding(24)
    }

    @ViewBuilder private func footer(back: Bool) -> some View {
        if let error { Text(error).foregroundStyle(.red).textSelection(.enabled) }
        HStack {
            if back {
                Button("Back") { service = nil; error = nil }.disabled(working)
            }
            Spacer()
            Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction)
        }
    }

    private func option(icon: String, title: String, detail: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack(spacing: 12) {
                SourceIcon(type: icon, size: 20).frame(width: 24)
                VStack(alignment: .leading, spacing: 2) {
                    Text(title)
                    Text(detail).font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                Image(systemName: "chevron.right").foregroundStyle(.tertiary)
            }
            .padding(10)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .background(.quaternary.opacity(0.5), in: RoundedRectangle(cornerRadius: 8, style: .continuous))
    }

    private func pickLocal() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.canCreateDirectories = true
        panel.prompt = "Use Folder"
        panel.message = "Pick an empty folder, or one that already holds a copy of this library."
        guard panel.runModal() == .OK, let url = panel.url else { return }
        do {
            try model.addSecondary(remote: "", folder: url.path)
            dismiss()
        } catch { self.error = error.localizedDescription }
    }
}

/// Signs in to an SMB server. The core checks the password by listing
/// the server's shares; the app keeps it in the login keychain and gives
/// it to the core at each launch.
struct SMBSignInView: View {
    @EnvironmentObject var model: AppModel
    @State var host: String
    @State var port: Int
    @State var user: String
    @State var domain: String
    let onCancel: () -> Void
    let onSignedIn: (String) -> Void

    @State private var password = ""
    @State private var more = false
    @State private var working = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Sign in to a network share").font(.title2)
            Text("Use a user that can read the music, and write too if this share gets a copy or is the primary. MediaLayer keeps the password in your login keychain. For a server on your tailnet, Tailscale must be connected on this Mac.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            Form {
                TextField("Server", text: $host, prompt: Text("nas.local or nas.example.ts.net"))
                TextField("User name", text: $user)
                    .textContentType(.username)
                SecureField("Password", text: $password)
                    .textContentType(.password)
                DisclosureGroup("More options", isExpanded: $more) {
                    TextField("Port", value: $port, format: .number.grouping(.never))
                    TextField("Domain", text: $domain, prompt: Text("Usually empty"))
                }
            }
            .disabled(working)
            HStack {
                Button("Use the Password Finder Saved") {
                    error = nil
                    let h = trimmedHost
                    if let p = SMBPassword.load(host: h, port: port, user: user, finder: true) {
                        password = p
                    } else {
                        error = "The keychain has no password for \(user) on \(h)."
                    }
                }
                .buttonStyle(.link)
                .disabled(working || trimmedHost.isEmpty || user.isEmpty)
            }
            if working { Text("Signing in…").foregroundStyle(.secondary) }
            if let error { Text(error).foregroundStyle(.red).textSelection(.enabled) }
            HStack {
                Button("Cancel", action: onCancel).keyboardShortcut(.cancelAction)
                Spacer()
                Button("Sign In") { signIn() }
                    .buttonStyle(.borderedProminent)
                    .keyboardShortcut(.defaultAction)
                    .disabled(working || trimmedHost.isEmpty || user.isEmpty || password.isEmpty || !(1...65535).contains(port))
            }
        }
        .padding(24)
        .frame(minWidth: 460)
    }

    /// The server as typed, without smb:// or a share after it.
    private var trimmedHost: String {
        var h = host.trimmingCharacters(in: .whitespacesAndNewlines)
        if h.lowercased().hasPrefix("smb://") { h = String(h.dropFirst(6)) }
        return h.split(separator: "/").first.map(String.init) ?? ""
    }

    private func signIn() {
        working = true
        error = nil
        Task {
            do {
                let remote = try await model.addSMBServer(host: trimmedHost, port: port, user: user,
                                                          domain: domain, password: password)
                password = ""
                working = false
                onSignedIn(remote)
            } catch {
                self.error = error.localizedDescription
                working = false
            }
        }
    }
}

/// Signs in to Proton Drive. The password is sent to Proton and not
/// kept: MediaLayer keeps only the session. When Proton ends it, the
/// sync's error says so, and the user signs in again here from Add
/// Source. A 2FA code or a mailbox password is asked for when the account
/// needs one.
struct ProtonSignInView: View {
    @State var user: String
    let onCancel: () -> Void
    let onSignedIn: (String) -> Void

    /// The sign-in's steps. A security key's PIN has a step of its own,
    /// with no Return shortcut, and the touch a screen with no fields at
    /// all: a YubiKey touched early types a one-time code and presses
    /// Return, which must never land in a field or press a button.
    private enum Step { case account, pin }

    @State private var step = Step.account
    @State private var password = ""
    @State private var mailbox = ""
    @State private var code = ""
    @State private var askCode = false
    @State private var askMailbox = false
    @State private var pin = "" // the security key's; cleared after each try
    @State private var codeInstead = false // the account has a 2FA code too
    @State private var working = false
    @State private var touchKey = Core.KeyTouch.idle
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Sign in to Proton Drive").font(.title2)
            if touchKey != .idle {
                touchScreen
            } else if step == .pin {
                pinStep
            } else {
                accountStep
            }
            if working && touchKey == .idle {
                Text("Signing in…").foregroundStyle(.secondary)
            }
            if let error { Text(error).foregroundStyle(.red).textSelection(.enabled) }
            HStack {
                Button("Cancel") {
                    Core.cancelProtonSignIn()
                    onCancel()
                }.keyboardShortcut(.cancelAction)
                Spacer()
                if touchKey == .idle { primaryButton }
            }
        }
        .padding(24)
        .frame(minWidth: 460)
        // Ends a sign-in under way, or one kept waiting for the PIN.
        .onDisappear { Core.cancelProtonSignIn() }
        // A sign-in with a security key waits for its touch.
        .task(id: working) {
            while working && !Task.isCancelled {
                touchKey = Core.protonKeyWaiting
                try? await Task.sleep(nanoseconds: 250_000_000)
            }
            touchKey = .idle
        }
    }

    private var accountStep: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Your password goes to Proton only. MediaLayer keeps the session Proton gives it, which unlocks your files until Proton ends it. One Proton account can be connected at a time.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            Form {
                TextField("Username or email", text: $user)
                    .textContentType(.username)
                SecureField("Password", text: $password)
                    .textContentType(.password)
                if askMailbox {
                    SecureField("Mailbox password", text: $mailbox)
                }
                if askCode {
                    TextField("2FA code", text: $code, prompt: Text("From your authenticator app"))
                        .textContentType(.oneTimeCode)
                }
            }
            .disabled(working)
        }
    }

    private var pinStep: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Your security key has a PIN. Type it here and click Continue. Don't touch the key yet: MediaLayer will tell you when.")
                .fixedSize(horizontal: false, vertical: true)
            Form {
                LabeledContent("Username", value: user)
                SecureField("Security key PIN", text: $pin)
                    .textContentType(.oneTimeCode) // not a password to save
                    .onSubmit {} // Return does nothing here
            }
            .disabled(working)
            if codeInstead {
                Button("Use a code from your authenticator app instead") {
                    pin = ""
                    error = nil
                    askCode = true
                    step = .account
                }
                .buttonStyle(.link)
                .disabled(working)
            }
        }
    }

    private var touchScreen: some View {
        VStack(spacing: 12) {
            Image(systemName: "key.fill").font(.system(size: 40))
            if touchKey == .toPick {
                Text("Touch your security key").font(.title3.bold())
                Text("Touch the key while it blinks, to use it for this sign-in. Then you'll enter its PIN.")
                    .foregroundStyle(.secondary).multilineTextAlignment(.center)
            } else {
                Text("Touch your security key to sign in").font(.title3.bold())
                Text("Touch the key while it blinks, to finish signing in.")
                    .foregroundStyle(.secondary).multilineTextAlignment(.center)
            }
        }
        .frame(maxWidth: .infinity)
        .padding(.vertical, 24)
    }

    @ViewBuilder private var primaryButton: some View {
        switch step {
        case .account:
            Button("Sign In", action: signIn)
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.defaultAction)
                .disabled(working || user.trimmingCharacters(in: .whitespaces).isEmpty || password.isEmpty
                          || (askMailbox && mailbox.isEmpty))
        case .pin:
            // No Return shortcut: only a click sends the PIN.
            Button("Continue", action: sendPIN)
                .buttonStyle(.borderedProminent)
                .disabled(working || pin.isEmpty)
        }
    }

    /// Checks the PIN before it goes to the key, where a wrong one costs
    /// one of the key's few tries.
    private func sendPIN() {
        if let problem = Core.securityKeyPINProblem(pin) {
            pin = ""
            error = problem
            return
        }
        signIn()
    }

    private func signIn() {
        working = true
        error = nil
        let pinNow = step == .pin ? pin : ""
        Task {
            do {
                let remote = try await Core.connectProton(user: user, password: password, mailbox: mailbox, code: code, pin: pinNow)
                pin = ""
                working = false
                onSignedIn(remote)
            } catch let e as Core.ProtonSignInError {
                working = false
                error = e.message
                code = "" // a code is good once
                pin = ""
                switch e.need {
                case .twoFA: askCode = true; step = .account
                case .mailbox: askMailbox = true; step = .account
                case .pin:
                    codeInstead = e.or == .twoFA
                    if step != .pin { error = nil } // the step says it
                    step = .pin
                case nil: break
                }
            } catch {
                working = false
                code = ""
                pin = ""
                self.error = error.localizedDescription
            }
        }
    }
}

/// Hides the window title in the toolbar, keeping it for the Window menu
/// and Mission Control where the OS allows.
struct HiddenWindowTitle: ViewModifier {
    func body(content: Content) -> some View {
        if #available(macOS 15.0, *) {
            content.toolbar(removing: .title)
        } else {
            content.navigationTitle("")
        }
    }
}

/// One line of text, centred. When it is wider than its room it scrolls
/// slowly to its end and back, pausing at each end, as in iTunes' display.
/// Text that fits doesn't move, and each scroll is a finite animation, so
/// nothing animates between them.
struct MarqueeText: View {
    let text: String
    let font: Font
    let height: CGFloat
    @State private var textWidth: CGFloat = 0
    @State private var atEnd = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        GeometryReader { g in
            let overflow = max(0, textWidth - g.size.width)
            Text(text).font(font).lineLimit(1).fixedSize()
                .background(GeometryReader { t in
                    Color.clear
                        .onAppear { textWidth = t.size.width }
                        .onChange(of: t.size.width) { _, w in textWidth = w }
                })
                .offset(x: overflow > 4 && atEnd ? -overflow : 0)
                .frame(width: g.size.width, alignment: overflow > 4 ? .leading : .center)
                // Restarts when the text or its room changes.
                .task(id: Int(overflow)) {
                    atEnd = false
                    guard overflow > 4, !reduceMotion else { return }
                    let leg = Double(overflow) / 25
                    while !Task.isCancelled {
                        try? await Task.sleep(nanoseconds: 2_000_000_000)
                        if Task.isCancelled { return }
                        withAnimation(.linear(duration: leg)) { atEnd.toggle() }
                        try? await Task.sleep(nanoseconds: UInt64(leg * 1_000_000_000))
                    }
                }
        }
        .frame(height: height)
        .clipped()
        .id(text) // a new track starts again from the left
    }
}
