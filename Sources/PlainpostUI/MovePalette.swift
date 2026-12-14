import SwiftUI

/// V's folder picker: the folders a conversation can move to, filtered by what's typed, with
/// one highlighted for Return. Pure, so the filter and the arrows are tested without a view.
struct MovePaletteModel: Equatable {
    let folders: [MailFolderRef]
    /// A new query highlights its first folder.
    var query = "" {
        didSet { highlightedIndex = 0 }
    }
    private var highlightedIndex = 0

    init(folders: [MailFolderRef]) {
        self.folders = folders
    }

    /// The folders whose name contains the query, ignoring case, accents and outer spaces.
    var visible: [MailFolderRef] {
        let query = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !query.isEmpty else { return folders }
        return folders.filter { $0.name.range(of: query, options: [.caseInsensitive, .diacriticInsensitive]) != nil }
    }

    var highlighted: MailFolderRef? {
        let visible = visible
        return visible.indices.contains(highlightedIndex) ? visible[highlightedIndex] : nil
    }

    /// ↑/↓: the highlight moves within the visible folders and stops at either end.
    mutating func move(by offset: Int) {
        let count = visible.count
        guard count > 0 else { return }
        highlightedIndex = min(max(highlightedIndex + offset, 0), count - 1)
    }

    func isHighlighted(_ folder: MailFolderRef) -> Bool { highlighted == folder }
}

/// The move palette over the mailbox, on the shared palette chrome: type to filter, ↑↓ to
/// choose, Return to move, Esc to close. The conversation it moves is the caption under the rows.
struct MovePalettePanel: View {
    @State private var model: MovePaletteModel
    /// "Sender · Subject" of the conversation being moved.
    let contextLine: String
    let reduceMotion: Bool
    let move: (MailFolderRef) -> Void
    let close: () -> Void
    @FocusState private var searchFocused: Bool

    init(
        folders: [MailFolderRef], contextLine: String, reduceMotion: Bool,
        move: @escaping (MailFolderRef) -> Void, close: @escaping () -> Void
    ) {
        self._model = State(initialValue: MovePaletteModel(folders: folders))
        self.contextLine = contextLine
        self.reduceMotion = reduceMotion
        self.move = move
        self.close = close
    }

    /// Eight whole folder rows; more scroll.
    static let listHeight = PlainpostPaletteMetrics.listHeight(
        for: Array(repeating: .row, count: 8), maxHeight: .greatestFiniteMagnitude
    )

    var body: some View {
        PlainpostPaletteSurface(width: 480) {
            VStack(spacing: 0) {
                SearchField(
                    "Move to folder…",
                    text: $model.query,
                    isFocused: $searchFocused,
                    accessibilityIdentifier: "movePalette.search",
                    onSubmit: { if let folder = model.highlighted { move(folder) } }
                )
                results
                    #if os(iOS)
                    .frame(maxHeight: 240)
                    #else
                    .frame(height: Self.listHeight)
                    #endif
                #if os(macOS)
                PlainpostPaletteCaption(text: contextLine, hints: [PlainpostPaletteHint(key: "↩", title: "Move"), .close])
                #else
                if !contextLine.isEmpty {
                    PlainpostPaletteCaption(text: contextLine)
                }
                #endif
            }
        }
        .paletteKeys { key in
            switch key {
            case .up: model.move(by: -1)
            case .down: model.move(by: 1)
            case .submit: if let folder = model.highlighted { move(folder) }
            case .close: close()
            }
            return true
        }
        #if os(macOS)
        .onExitCommand(perform: close)
        .focusSection()
        #endif
        .onKeyPress(.escape) {
            close()
            return .handled
        }
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityLabel(Text("Move to"))
        .accessibilityIdentifier("movePalette")
        .onAppear { searchFocused = true }
    }

    @ViewBuilder
    private var results: some View {
        if model.folders.isEmpty {
            PlainpostPaletteEmpty(title: "This conversation has no other folder to move to.")
        } else if model.visible.isEmpty {
            PlainpostPaletteEmpty(title: "No matching folders")
        } else {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        ForEach(model.visible, id: \.path) { folder in
                            row(folder).id(folder.path)
                        }
                    }
                    .padding(PlainpostPaletteMetrics.listPadding)
                }
                .onChange(of: model.highlighted?.path) { _, path in
                    guard let path else { return }
                    withAnimation(reduceMotion ? nil : .easeInOut(duration: 0.12)) { proxy.scrollTo(path) }
                }
            }
        }
    }

    private func row(_ folder: MailFolderRef) -> some View {
        let highlighted = model.isHighlighted(folder)
        return Button { move(folder) } label: {
            PlainpostRow(
                systemImage: MailboxFolder.systemImage(for: folder.role), title: folder.name, style: .palette, isSelected: highlighted
            ) {
                if highlighted { Keycap("↩", on: .overlay) }
            }
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(highlighted ? .isSelected : [])
    }
}

/// What V opened the move palette on: the conversation, or every selected one, where they can
/// go, and its context line.
struct MovePaletteRequest: Equatable {
    let messageIDs: [String]
    let folders: [MailFolderRef]
    let contextLine: String
}
