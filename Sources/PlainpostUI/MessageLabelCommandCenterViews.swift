import SwiftUI

struct MessageLabelCommandCenterPanel: View {
    @ObservedObject var viewModel: MessageLabelCommandCenterViewModel
    @ObservedObject var labelActions: MessageLabelActions
    let reduceMotion: Bool
    let onClose: () -> Void
    @FocusState private var searchFocused: Bool

    init(
        viewModel: MessageLabelCommandCenterViewModel,
        labelActions: MessageLabelActions,
        reduceMotion: Bool,
        onClose: @escaping () -> Void = {}
    ) {
        self.viewModel = viewModel
        self.labelActions = labelActions
        self.reduceMotion = reduceMotion
        self.onClose = onClose
    }

    private var context: MessageLabelCommandCenterContext? {
        viewModel.context
    }

    private var content: MessageLabelMenuContent {
        guard let context else { return .empty }
        return labelActions.menuContent(for: context.messageID)
    }

    /// Every conversation the palette labels.
    private var messageIDs: [String] { context?.messageIDs ?? [] }

    /// Over several conversations: whether every one has the label, as the iPhone's sheet reads it.
    private var onEvery: ((String) -> Bool)? {
        let ids = messageIDs
        guard ids.count > 1 else { return nil }
        let labels = labelActions
        return { labelID in MailLabelBatch.isOnEvery(labelID, labels, messageIDs: ids) }
    }

    /// Taps wait until every conversation's labels have loaded and none is mid-change.
    private var isBusy: Bool {
        MailLabelBatch.isBusy(labelActions, messageIDs: messageIDs)
    }

    private var presentation: MessageLabelCommandPresentation {
        switch content {
        case .items(let items):
            viewModel.presentation(items: items, onEvery: onEvery)
        case .loading, .loadFailed, .empty:
            viewModel.presentation(items: [])
        }
    }

    /// The most the list takes; it shows whole rows only, so it is often a little shorter.
    static let maxListHeight: CGFloat = 368

    /// The list's height: whole rows up to `maxListHeight`; the loading, failed and empty
    /// states take all of it.
    private var listHeight: CGFloat {
        let presentation = presentation
        guard case .items = content, !(presentation.assigned.isEmpty && presentation.available.isEmpty) else {
            return Self.maxListHeight
        }
        let items: [PlainpostPaletteMetrics.ListItem] = [presentation.assigned, presentation.available]
            .filter { !$0.isEmpty }
            .flatMap { [.header] + Array(repeating: .row, count: $0.count) }
        return PlainpostPaletteMetrics.listHeight(for: items, maxHeight: Self.maxListHeight)
    }

    private var searchDisabled: Bool {
        if case .loading = content {
            true
        } else {
            false
        }
    }

    var body: some View {
        PlainpostPaletteSurface(width: 560) {
            VStack(spacing: 0) {
                SearchField(
                    "Add or remove labels…",
                    text: $viewModel.query,
                    isFocused: $searchFocused,
                    isDisabled: searchDisabled,
                    accessibilityIdentifier: "labelCommandCenter.search",
                    onSubmit: submitSelected
                )
                results
                    #if os(iOS)
                    .frame(maxHeight: 240)
                    #else
                    .frame(height: listHeight)
                    #endif
                PlainpostPaletteCaption(text: captionText, hints: [PlainpostPaletteHint(key: "↩", title: "Toggle"), .close])
            }
        }
        #if os(iOS)
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        #else
        // The field stays put while the list sizes itself to whole rows: the panel hangs from
        // the top of a frame its tallest list fills.
        .frame(height: PlainpostPaletteMetrics.fieldHeight + Self.maxListHeight + PlainpostPaletteCaption.height,
               alignment: .top)
        #endif
        .paletteKeys { key in
            switch key {
            #if os(macOS)
            case .up: moveSelection(.up)
            case .down: moveSelection(.down)
            #else
            case .up, .down: break
            #endif
            case .submit: submitSelected()
            case .close: close()
            }
            return true
        }
        .onKeyPress(.escape) {
            close()
            return .handled
        }
        #if os(macOS)
        .onExitCommand(perform: close)
        .focusSection()
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityLabel(Text("Labels"))
        .animation(
            reduceMotion ? nil : .easeInOut(duration: 0.16),
            value: labelActions.revision
        )
        .onAppear {
            searchFocused = true
            viewModel.reconcileSelection(in: presentation)
        }
        .onChange(of: viewModel.query) { _, _ in
            viewModel.reconcileSelection(in: presentation)
        }
        .onChange(of: labelActions.revision) { _, _ in
            viewModel.reconcileSelection(in: presentation)
        }
        .task(id: appearanceKey) {
            guard let context else { return }
            await labelActions.runAppearanceTasks(messageIDs: context.messageIDs)
        }
    }

    private var appearanceKey: MessageLabelPaletteRefreshKey? {
        context.map {
            MessageLabelPaletteRefreshKey(
                messageIDs: $0.messageIDs,
                revision: labelActions.revision
            )
        }
    }

    /// Under the rows: how many labels the email has, then which email it is.
    private var captionText: String {
        [effectiveLabelCountText, contextLine].filter { !$0.isEmpty }.joined(separator: "  ·  ")
    }

    private var contextLine: String {
        context?.line ?? ""
    }

    @ViewBuilder
    private var results: some View {
        switch content {
        case .loading:
            ProgressView()
                .controlSize(.small)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .accessibilityLabel(Text("Loading labels"))
        case .loadFailed:
            VStack(spacing: 10) {
                Text("Labels couldn’t be loaded.")
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(.secondary)
                Button("Retry", action: retry)
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        case .empty:
            PlainpostPaletteEmpty(title: "This account has no labels.")
        case .items:
            if presentation.assigned.isEmpty,
               presentation.available.isEmpty {
                PlainpostPaletteEmpty(title: "No matching labels")
            } else {
                ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        if !presentation.assigned.isEmpty {
                            section(
                                title: "Assigned",
                                commands: presentation.assigned
                            )
                        }
                        if !presentation.available.isEmpty {
                            section(
                                title: "Available",
                                commands: presentation.available
                            )
                        }
                    }
                    // The list opens with a group title (Assigned or Available).
                    .padding(PlainpostPaletteMetrics.listPadding(startsWithHeader: true))
                }
                // ↑/↓ keep the highlighted label in view.
                .onChange(of: viewModel.selectedLabelID) { _, id in
                    guard let id else { return }
                    proxy.scrollTo(id)
                }
                }
            }
        }
    }

    @ViewBuilder
    private func section(
        title: String,
        commands: [MessageLabelCommand]
    ) -> some View {
        PlainpostPaletteSectionHeader(title: title)
        ForEach(commands) { command in
            MessageLabelCommandRow(
                command: command,
                highlighted: command.labelID == viewModel.selectedLabelID,
                pending: isBusy
            ) {
                Task { await execute(command) }
            }
            .id(command.labelID)
        }
    }

    private var effectiveLabelCountText: String {
        let count = presentation.effectiveLabelCount
        return count == 1 ? "1 label assigned" : "\(count) labels assigned"
    }

    #if os(macOS)
    private func moveSelection(_ direction: MoveCommandDirection) {
        let mapped: MailboxRowMoveDirection?
        switch direction {
        case .up:
            mapped = .up
        case .down:
            mapped = .down
        default:
            mapped = nil
        }
        guard let mapped else { return }
        viewModel.moveSelection(mapped, in: presentation)
    }
    #endif

    private func submitSelected() {
        guard let command = presentation.actionableCommands.first(
            where: { $0.labelID == viewModel.selectedLabelID }
        ) else {
            return
        }
        Task { await execute(command) }
    }

    private func retry() {
        let ids = messageIDs
        Task { for id in ids { await labelActions.retry(messageID: id) } }
    }

    func execute(_ command: MessageLabelCommand) async {
        // Over several conversations, only once every one's labels are known.
        guard command.isActionable, let context, context.messageIDs.count < 2 || !isBusy else { return }
        let on: Bool
        switch command.kind {
        case .add:
            on = true
        case .remove:
            on = false
        case .ruleOwned:
            return
        }
        // Only a change that took leaves an Undo, for the conversations it changed.
        if let change = await labelActions.toggle(
            labelID: command.labelID, title: command.labelTitle, on: on, messageIDs: context.messageIDs
        ) {
            viewModel.record(change, labels: labelActions)
        }
        viewModel.reconcileSelection(in: presentation)
    }

    private func close() {
        onClose()
    }
}

private struct MessageLabelCommandRow: View {
    let command: MessageLabelCommand
    let highlighted: Bool
    let pending: Bool
    let action: () -> Void

    var body: some View {
        Group {
            if command.isActionable {
                Button(action: action) {
                    content
                }
                .buttonStyle(.plain)
                .disabled(pending)
                .accessibilityValue(
                    command.accessibilitySelectionValue(
                        highlighted: highlighted
                    ) ?? ""
                )
            } else {
                content
                    .accessibilityAddTraits(.isStaticText)
            }
        }
        .help(command.ownershipHelp ?? "")
    }

    private var content: some View {
        PlainpostRow(
            systemImage: systemImage,
            title: command.title,
            subtitle: command.ownershipHelp,
            style: .palette, isSelected: highlighted
        ) {
            if pending, command.isActionable {
                ProgressView().controlSize(.small)
            } else if highlighted, command.isActionable {
                Keycap("↩", on: .overlay)
            }
        }
    }

    private var systemImage: String {
        switch command.kind {
        case .add:
            "tag"
        case .remove:
            "tag.slash"
        case .ruleOwned:
            "tag.fill"
        }
    }
}

/// What the palette's label loading follows: its conversations and the labels' revision.
struct MessageLabelPaletteRefreshKey: Equatable, Hashable, Sendable {
    let messageIDs: [String]
    let revision: UInt64
}
