import SwiftUI
import PlainpostCore
import PlainpostDB
import UniformTypeIdentifiers

public struct ComposerWindow: View {
    @Environment(\.mailContactDirectoryModel) private var contactDirectory
    #if os(iOS)
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    #endif
    @Bindable var viewModel: ComposerViewModel
    /// The AI writing menu, when this host offers AI; nil hides it.
    let aiMenu: ComposeAIMenuModel?
    @State private var isCloseConfirmationPresented = false
    let close: () -> Void
    let showsEmbeddedChrome: Bool
    let showsCommandBar: Bool
    /// The host's suggestions (the Mac reader's inline reply); else this composer's own.
    private let hostSuggestions: RecipientSuggestionProvider?
    @StateObject private var ownSuggestions: RecipientSuggestionProvider
    /// Draft with AI: true once, when the composer should start Draft reply as it opens.
    var takesAIDraftOnOpen: () -> Bool = { false }
    @FocusState private var focus: ComposeField?
    #if os(macOS)
    @StateObject private var closeGuard = ComposeWindowCloseGuard()
    #endif
    @State private var showsCc = false
    @State private var showsBcc = false
    @State private var choosesFrom = false
    #if os(iOS)
    // A hardware keyboard on iPad: the shortcuts and ⌘K palette (`ComposeKeyboardShortcuts`).
    @State private var editor = ComposeEditorController()
    @State private var isBodyFocused = false
    @State private var showsPalette = false
    @State private var showsAIBar = false
    @State private var isImporting = false
    @State private var importFailure: String?
    @State private var showsSendLater = false
    @State private var showsRemindMe = false
    /// "Aa": the formatting row shows above the body. Off until asked for; remembered.
    @AppStorage(ComposeFormattingPreference.key) private var showsFormatting = ComposeFormattingPreference.defaultValue
    #endif

    /// `loadCorrespondents`: the people this account has mailed with, for suggestions and the
    /// several-people check; nil suggests from Contacts alone.
    public init(
        viewModel: ComposerViewModel,
        aiMenu: ComposeAIMenuModel? = nil,
        close: @escaping () -> Void,
        showsEmbeddedChrome: Bool = true,
        showsCommandBar: Bool = true,
        loadCorrespondents: (() async -> CorrespondentHistory)? = nil,
        takesAIDraftOnOpen: @escaping () -> Bool = { false }
    ) {
        self.viewModel = viewModel
        self.aiMenu = aiMenu
        self.close = close
        self.showsEmbeddedChrome = showsEmbeddedChrome
        self.showsCommandBar = showsCommandBar
        self.hostSuggestions = nil
        self.takesAIDraftOnOpen = takesAIDraftOnOpen
        _ownSuggestions = StateObject(wrappedValue: RecipientSuggestionProvider(
            contacts: nil, history: loadCorrespondents ?? { .empty }
        ))
    }

    private var suggestions: RecipientSuggestionProvider { hostSuggestions ?? ownSuggestions }

    public var body: some View {
        content
            .task {
                suggestions.useContacts(contactDirectory)
                await contactDirectory?.requestAccessAndRefresh()
            }
    }

    #if os(macOS)
    /// A window of its own: the Mac compose surface. Its close button saves first, and asks
    /// when the draft can't be saved (`ComposeWindowCloseGuard`).
    private var content: some View {
        ComposeSurface(
            composer: viewModel,
            aiMenu: aiMenu,
            suggestions: suggestions,
            style: .window,
            close: {
                closeGuard.allowsClose = true
                close()
            },
            takesAIDraftOnOpen: takesAIDraftOnOpen,
            askToCloseRequests: closeGuard.askRequests
        )
        .background(WindowAccessor { [closeGuard, viewModel] window in
            closeGuard.install(on: window, composer: viewModel)
        })
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        // One surface: the title bar wears the body's colour, not a band of its own.
        .toolbarBackgroundVisibility(.hidden, for: .windowToolbar)
        // The title in primary 13 pt semibold: the system's drew grey on this see-through bar
        // even in the key window, and read as disabled (r10 panel). The window keeps its
        // `navigationTitle` for the Window menu.
        .toolbar(removing: .title)
        .toolbar {
            ToolbarItem(placement: .navigation) {
                Text(ComposeWindowTitle.text(subject: viewModel.subject))
                    .font(PlainpostTokens.Typography.headline)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(1)
                    .padding(.leading, PlainpostTokens.Spacing.xs)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("compose.window.title")
            }
            .sharedBackgroundVisibility(.hidden)
        }
        .containerBackground(PlainpostTokens.Palette.canvas, for: .window)
        // Closing the window any way (its close button too) saves what's unsaved.
        .onDisappear { viewModel.saveOnDismiss() }
    }
    #else
    private var content: some View {
        VStack(alignment: .leading, spacing: 0) {
            if showsEmbeddedChrome {
                ComposerHeader(mode: viewModel.presentationMode, close: requestClose,
                               compact: isCompactHeight)
            }

            // With little height (an iPhone in landscape with the keyboard
            // up) the address fields and editor scroll between the pinned
            // header and command bar; with room, the editor fills it.
            ComposerScrollingContent(
                minimumEditorHeight: ComposerBodyEditor.minimumBlockHeight(
                    hasReplyContext: viewModel.replyContext != nil
                )
            ) {
                addressFields
            } editor: {
                bodyEditor
            }

            if showsCommandBar {
                ComposerCommandBar(viewModel: viewModel, aiMenu: aiMenu, aiBarPresented: $showsAIBar,
                                   showsFormatting: $showsFormatting, onSendScheduled: close)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.windowBackground)
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .overlay(alignment: .top) {
            if showsPalette {
                ComposeCommandPalette(available: availableCommands, run: run, close: { showsPalette = false })
                    .padding(.top, PlainpostTokens.Spacing.m)
            }
        }
        .background {
            ComposeKeyboardShortcuts(
                available: availableCommands, canSend: viewModel.canPerformSendAction, run: run,
                send: send, togglePalette: { showsPalette.toggle() }, escape: escape
            )
        }
        .fileImporter(isPresented: $isImporting, allowedContentTypes: [.item], allowsMultipleSelection: true) { result in
            switch result {
            case let .success(urls): Task { await attach(urls) }
            case .failure: importFailure = "Plainpost couldn't open the file picker."
            }
        }
        .composerSchedulePickers(composer: viewModel, showsSendLater: $showsSendLater, showsRemindMe: $showsRemindMe,
                                 onScheduled: close)
        .alert("Attachment", isPresented: Binding(get: { importFailure != nil }, set: { if !$0 { importFailure = nil } })) {
            Button("OK") { importFailure = nil }
        } message: {
            Text(importFailure ?? "")
        }
        .composeAIAlerts(aiMenu)
        .onAppear {
            aiMenu?.refresh()
            viewModel.recipientNameLookup = { [weak suggestions] address in
                suggestions?.knownNames(for: address) ?? []
            }
        }
        .onDisappear { aiMenu?.stop() }
        .alert(
            "Keep this draft?",
            isPresented: $isCloseConfirmationPresented
        ) {
            Button("Keep Draft") {
                guard viewModel.hasUnsavedChanges else {
                    close()
                    return
                }
                Task {
                    do {
                        try await viewModel.saveDraft()
                        if !viewModel.hasUnsavedChanges { close() }
                    } catch {
                        // The composer keeps the message open and shows its save error.
                    }
                }
            }
            if viewModel.canDeleteSavedDraft || !viewModel.hasSavedDraft {
                Button("Delete Draft", role: .destructive) {
                    Task {
                        do {
                            try await viewModel.discardDraft()
                            close()
                        } catch {
                            // The composer stays open and shows its delete error.
                        }
                    }
                }
            } else {
                Button("Discard Changes", role: .destructive) { close() }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text(viewModel.canDeleteSavedDraft || !viewModel.hasSavedDraft
                 ? "Keep it for later or delete it from this device."
                 : "Keep the saved draft or discard your latest changes.")
        }
    }

    private var addressFields: some View {
        VStack(alignment: .leading, spacing: 0) {
            ComposeRecipientFields(
                composer: viewModel, suggestions: suggestions, focus: $focus,
                showsCc: $showsCc, showsBcc: $showsBcc, choosesFrom: $choosesFrom,
                focusBody: { focus = nil }
            )
            ComposeStatusRows(composer: viewModel, aiMenu: aiMenu)
        }
        .disabled(viewModel.isWorking)
    }

    // MARK: Hardware keyboard

    /// What ⌘K's palette and the keyboard shortcuts offer now.
    private var availableCommands: [ComposeCommand] {
        ComposeCommand.availableOnIOS(composer: viewModel, aiVisible: aiMenu?.isVisible == true,
                                      canChangeFrom: viewModel.fromAccounts.count > 1)
    }

    private func run(_ command: ComposeCommand) {
        showsPalette = false
        switch command {
        case .remindMe: showsRemindMe = true
        case .sendLater: showsSendLater = true
        case .insertSnippet:
            isBodyFocused = true
            editor.openSnippetPicker()
        case .addCc:
            showsCc = true
            focus = .cc
        case .addBcc:
            showsBcc = true
            focus = .bcc
        case .changeFrom: choosesFrom = true
        case .attach: isImporting = true
        case .ai: showsAIBar = true
        case .sendSeparately:
            Task { if await viewModel.sendSeparately() { close() } }
        case .popOut, .sendAndDone, .discard: break
        }
    }

    /// ⌘↩, as the Send button does.
    private func send() {
        showsPalette = false
        guard viewModel.canPerformSendAction else { return }
        Task { if await viewModel.performSendAction() { close() } }
    }

    /// Esc: closes the palette when it shows; else saves and closes, asking only when the
    /// draft can't be saved.
    private func escape() {
        if showsPalette {
            showsPalette = false
            return
        }
        guard !viewModel.isWorking else { return }
        Task {
            if await viewModel.saveBeforeClosing() {
                close()
            } else {
                isCloseConfirmationPresented = true
            }
        }
    }

    private func attach(_ urls: [URL]) async {
        let failures = await viewModel.importAttachments(from: urls) { url, existing in
            try AttachmentImport.attachment(from: url, addingTo: existing)
        }
        if !failures.isEmpty { importFailure = failures.joined(separator: "\n") }
    }

    private var bodyEditor: some View {
        ComposerBodyEditor(
            composer: viewModel,
            placeholder: viewModel.presentationMode == .newMessage ? "Write your message" : "Write your reply",
            close: escape,
            aiMenu: aiMenu,
            editor: editor,
            isFocused: $isBodyFocused,
            showsFormattingBar: showsFormatting
        )
        .disabled(viewModel.isWorking)
    }

    private func requestClose() {
        guard !viewModel.isWorking else { return }
        if (viewModel.hasUnsavedChanges || viewModel.hasSavedDraft) && !viewModel.isSendScheduled {
            isCloseConfirmationPresented = true
            return
        }
        close()
    }

    private var isCompactHeight: Bool {
        verticalSizeClass == .compact
    }
    #endif
}

#if os(iOS)
/// Scrolls the composer's address fields and editor. The editor is given the
/// viewport's remaining height, never less than it needs, so with room it
/// fills the composer and without it the whole block scrolls. One view tree in
/// both cases, so the editor keeps focus as the keyboard changes the height.
struct ComposerScrollingContent<Fields: View, Editor: View>: View {
    let minimumEditorHeight: CGFloat
    /// Where the bar pinned below with `safeAreaInset` begins, in global coordinates: the editor
    /// ends there. With the keyboard up the scroll view's frame already stops above the keyboard
    /// while its bottom inset still counts it, so the insets alone took the keyboard off twice and
    /// left the editor at its minimum, cutting the text off mid-page. Nil: the insets.
    var bottomEdge: CGFloat? = nil
    @ViewBuilder let fields: () -> Fields
    @ViewBuilder let editor: () -> Editor
    @State private var viewportHeight: CGFloat = 0
    @State private var fieldsHeight: CGFloat = 0
    /// Where the fields begin on screen, and how far the content has scrolled: together, where
    /// they begin when not scrolled.
    @State private var fieldsTop: CGFloat = 0
    @State private var scrolled: CGFloat = 0

    var body: some View {
        ScrollView(.vertical) {
            VStack(alignment: .leading, spacing: 0) {
                fields()
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { fieldsHeight = $0 }
                    .onGeometryChange(for: CGFloat.self) { $0.frame(in: .global).minY } action: { fieldsTop = $0 }
                editor()
                    .frame(height: Self.editorHeight(
                        viewport: bottomEdge.map { $0 - (fieldsTop + scrolled) } ?? viewportHeight,
                        fields: fieldsHeight,
                        minimum: minimumEditorHeight
                    ))
            }
        }
        .scrollBounceBehavior(.basedOnSize)
        // What shows between the bars pinned above and below (`safeAreaInset`), so the editor
        // ends where they begin rather than running on under them.
        .onGeometryChange(for: CGFloat.self) { proxy in
            proxy.size.height - proxy.safeAreaInsets.top - proxy.safeAreaInsets.bottom
        } action: { viewportHeight = $0 }
        .onScrollGeometryChange(for: CGFloat.self) { $0.contentOffset.y + $0.contentInsets.top } action: { _, offset in
            scrolled = offset
        }
        .frame(maxHeight: .infinity)
    }

    static func editorHeight(viewport: CGFloat, fields: CGFloat, minimum: CGFloat) -> CGFloat {
        max(minimum, viewport - fields)
    }
}
#endif

#if os(iOS)
/// The iPad composer's title bar: "New message" or "Reply draft" and Close.
struct ComposerHeader: View {
    let mode: ComposerPresentationMode
    let close: () -> Void
    var compact = false

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            Text(title)
                .font(PlainpostTokens.Typography.panelTitle)
            Spacer()
            Button(action: close) {
                PlainpostIconGlyph(systemImage: "xmark")
            }
            .buttonStyle(.plainpostIcon(.tile))
            .help("Close composer")
            .accessibilityLabel(Text("Close composer"))
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.vertical, compact ? PlainpostTokens.Spacing.xs : PlainpostTokens.Spacing.m)
        .background(.bar)
        .overlay(alignment: .bottom) { Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1) }
    }

    private var title: String {
        switch mode {
        case .newMessage:
            "New message"
        case .reply:
            "Reply draft"
        }
    }
}
#endif

/// How the body editor takes its height.
enum ComposeBodySizing: Equatable {
    /// Fills what its host gives it, never below `minimum` (a compose window, iPhone, iPad).
    case fills(minimum: CGFloat)
    /// Sizes to its text (the Mac's inline reply): about three lines when empty, growing with
    /// what's written up to a share of the viewport, then scrolling (`ComposeBodyGrowth`).
    case grows
}

/// The inline reply's body height: at least 80 pt of writing space (about four lines), so an
/// empty reply isn't a tall blank card before its toolbar (all three r6 reviewers), then the
/// text's own height, capped at 60% of the viewport (the reader's visible height), past which
/// the editor scrolls.
enum ComposeBodyGrowth {
    /// Writing room for about four lines of 13 pt text with the editor's insets.
    static let minimumHeight: CGFloat = 80
    static let maximumViewportFraction: CGFloat = 0.6

    static func height(content: CGFloat, viewport: CGFloat) -> CGFloat {
        let cap = max(minimumHeight, (viewport * maximumViewportFraction).rounded())
        return min(max(content.rounded(.up), minimumHeight), cap)
    }
}

struct ComposerBodyEditor: View {
    /// On iOS the editor shrinks to make room for the keyboard, so the
    /// address fields and Send bar stay on screen.
    static var minimumEditorHeight: CGFloat {
        #if os(iOS)
        72
        #else
        260
        #endif
    }

    #if os(iOS)
    /// The whole editor block at its smallest: formatting toolbar, text view,
    /// top padding and, for a reply, the quoted-text line.
    static func minimumBlockHeight(hasReplyContext: Bool) -> CGFloat {
        minimumEditorHeight + 56 + (hasReplyContext ? 56 : 0)
    }
    #endif

    /// Between the text's last line and the line after it.
    static let metaLineGap: CGFloat = 10

    let composer: ComposerViewModel
    let placeholder: String
    let close: () -> Void
    /// The AI writing menu, when the host has one. The editor lends it the selection.
    private let aiMenu: ComposeAIMenuModel?
    /// The host's editor (the Mac surface drives snippets and focus through it); without one
    /// the editor keeps its own and binds ⌘; itself.
    private let hostEditor: ComposeEditorController?
    private let isFocused: Binding<Bool>?
    private let sizing: ComposeBodySizing
    /// The formatting row above the text ("Aa" in the footer). Its keys work either way.
    private let showsFormattingBar: Bool
    /// The signature library, for the line after the text (the Mac's); nil leaves it out.
    private let signatures: SignaturesViewModel?
    /// What the editor sits on: the line after the text covers the text scrolling under it.
    private let surface: Color
    @State private var ownEditor = ComposeEditorController()
    @Environment(\.composeTextLeading) private var textLeading
    #if os(macOS)
    /// Where the text's last line ends, from the editor's top, as it scrolls.
    @State private var textBottom: CGFloat = 0
    @State private var metaHeight: CGFloat = 0
    @State private var viewportHeight: CGFloat = 0
    /// The text's own height, insets included (`.grows`).
    @State private var contentHeight: CGFloat = 0
    /// The visible height of what the reply sits in (`.grows`): the reader's scroll view.
    @State private var containerHeight: CGFloat = 0
    #endif

    init(
        composer: ComposerViewModel,
        placeholder: String,
        close: @escaping () -> Void = {},
        aiMenu: ComposeAIMenuModel? = nil,
        editor: ComposeEditorController? = nil,
        isFocused: Binding<Bool>? = nil,
        sizing: ComposeBodySizing = .fills(minimum: ComposerBodyEditor.minimumEditorHeight),
        showsFormattingBar: Bool = true,
        signatures: SignaturesViewModel? = nil,
        surface: Color = PlainpostTokens.Palette.canvas
    ) {
        self.composer = composer
        self.placeholder = placeholder
        self.close = close
        self.aiMenu = aiMenu
        self.hostEditor = editor
        self.isFocused = isFocused
        self.sizing = sizing
        self.showsFormattingBar = showsFormattingBar
        self.signatures = signatures
        self.surface = surface
    }

    private var editor: ComposeEditorController { hostEditor ?? ownEditor }

    /// The host's text column (`composeTextLeading`, the Mac reader's card stack) less the text
    /// view's own inset, so the first glyph lands on it; else 12 pt.
    private var leadingPadding: CGFloat {
        #if os(macOS)
        textLeading.map { max(0, $0 - ComposeTextView.textInset.width) } ?? 12
        #else
        12
        #endif
    }

    #if os(macOS)
    /// The Mac keeps only the signature's text after the body; its controls are in the footer.
    private var hasMetaLine: Bool {
        ComposeMetaLine(composer: composer, showsSignature: signatures != nil).signaturePreview != nil
    }
    #else
    private var hasMetaLine: Bool {
        !ComposeMetaLine(composer: composer, showsSignature: signatures != nil).isEmpty
    }
    #endif

    var body: some View {
        VStack(spacing: 0) {
            if showsFormattingBar {
                MarkdownFormattingToolbar(controller: editor)
            }
            sized(textView)
                #if os(macOS)
                .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { viewportHeight = $0 }
                .overlay(alignment: .topLeading) {
                    if hasMetaLine { placedMetaLine }
                }
                #endif
                // The snippet picker opens at the caret, over the text.
                .overlay(alignment: .topLeading) {
                    if let templates = composer.templates {
                        ComposeSnippetPopover(controller: editor, templates: templates)
                    }
                }
                .background {
                    if hostEditor == nil {
                        // ⌘; opens the snippet picker at the caret.
                        Button("Insert Snippet") { editor.openSnippetPicker() }
                            .keyboardShortcut(";", modifiers: [.command])
                            .opacity(0)
                            .frame(width: 0, height: 0)
                            .accessibilityHidden(true)
                    }
                }

            #if os(iOS)
            if hasMetaLine {
                ComposeMetaLineView(composer: composer, library: signatures)
                    .padding(.horizontal, PlainpostTokens.Spacing.s)
                    .padding(.vertical, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
            }
            #endif
        }
        .padding(.leading, leadingPadding)
        .padding(.trailing, PlainpostTokens.Spacing.m)
        .padding(.top, sizing == .grows ? 2 : 10)
        #if os(macOS)
        .background {
            if sizing == .grows {
                // The reader's visible height: what the reply may take 60% of.
                Color.clear
                    .containerRelativeFrame(.vertical)
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { containerHeight = $0 }
                    .hidden()
            }
        }
        #endif
        .onAppear {
            aiMenu?.textSelection = editor
            editor.snippetTemplates = { [weak composer] in composer?.templates?.templates ?? [] }
        }
    }

    @ViewBuilder
    private func sized(_ view: some View) -> some View {
        switch sizing {
        case let .fills(minimum):
            view.frame(minHeight: minimum, maxHeight: .infinity)
        case .grows:
            #if os(macOS)
            view.frame(height: ComposeBodyGrowth.height(
                content: contentHeight + (hasMetaLine ? metaHeight : 0), viewport: containerHeight
            ))
            #else
            view.frame(minHeight: ComposeBodyGrowth.minimumHeight)
            #endif
        }
    }

    #if os(macOS)
    /// Right after the text's last line while there's room, then held at the editor's foot
    /// with the text scrolling above it (the editor's bottom inset is its height).
    private var placedMetaLine: some View {
        ComposeMetaLineView(composer: composer, library: signatures, part: .signaturePreview)
            // In line with the text, which starts inside the text view's inset.
            .padding(.horizontal, ComposeTextView.textInset.width)
            .padding(.top, Self.metaLineGap)
            .padding(.bottom, PlainpostTokens.Spacing.s)
            .background(surface)
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { metaHeight = $0 }
            .offset(y: ComposeMetaLinePlacement.offset(
                textBottom: textBottom, height: metaHeight, viewport: viewportHeight
            ))
    }
    #endif

    @ViewBuilder
    private var textView: some View {
        #if os(macOS)
        ComposeTextView(composer: composer, controller: editor, placeholder: placeholder, onCancel: close,
                        isFocused: isFocused, bottomInset: hasMetaLine ? metaHeight : 0,
                        textBottomChanged: { textBottom = $0 },
                        contentHeightChanged: { contentHeight = $0 })
        #else
        ComposeTextView(composer: composer, controller: editor, placeholder: placeholder, onCancel: close,
                        isFocused: isFocused)
        #endif
    }
}

/// Where the line after the body sits: just under the text's last line, never past the
/// editor's foot.
enum ComposeMetaLinePlacement {
    static func offset(textBottom: CGFloat, height: CGFloat, viewport: CGFloat) -> CGFloat {
        max(0, min(textBottom, viewport - height))
    }
}

/// The status capsule's colour and glyph, from the composer's `StatusKind` (never its words):
/// a failure or warning in its status colour and glyph, the rest a check in the kind's colour.
/// Pure, so one test covers both apps.
struct ComposerStatusCapsuleLook: Equatable {
    let tint: Color
    /// The glyph before the words; nil while work is under way (a spinner shows).
    let systemImage: String?

    static func look(kind: StatusKind, isWorking: Bool) -> ComposerStatusCapsuleLook {
        let glyph: String? = switch kind {
        case _ where isWorking: nil
        case .error, .warning: kind.systemImage
        case .success, .info, .neutral: StatusKind.success.systemImage
        }
        return .init(tint: kind.color, systemImage: glyph)
    }
}

/// Where the iPad's draft stands, in its command bar: a spinner or glyph and the words, on a
/// soft capsule, coloured by `kind` (`ComposerViewModel.displayStatusKind`).
public struct ComposerToolbarStatusCapsule: View {
    public let isWorking: Bool
    public let message: String
    public let kind: StatusKind

    public init(isWorking: Bool, message: String, kind: StatusKind = .neutral) {
        self.isWorking = isWorking
        self.message = message
        self.kind = kind
    }

    public var body: some View {
        let look = ComposerStatusCapsuleLook.look(kind: kind, isWorking: isWorking)
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            if let systemImage = look.systemImage {
                Image(systemName: systemImage)
            } else {
                ProgressView()
                    .controlSize(.small)
                    .tint(look.tint)
            }
            Text(message)
                #if os(iOS)
                .fixedSize(horizontal: false, vertical: true)
                #else
                .lineLimit(1)
                #endif
        }
        .font(PlainpostTokens.Typography.callout.weight(.medium))
        .foregroundStyle(look.tint)
        .padding(.horizontal, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
        .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
        .background(PlainpostTokens.Palette.softFill, in: Capsule())
        .accessibilityElement(children: .combine)
    }
}

/// Undo Send's countdown: "Sending in 7s" with Undo, then "Sending…" without.
struct UndoSendPendingPresentation: Equatable {
    let message: String
    let actionTitle: String?

    /// `count` is how many messages a Send Separately batch holds: "Sending 4 messages in 7s".
    init(deadline: Date, date: Date, count: Int = 1) {
        let what = count > 1 ? " \(UndoSendBatchSummary.messages(count))" : ""
        guard date < deadline else {
            message = "Sending\(what)…"
            actionTitle = nil
            return
        }

        let seconds = max(0, Int(deadline.timeIntervalSince(date).rounded(.up)))
        message = "Sending\(what) in \(seconds)s"
        actionTitle = "Undo"
    }
}

#if os(iOS)
/// The iPad composer's bottom bar: where the draft stands, then Aa, ✦, snippets and Send.
struct ComposerCommandBar: View {
    var viewModel: ComposerViewModel
    /// The AI writing menu, first among the actions when the host offers AI. Insert Snippet
    /// goes beside it.
    var aiMenu: ComposeAIMenuModel? = nil
    /// The host's AI bar state, so its ⌘J and palette open the same bar; nil lets the button
    /// keep its own and bind ⌘J itself.
    var aiBarPresented: Binding<Bool>? = nil
    /// "Aa": the formatting row above the body; nil hides the button.
    var showsFormatting: Binding<Bool>? = nil
    var onSendScheduled: () -> Void = {}
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            if viewModel.statusMessage != nil {
                ComposerToolbarStatusCapsule(
                    isWorking: viewModel.isWorking,
                    message: viewModel.displayStatusMessage,
                    kind: viewModel.displayStatusKind
                )
            }
            Spacer(minLength: 0)
            actions
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.vertical, verticalSizeClass == .compact ? PlainpostTokens.Spacing.xs : PlainpostTokens.Spacing.m)
        .background(.bar)
        .overlay(alignment: .top) { Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1) }
    }

    private var actions: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            if let showsFormatting {
                Button { showsFormatting.wrappedValue.toggle() } label: {
                    PlainpostIconGlyph(systemImage: ComposeFooterItem.formatting.symbol ?? "textformat")
                }
                .buttonStyle(.plainpostIcon(.tile, isActive: showsFormatting.wrappedValue))
                .accessibilityLabel(ComposeFooterItem.formatting.title)
                .accessibilityValue(showsFormatting.wrappedValue ? "Shown" : "Hidden")
                .accessibilityIdentifier(ComposeFooterItem.formatting.identifier)
            }
            if let aiMenu {
                if let aiBarPresented {
                    ComposeAIBarButton(model: aiMenu, isPresented: aiBarPresented, bindsShortcut: false)
                } else {
                    ComposeAIBarButton(model: aiMenu)
                }
            }
            if let templates = viewModel.templates {
                InsertSnippetMenu(composer: viewModel, templates: templates)
                    .controlSize(.large)
            }
            // The one primary: the accent fill, as Send is on the Mac and the iPhone.
            ComposerSendControl(composer: viewModel, usesSendShortcut: false, onDone: onSendScheduled)
                .menuStyle(.button)
                .buttonStyle(.plainpost(.primary, size: .regular, shape: .capsule))
        }
    }
}
#endif
