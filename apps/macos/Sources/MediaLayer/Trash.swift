import SwiftUI

/// The Trash: the tracks deleted from the library in MediaLayer, which
/// every source keeps in its trash for 30 days. Restore puts a track back
/// everywhere; Empty Trash deletes it for good. Each waits for a sync,
/// which the core starts, and the list is as the last sync saw it.
@MainActor
final class TrashModel: ObservableObject {
    @Published private(set) var entries: [TrashEntry] = []
    /// The last action that failed, for an alert.
    @Published var error: String?
    /// Tracks the user asked to delete from the library, waiting for the
    /// confirmation.
    @Published var confirmingDelete: [String]?
    /// Some of them are a cue sheet's tracks, which go with their file.
    var deletesWholeFiles = false
    /// A track of each file the user asked to split into a file per
    /// track, waiting for the confirmation.
    @Published var confirmingSplit: [String]?

    func reload() {
        let new = Core.trash()
        if new != entries { entries = new }
    }

    func restore(_ ids: [Int64]) {
        run { try Core.restoreFromTrash(ids) }
    }

    func empty(_ ids: [Int64]) {
        run { try Core.emptyTrash(ids) }
    }

    /// Splits the files of these tracks (after the confirmation).
    func split(trackIDs: [String]) {
        run { try Core.splitTracks(trackIDs) }
    }

    /// Deletes files from the library (after the confirmation).
    func delete(fileIDs: [String]) {
        run { try Core.deleteTracks(fileIDs: fileIDs) }
    }

    private func run(_ action: () throws -> Void) {
        do { try action() } catch { self.error = error.localizedDescription }
    }
}

/// How the Trash groups its tracks, as the column browser does the
/// library.
enum TrashGrouping: String, CaseIterable, Identifiable {
    case genre = "Genre", artist = "Artist", composer = "Composer", album = "Album"
    var id: String { rawValue }

    func value(_ e: TrashEntry) -> String {
        let v: String?
        switch self {
        case .genre: v = e.genre
        case .artist: v = e.artist
        case .composer: v = e.composer
        case .album: v = e.album
        }
        return (v ?? "").isEmpty ? "Unknown \(rawValue)" : v!
    }
}

/// The Trash screen: groups on the left, the tracks of the selected
/// group on the right, Restore and Empty Trash below.
struct TrashView: View {
    @ObservedObject var trash: TrashModel
    @EnvironmentObject var core: StatusModel
    @AppStorage("trashGrouping") private var grouping = TrashGrouping.artist
    /// The selected group; "" (or nothing selected) is all of them. A
    /// group's name is never "": a track without the tag is in "Unknown".
    @State private var group: String? = ""
    @State private var selection = Set<TrashEntry.ID>()
    @State private var sortOrder = [KeyPathComparator(\TrashEntry.deletedAt, order: .reverse)]
    /// The tracks Empty Trash would delete, while it asks.
    @State private var emptying: [TrashEntry]?

    private var groups: [(name: String, count: Int)] {
        Dictionary(grouping: trash.entries, by: grouping.value)
            .map { (name: $0.key, count: $0.value.count) }
            .sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }

    private var shown: [TrashEntry] {
        trash.entries.filter { (group ?? "").isEmpty || grouping.value($0) == group }.sorted(using: sortOrder)
    }

    private var selected: [TrashEntry] { shown.filter { selection.contains($0.id) } }

    var body: some View {
        VStack(spacing: 0) {
            if trash.entries.isEmpty {
                ContentUnavailableView("The Trash is empty", systemImage: "trash",
                                       description: Text("Songs you delete from the library stay here for 30 days."))
            } else {
                HSplitView {
                    groupList.frame(minWidth: 160, idealWidth: 200, maxWidth: 320)
                    table.frame(minWidth: 360)
                }
            }
            Divider()
            bar
        }
        .onAppear { trash.reload() }
        .onChange(of: grouping) { group = ""; selection = [] }
        .onChange(of: trash.entries) { _, entries in
            let ids = Set(entries.map(\.id))
            selection = selection.filter(ids.contains)
            if let g = group, !g.isEmpty, !entries.contains(where: { grouping.value($0) == g }) { group = "" }
        }
        .confirmationDialog(emptyTitle, isPresented: Binding(get: { emptying != nil }, set: { if !$0 { emptying = nil } }),
                            presenting: emptying) { list in
            Button("Delete Permanently", role: .destructive) { trash.empty(list.map(\.id)) }
        } message: { _ in
            Text("MediaLayer deletes them from the trash of each source. You can’t undo this.")
        }
    }

    private var emptyTitle: String {
        guard let n = emptying?.count else { return "" }
        return n == 1 ? "Delete 1 song permanently from each source?" : "Delete \(n) songs permanently from each source?"
    }

    private var groupList: some View {
        VStack(spacing: 0) {
            Picker("Browse by", selection: $grouping) {
                ForEach(TrashGrouping.allCases) { Text($0.rawValue).tag($0) }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .padding(8)
            List(selection: $group) {
                Text("All (\(trash.entries.count))").tag("")
                ForEach(groups, id: \.name) { g in
                    HStack {
                        Text(g.name).lineLimit(1)
                        Spacer()
                        Text("\(g.count)").foregroundStyle(.secondary).monospacedDigit()
                    }
                    .tag(g.name)
                }
            }
            .listStyle(.inset)
        }
    }

    private var table: some View {
        Table(shown, selection: $selection, sortOrder: $sortOrder) {
            TableColumn("Title", value: \.sortTitle) { e in Text(e.sortTitle).lineLimit(1) }
            TableColumn("Artist", value: \.sortArtist) { e in Text(e.sortArtist).lineLimit(1) }
            TableColumn("Album", value: \.sortAlbum) { e in Text(e.sortAlbum).lineLimit(1) }
            TableColumn("Deleted", value: \.deletedAt) { e in
                Text(e.deletedAt, format: .dateTime.day().month().year().hour().minute())
                    .help(e.device.map { "Deleted on \($0)" } ?? "")
            }
            TableColumn("Days Left", value: \.daysLeft) { e in
                Text(e.daysLeft == 1 ? "1 day" : "\(e.daysLeft) days").monospacedDigit()
            }
            .width(min: 60, ideal: 70)
            TableColumn("Copies", value: \.copies) { e in
                HStack(spacing: 4) {
                    Text("\(e.copies)").monospacedDigit()
                    if e.offline == true {
                        Image(systemName: "wifi.slash").foregroundStyle(.secondary)
                            .help("No source with a copy can be reached now, so a Restore waits for one.")
                    }
                }
            }
            .width(min: 50, ideal: 60)
        }
        .contextMenu(forSelectionType: TrashEntry.ID.self) { ids in
            let list = shown.filter { ids.contains($0.id) }
            Button("Restore") { trash.restore(list.map(\.id)) }.disabled(list.isEmpty || core.status.isBusy)
            Button("Delete Permanently…") { emptying = list }.disabled(list.isEmpty || core.status.isBusy)
        }
    }

    private var bar: some View {
        HStack {
            if core.status.isBusy {
                Text("Syncing…").foregroundStyle(.secondary)
            } else if let notice = core.status.notice, !notice.isEmpty {
                Text(notice).foregroundStyle(.secondary).lineLimit(2)
            }
            Spacer()
            Button("Restore") { trash.restore(selected.map(\.id)) }
                .disabled(selected.isEmpty || core.status.isBusy)
                .help("Put the selected songs back in the library, on every source")
            Button("Empty Trash…") { emptying = selected.isEmpty ? shown : selected }
                .disabled(shown.isEmpty || core.status.isBusy)
                .help(selected.isEmpty ? "Delete the songs shown for good" : "Delete the selected songs for good")
        }
        .padding(8)
        .background(.bar)
    }
}

private extension TrashEntry {
    var sortTitle: String { title ?? (path as NSString).lastPathComponent }
    var sortArtist: String { artist ?? "" }
    var sortAlbum: String { album ?? "" }
}

/// Delete from Library's confirmation, and the Trash's errors. On the
/// library window, so they show with the sidebar collapsed.
struct DeleteDialogs: ViewModifier {
    @ObservedObject var trash: TrashModel

    func body(content: Content) -> some View {
        content
            .confirmationDialog(deleteTitle,
                                isPresented: Binding(get: { trash.confirmingDelete != nil },
                                                     set: { if !$0 { trash.confirmingDelete = nil } }),
                                presenting: trash.confirmingDelete) { ids in
                Button("Delete from Library", role: .destructive) { trash.delete(fileIDs: ids) }
            } message: { _ in
                Text((trash.deletesWholeFiles
                        ? "A track from a cue sheet can't be deleted alone: its whole file goes, with every track in it. "
                        : "") +
                    "MediaLayer moves them to the trash of each source, where they stay for 30 days. You can restore them from the Trash.")
            }
            .confirmationDialog(splitTitle,
                                isPresented: Binding(get: { trash.confirmingSplit != nil },
                                                     set: { if !$0 { trash.confirmingSplit = nil } }),
                                presenting: trash.confirmingSplit) { ids in
                Button("Split into Tracks") { trash.split(trackIDs: ids) }
            } message: { _ in
                Text("MediaLayer writes a FLAC file for each track of its cue sheet, beside the CD’s file, and checks each against the CD’s audio. Then it moves the CD’s file to the trash of each source, where it stays for 30 days. The cue sheet stays.")
            }
            .alert("Couldn’t change the Trash",
                   isPresented: Binding(get: { trash.error != nil }, set: { if !$0 { trash.error = nil } })) {
            } message: { Text(trash.error ?? "") }
    }

    private var splitTitle: String {
        guard let n = trash.confirmingSplit?.count else { return "" }
        return n == 1 ? "Split 1 file into its tracks?" : "Split \(n) files into their tracks?"
    }

    private var deleteTitle: String {
        guard let n = trash.confirmingDelete?.count else { return "" }
        if trash.deletesWholeFiles { return n == 1 ? "Delete 1 file from the library?" : "Delete \(n) files from the library?" }
        return n == 1 ? "Delete 1 song from the library?" : "Delete \(n) songs from the library?"
    }
}

/// The Trash's row in the sidebar, above the sources.
struct TrashRow: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject var trash: TrashModel

    private var selected: Bool { model.sidebarSelection == .trash }

    var body: some View {
        Button { model.sidebarSelection = .trash } label: {
            HStack {
                Label("Trash", systemImage: trash.entries.isEmpty ? "trash" : "trash.fill")
                Spacer()
                if !trash.entries.isEmpty {
                    Text("\(trash.entries.count)").foregroundStyle(.secondary).monospacedDigit()
                }
            }
            .padding(.horizontal, 8)
            .padding(.vertical, 4)
            .contentShape(Rectangle())
            .background(selected ? Color.accentColor.opacity(0.2) : .clear,
                        in: RoundedRectangle(cornerRadius: 5, style: .continuous))
        }
        .buttonStyle(.plain)
        .padding(.horizontal, 10)
        .padding(.bottom, 4)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }
}
