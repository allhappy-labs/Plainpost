#if os(macOS)
import AppKit
import Combine
import PlainpostCore
import SwiftUI
import UniformTypeIdentifiers

/// The Mac composer, inline in a thread or in a window, in compose's Superhuman-like style:
/// a form of To (Cc and Bcc on demand), From and Subject (behind the inline reply's one-line
/// "Draft to Priya Shah ⌄" header until asked for or needed), the
/// several-people and missing-attachment banners, the attachment strip, the Markdown body, its
/// signature's text, and a footer: Send, Send later and Remind me, then ⋯ (formatting, snippets,
/// signature, quoted text), ✦ AI (with Writing Tools), Attach, Dictate and Discard. ⌘K opens compose's own command palette while it has focus; its commands have
/// shortcuts of their own.
/// The draft saves itself as it is written; closing asks only when it can't be saved.
struct ComposeSurface: View {
    enum Style: Equatable {
        /// Under the message it answers, in the reader.
        case inline
        /// A window of its own (New Message, a popped-out reply, a restored draft).
        case window
    }

    @Bindable var composer: ComposerViewModel
    let aiMenu: ComposeAIMenuModel?
    @ObservedObject var suggestions: RecipientSuggestionProvider
    let style: Style
    /// Closes compose once the draft is safe (✕, Escape, and after Send).
    let close: () -> Void
    /// ⌥⌘↩: the inline reply moves into a window. Nil in a window.
    var popOut: (() -> Void)? = nil
    /// The mailbox window an inline reply is in, which marks its conversation Done after
    /// ⇧⌘↩ Send & Done. Nil in a window: the key mailbox window does.
    var doneOriginWindowID: UUID? = nil
    /// True once when compose opened from Draft with AI: Draft reply starts at once.
    var takesAIDraftOnOpen: () -> Bool = { false }
    /// ⌘⇧, in an inline reply: the session's discard, which reopens it inline on Undo. Nil in a
    /// window: it discards here and a mailbox window offers Undo.
    var discard: (() -> Void)? = nil
    /// An inline reply's ↩ ▾: Reply, Reply All or Forward in place, keeping what's written (the
    /// iPhone card's switch, through the same `ComposeCoordinator.switchCard`). Nil hides it.
    var replyModes: ReplyModeControls? = nil
    /// Opens with the ⌘K palette showing (design snapshots).
    var showsPaletteOnAppear = false
    /// Files attached once it appears, as if dropped on it (hosted tests: a drop or the file
    /// picker can't be driven there).
    var attachesOnAppear: [URL] = []
    /// Bumped by the window's close button when closing should ask first.
    var askToCloseRequests = 0

    @Environment(\.controlActiveState) private var controlActiveState
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    /// Set inside the reader's card stack, where the reply is one of the card's sections.
    @Environment(\.readerStackEdges) private var readerStackEdges
    @State private var editor = ComposeEditorController()
    @FocusState private var focus: ComposeField?
    @State private var isBodyFocused = false
    @State private var showsCc = false
    @State private var showsBcc = false
    @State private var choosesFrom = false
    /// The inline reply's header is open: To, Cc, Bcc, From and Subject show under it. A
    /// window always shows them.
    @State private var showsHeaderFields = false
    @State private var showsAIBar = false
    @State private var showsPalette = false
    /// The palette's search field has the keyboard.
    @State private var isPaletteFocused = false
    @State private var showsSendLater = false
    @State private var showsRemindMe = false
    /// The footer's Send later or Remind me popover.
    @State private var footerOptions: ComposeSendOptionsSheet.Picker?
    @State private var popoverCloseClock = ComposePopoverCloseClock()
    @State private var isImporting = false
    @State private var isDropTargeted = false
    @State private var importFailure: String?
    /// Photos over the size cap, waiting on the choice of a smaller version.
    @State private var photoSizing: PendingPhotoSizing?
    @State private var isConfirmingUnsavedClose = false
    @State private var checks: ComposeContextCheckModel?
    /// The send waiting on the missing-attachment prompt, while it shows.
    @State private var pendingSend: PendingSend?
    @State private var routingID = UUID()
    @StateObject private var voice = VoiceDraftModel(makeTranscriber: ComposeVoice.makeTranscriber)
    /// Discard from a window with no mailbox window to offer Undo: it asks first.
    @State private var confirmsDiscardWithoutUndo = false
    /// "Aa": the formatting row shows above the body. Off until asked for; remembered.
    @AppStorage(ComposeFormattingPreference.key) private var showsFormatting = ComposeFormattingPreference.defaultValue

    private enum PendingSend { case send, separately, sendAndDone }

    /// Whether compose has the keyboard: one of its fields, its body or its palette, in the
    /// key window. Its shortcuts (and ⌘K's palette) apply only then, so the mailbox keeps its
    /// own while an inline reply sits in the reader.
    private var hasFocus: Bool {
        (focus != nil || isBodyFocused || (showsPalette && isPaletteFocused)) && controlActiveState == .key
    }

    /// A window is all compose: its shortcuts apply whatever has focus in it.
    private var shortcutsActive: Bool { style == .window || hasFocus }

    var body: some View {
        column
        // A reply that can't go as it is (no one to send to, a From that's gone) opens the
        // inline header, as choosing From (⇧⌘F) does.
        .onChange(of: choosesFrom) { _, choosing in
            if choosing { showsHeaderFields = true }
        }
        .onChange(of: composer.isPreparingContext) { _, _ in revealFieldsIfNeeded() }
        .onChange(of: composer.sendBlockedReason) { _, _ in revealFieldsIfNeeded() }
    }

    private var column: some View {
        VStack(alignment: .leading, spacing: 0) {
            if style == .inline { header }
            contextBanners
            if showsFields {
                ComposeRecipientFields(
                    composer: composer, suggestions: suggestions, focus: $focus,
                    showsCc: $showsCc, showsBcc: $showsBcc, choosesFrom: $choosesFrom,
                    focusBody: { isBodyFocused = true }
                )
                .disabled(composer.isWorking || composer.isPreparingContext)
                .environment(\.composeFloatsSuggestions, style == .window)
                // Over the status rows and the body, for the suggestions floating out of it.
                .zIndex(1)
            }
            statusRows
            writingArea
        }
        .environment(\.composeTextLeading, textLeading)
        .background(surface)
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .tint(PlainpostTokens.Palette.accent)
        .overlay(alignment: .top) {
            if showsPalette {
                ComposeCommandPalette(
                    available: availableCommands, run: run, close: closePalette,
                    focusChanged: { isPaletteFocused = $0 }
                )
                    .padding(.top, style == .inline ? 44 : 12)
                    .transition(reduceMotion ? .opacity : .opacity.combined(with: .scale(scale: 0.98)))
                    .zIndex(5)
            }
        }
        .overlay {
            if isDropTargeted {
                RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous)
                    .stroke(PlainpostTokens.Palette.accent, style: StrokeStyle(lineWidth: 2, dash: [6, 4]))
                    .background(PlainpostTokens.Palette.accent.opacity(0.06))
                    .overlay(Label("Drop to attach", systemImage: "paperclip").font(.headline))
                    .allowsHitTesting(false)
                    .accessibilityIdentifier("compose.drop-target")
            }
        }
        .onDrop(of: [.fileURL], isTargeted: $isDropTargeted) { providers in
            Task {
                let urls = await AttachmentImport.fileURLs(from: providers)
                await attach(urls)
            }
            return true
        }
        .fileImporter(isPresented: $isImporting, allowedContentTypes: [.item], allowsMultipleSelection: true) { result in
            switch result {
            case let .success(urls): Task { await attach(urls) }
            case .failure: importFailure = "Plainpost couldn't open the file picker."
            }
        }
        .background { shortcuts }
        .background { WindowKeyMonitor(handle: handleKey) }
        .composeAIAlerts(aiMenu)
        .composerSchedulePickers(composer: composer, showsSendLater: notingClose($showsSendLater), showsRemindMe: notingClose($showsRemindMe),
                                 onScheduled: close)
        .modifier(ComposeWindowNeedsSyncSheet(model: style == .window ? composer.schedulingRouter?.needsSync : nil, host: routingID))
        .photoSizingAlert($photoSizing, choose: finishSizing)
        .alert("Attachment", isPresented: Binding(get: { importFailure != nil }, set: { if !$0 { importFailure = nil } })) {
            Button("OK") { importFailure = nil }
        } message: {
            Text(importFailure ?? "")
        }
        .alert("Discard this draft?", isPresented: $confirmsDiscardWithoutUndo) {
            Button("Discard", role: .destructive) { discardHere() }
            Button("Keep Editing", role: .cancel) {}
        } message: {
            Text("With no mail window open, this can't be undone.")
        }
        .alert("This draft couldn't be saved", isPresented: $isConfirmingUnsavedClose) {
            Button("Try Again") { requestClose() }
            Button("Discard Changes", role: .destructive, action: close)
            Button("Keep Editing", role: .cancel) {}
        } message: {
            Text("Closing now loses what you wrote.")
        }
        .onExitCommand(perform: escape)
        .onChange(of: askToCloseRequests) { _, _ in isConfirmingUnsavedClose = true }
        .onChange(of: voice.notice) { _, notice in
            if let notice { composer.statusMessage = notice }
        }
        // Going to another field closes the snippet picker, as typing in the body does; and a
        // field taking the keyboard (⇧⌘C, Tab) opens the inline header.
        .onChange(of: focus) { _, field in
            guard field != nil else { return }
            if editor.snippet != nil { editor.closeSnippetPicker() }
            showsHeaderFields = true
        }
        .onChange(of: composer.isSendScheduled) { _, scheduled in
            if scheduled { close() }
        }
        .onChange(of: committedRecipients) { _, _ in checks?.evaluateRecipients(to: composer.to, cc: composer.cc) }
        .onChange(of: composer.attachmentItems.isEmpty) { _, isEmpty in
            if !isEmpty, pendingSend != nil { pendingSend = nil }
        }
        .onReceive(suggestions.$hasLoadedHistory) { loaded in
            if loaded { checks?.historyDidLoad() }
        }
        .onChange(of: hasFocus, initial: true) { _, focused in updateRouting(focused) }
        .task { await suggestions.loadHistoryIfNeeded() }
        .task { if !attachesOnAppear.isEmpty { await attach(attachesOnAppear) } }
        .onAppear(perform: appear)
        .onDisappear {
            ComposeCommandRouting.unregister(routingID)
            voice.composerWentAway()
            aiMenu?.stop()
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(style == .inline ? "compose.inline" : "compose.window")
    }

    /// The body and the footer. In a window they are the page, on the same surface as the fields
    /// above them (To, From, Subject and the title bar); inline they sit on the reply's own
    /// surface.
    @ViewBuilder
    private var writingArea: some View {
        let area = VStack(alignment: .leading, spacing: 0) {
            ComposerBodyEditor(
                composer: composer,
                placeholder: ComposePlaceholder.text(mode: composer.presentationMode),
                close: escape,
                aiMenu: aiMenu,
                editor: editor,
                isFocused: $isBodyFocused,
                sizing: style == .inline ? .grows : .fills(minimum: 220),
                showsFormattingBar: showsFormatting,
                // As the mail goes out: the text, the signature, then the quote.
                signatures: composer.signatures,
                surface: bodySurface
            )
            .disabled(composer.isWorking || composer.isPreparingContext)
            // In a window the text wraps at a reading measure (~640 pt), not the window's width.
            .frame(maxWidth: style == .window ? PlainpostTokens.Metrics.composeWindowBodyMaxWidth + 28 : .infinity, alignment: .leading)
            .frame(maxWidth: .infinity, alignment: .leading)
            footer
        }
        if style == .window {
            // One surface with the fields above: the body starts under Subject's own inset
            // hairline, so every divider in the window is inset to the margins alike.
            area
                .background(bodySurface)
        } else {
            area
        }
    }

    /// In the reader's card stack the reply is a section of the card, tinted a step toward the
    /// accent (`draftWell`) so it reads as the user's draft, not part of the message. An
    /// inline reply outside it is its own lifted card; a window's header band is the raised
    /// level, a step off its page (`bodySurface`).
    private var surface: Color {
        guard style == .inline else { return PlainpostTokens.Palette.canvas }
        return isInReaderStack ? PlainpostTokens.Palette.draftWell : PlainpostTokens.Palette.cardSurface
    }

    /// What the body is written on: the compose surface in a window, the reply's own inline.
    private var bodySurface: Color {
        style == .window ? PlainpostTokens.Palette.canvas : surface
    }

    private var isInReaderStack: Bool { style == .inline && readerStackEdges != nil }

    /// In the card stack the reply's text starts on its messages' text column: the card's
    /// padding, the 24 pt avatar and its gap (the sender name's x, where a message's body
    /// starts). Elsewhere compose keeps its own margins.
    private var textLeading: CGFloat? {
        isInReaderStack ? PlainpostTokens.Shell.readerTextLeading : nil
    }

    // MARK: Pieces

    /// The inline reply's one line: "Draft to Priya Shah ⌄", where the draft stands, then the
    /// quiet pop-out and close glyphs. The disclosure shows To, Cc, Bcc, From and Subject, so
    /// the reply doesn't repeat the thread's title.
    private var header: some View {
        HStack(alignment: .center, spacing: PlainpostTokens.Spacing.s) {
            // ↩ ▾: Reply, Reply All or Forward in place, keeping what's written.
            if let replyModes { ReplyModeMenu(controls: replyModes) }
            Button {
                withAnimation(reduceMotion ? nil : .easeOut(duration: 0.15)) { showsHeaderFields.toggle() }
            } label: {
                HStack(spacing: 5) {
                    // "Draft" in semibold primary, the rest quiet: the draft reads as yours, not
                    // as another message's sender line, and not as a link (r7 panel: the accent
                    // means "link" everywhere else).
                    (Text(titleParts.lead).font(PlainpostTokens.Typography.headline).foregroundStyle(PlainpostTokens.Palette.primaryText)
                        + Text(titleParts.rest).font(PlainpostTokens.Typography.callout).foregroundStyle(PlainpostTokens.Palette.secondaryText))
                        .lineLimit(1)
                        .truncationMode(.tail)
                    Image(systemName: "chevron.down")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                        .rotationEffect(.degrees(showsHeaderFields ? 180 : 0))
                }
                .frame(minHeight: 24)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help(showsHeaderFields ? "Hide recipients and subject" : "Show recipients, From and Subject")
            .accessibilityLabel(title)
            .accessibilityValue(showsHeaderFields ? "Expanded" : "Collapsed")
            .accessibilityHint("Shows To, Cc, Bcc, From and Subject")
            .accessibilityIdentifier("compose.header.disclosure")
            ComposeSaveStateLabel(composer: composer)
            Spacer(minLength: 8)
            if let popOut {
                headerButton("arrow.up.forward", help: "Open in Window (⌥⌘↩)", label: "Open in Window",
                             identifier: "compose.popOut", action: popOut)
            }
            headerButton("xmark", help: "Close (the draft is kept)", label: "Close",
                         identifier: "compose.close", action: requestClose)
        }
        .padding(.leading, textLeading ?? PlainpostTokens.Metrics.pageMargin)
        .padding(.trailing, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
        .padding(.top, PlainpostTokens.Spacing.s)
        .padding(.bottom, showsFields ? 0 : 2)
    }

    /// A header glyph: borderless and grey, primary on hover.
    private func headerButton(
        _ symbol: String, help: String, label: String, identifier: String, action: @escaping () -> Void
    ) -> some View {
        Button(action: action) {
            Image(systemName: symbol)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .medium))
                .frame(width: 24, height: 24)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plainpostIcon(.none))
        .help(help)
        .accessibilityLabel(label)
        .accessibilityIdentifier(identifier)
    }

    /// To, Cc, Bcc, From and Subject: always in a window; in an inline reply once its header
    /// is opened.
    private var showsFields: Bool { style == .window || showsHeaderFields }

    /// Opens the inline header when the reply can't go as it is: no one it can be sent to, or a
    /// From that's gone. Waits until the reply has been prepared.
    private func revealFieldsIfNeeded() {
        guard style == .inline, !showsHeaderFields, !composer.isPreparingContext else { return }
        if !ComposerDraftBuilder.recipientsAreSendable(to: composer.to, cc: composer.cc, bcc: composer.bcc)
            || composer.sendBlockedReason != nil {
            showsHeaderFields = true
        }
    }

    private var titleParts: ComposeHeaderTitle.Parts {
        ComposeHeaderTitle.parts(
            mode: composer.presentationMode, to: composer.to,
            isForward: composer.subject.lowercased().hasPrefix("fwd"),
            name: { [suggestions] in suggestions.knownNames(for: $0).first }
        )
    }

    private var title: String { titleParts.text }

    /// The several-people banner, and the missing-attachment prompt once Send was pressed.
    @ViewBuilder
    private var contextBanners: some View {
        if pendingSend != nil {
            ComposeContextBanner(
                kind: .missingAttachment,
                attach: {
                    pendingSend = nil
                    isImporting = true
                },
                sendAnyway: { if let pendingSend { perform(pendingSend) } }
            )
        } else if let people = checks?.severalPeople {
            ComposeContextBanner(
                kind: .severalPeople(count: people.count),
                sendSeparately: {
                    guard composer.canSendSeparately, !asksAboutMissingAttachment(before: .separately) else { return }
                    perform(.separately)
                },
                canSendSeparately: composer.canSendSeparately,
                moveToBcc: {
                    composer.moveRecipientsToBcc()
                    showsBcc = true
                    showsHeaderFields = true
                },
                keep: { checks?.keep() }
            )
        }
    }

    /// Below the fields: the attachments, progress, the AI status (`ComposeStatusRows`); what
    /// compose reports is in the footer.
    private var statusRows: some View {
        ComposeStatusRows(composer: composer, aiMenu: aiMenu, leading: textLeading)
    }

    @ViewBuilder
    private var footer: some View {
        if voice.isActive {
            VoiceInputBar(model: voice)
        } else {
            footerBar
        }
    }

    private var footerBar: some View {
        ComposeFooterBar(
            composer: composer,
            aiMenu: aiMenu,
            signatures: composer.signatures,
            // The inline header shows it; a window has no header.
            showsSaveState: style == .window,
            showsAIBar: $showsAIBar,
            bindsAIShortcut: shortcutsActive,
            attach: { isImporting = true },
            openSnippets: toggleSnippets,
            sendLater: { showsSendLater = true },
            remindMe: { showsRemindMe = true },
            requestScheduling: { composer.requestScheduling($0, host: sheetHost, resume: $1) },
            sendLaterAt: { date in
                Task { if await composer.sendLater(at: date) { close() } }
            },
            send: sendOrSave,
            sendSeparately: sendSeparately,
            discard: { run(.discard) },
            startVoice: voice.start,
            showWritingTools: ComposeEditorController.isWritingToolsAvailable ? { [editor] in editor.showWritingTools() } : nil,
            writingToolsDisabled: composer.isWorking || composer.isDraftingAIBody || composer.body.ghost != nil,
            showsFormatting: $showsFormatting,
            showsTopDivider: style == .window,
            options: Binding(get: { footerOptions }, set: { value in
                if value == nil { popoverCloseClock.noteClosed() }
                footerOptions = value
            })
        )
    }

    /// The compose commands' shortcuts, bound while compose has the keyboard (always in a
    /// window). ⌘K reaches the palette through `ComposeCommandRouting`, ahead of the app's
    /// Command Center.
    @ViewBuilder
    private var shortcuts: some View {
        if shortcutsActive {
            ZStack {
                ForEach(ComposeCommand.allCases.filter(bindsShortcut)) { command in
                    if let shortcut = command.shortcut {
                        Button(command.title) { if availableCommands.contains(command) { run(command) } }
                            .keyboardShortcut(shortcut.keyEquivalent, modifiers: shortcut.modifiers)
                    }
                }
                Button("Send") { sendOrSave() }
                    .keyboardShortcut(.return, modifiers: [.command])
                Button("Send") { sendOrSave() }
                    .keyboardShortcut("d", modifiers: [.command, .shift])
            }
            .opacity(0)
            .frame(width: 0, height: 0)
            .accessibilityHidden(true)
        }
    }

    // MARK: Commands

    /// What the palette offers now: only what can be done.
    private var availableCommands: [ComposeCommand] {
        ComposeCommand.allCases.filter { command in
            switch command {
            case .remindMe: composer.canRunSchedulingCommand(.followUps)
            case .sendLater: composer.canRunSchedulingCommand(.sendLater)
            case .insertSnippet: !(composer.templates?.templates.isEmpty ?? true)
            case .addCc: !(showsCc || !composer.cc.isEmpty)
            case .addBcc: !(showsBcc || !composer.bcc.isEmpty)
            case .changeFrom: composer.fromAccounts.count > 1
            case .attach: composer.attachmentImport == nil
            case .ai: aiMenu?.isVisible == true
            case .sendSeparately: composer.canSendSeparately
            // Only a reply or forward has a conversation to mark Done.
            case .sendAndDone: composer.offersSendAndDone
            case .popOut: popOut != nil
            // A scheduled message is cancelled from Scheduled: Undo couldn't put its time back.
            case .discard: !composer.isWorking && composer.heldScheduledSend == nil && !voice.isActive
            }
        }
    }

    private func run(_ command: ComposeCommand) {
        closePalette()
        switch command {
        case .remindMe:
            if composer.requestScheduling(.followUps, host: sheetHost, resume: { showsRemindMe = true }) { showsRemindMe = true }
        case .sendLater:
            if composer.requestScheduling(.sendLater, host: sheetHost, resume: { showsSendLater = true }) { showsSendLater = true }
        case .insertSnippet: openSnippets()
        case .addCc:
            showsHeaderFields = true
            showsCc = true
            focus = .cc
        case .addBcc:
            showsHeaderFields = true
            showsBcc = true
            focus = .bcc
        case .changeFrom:
            showsHeaderFields = true
            choosesFrom = true
        case .attach: isImporting = true
        case .ai: showsAIBar = true
        case .sendSeparately: sendSeparately()
        case .sendAndDone: sendAndDone()
        case .popOut: popOut?()
        case .discard: discardDraft()
        }
    }

    /// Whose the Needs Plainpost Sync sheet is: a window's own, or an inline reply's mail window's.
    private var sheetHost: UUID? { style == .window ? routingID : nil }

    private func closePalette() {
        showsPalette = false
        isPaletteFocused = false
    }

    private func openSnippets() {
        isBodyFocused = true
        editor.openSnippetPicker()
    }

    /// The footer's `;`: a second click closes the picker it opened.
    private func toggleSnippets() {
        isBodyFocused = true
        editor.toggleSnippetPicker()
    }

    private func updateRouting(_ focused: Bool) {
        if focused {
            ComposeCommandRouting.register(routingID) { showsPalette.toggle() }
        } else {
            ComposeCommandRouting.unregister(routingID)
        }
    }

    // MARK: Sending and closing

    private func sendOrSave() {
        // Send is always lit: a press that can't send says why in the footer (`beginSend()`).
        guard !voice.isActive, composer.beginSend(), !asksAboutMissingAttachment(before: .send) else { return }
        perform(.send)
    }

    /// Whether `command`'s shortcut is bound: ⌘J belongs to the footer's AI button, and ⇧⌘↩
    /// to a reply or forward only (for a new message it does nothing).
    private func bindsShortcut(_ command: ComposeCommand) -> Bool {
        // ⌘⇧, can't be bound as a SwiftUI shortcut; see `ComposeDiscardKeyMonitor`.
        guard command.shortcut != nil, command != .ai, command != .discard else { return false }
        return command != .sendAndDone || composer.sendAndDoneMessageID != nil
    }

    /// ⇧⌘↩: Send, with the conversation shown Done at once (committed once the send goes out).
    private func sendAndDone() {
        guard !voice.isActive, composer.beginSend(), !asksAboutMissingAttachment(before: .sendAndDone) else { return }
        perform(.sendAndDone)
    }

    private func sendSeparately() {
        guard composer.canSendSeparately, !asksAboutMissingAttachment(before: .separately) else { return }
        perform(.separately)
    }

    private func perform(_ send: PendingSend) {
        pendingSend = nil
        switch send {
        case .send: Task { if await composer.performSendAction() { close() } }
        case .separately: Task { if await composer.sendSeparately() { close() } }
        case .sendAndDone:
            Task { if await composer.performSendAndDone(originWindowID: doneOriginWindowID) { close() } }
        }
    }

    /// Shows the missing-attachment prompt and holds `send` behind it, when the body mentions
    /// an attachment and none is attached. Saving an in-place edit of a scheduled message
    /// doesn't ask.
    private func asksAboutMissingAttachment(before send: PendingSend) -> Bool {
        guard composer.heldScheduledSend == nil, let checks,
              checks.needsAttachmentPrompt(bodyMarkdown: composer.bodyMarkdown,
                                           attachmentCount: composer.attachmentItems.count)
        else { return false }
        pendingSend = send
        return true
    }

    /// ✕ and Escape save first and close once the draft is safe; when it can't be saved, ask.
    /// Esc, from the body or anywhere else in compose.
    private func escape() {
        switch ComposeEscape.action(
            showsPalette: showsPalette, showsSchedulePopover: showsSendLater || showsRemindMe || footerOptions != nil,
            schedulePopoverJustClosed: popoverCloseClock.justClosed()
        ) {
        case .closePalette: closePalette()
        case .closeSchedulePopover:
            showsSendLater = false
            showsRemindMe = false
            footerOptions = nil
        case .closeCompose: requestClose()
        }
    }

    private func notingClose(_ isOpen: Binding<Bool>) -> Binding<Bool> {
        Binding(get: { isOpen.wrappedValue }, set: { value in
            if !value { popoverCloseClock.noteClosed() }
            isOpen.wrappedValue = value
        })
    }

    private func requestClose() {
        guard !composer.isWorking else { return }
        // Esc while dictating drops the recording; the composer stays.
        if voice.isActive {
            voice.cancel()
            return
        }
        Task {
            if await composer.saveBeforeClosing() {
                close()
            } else {
                isConfirmingUnsavedClose = true
            }
        }
    }

    /// The keys compose takes before anyone else. While dictating the body stays focused, so the
    /// mailbox's own keys stay out: ↩ stops, Esc cancels, and typing goes nowhere.
    private func handleKey(_ event: NSEvent) -> Bool {
        if voice.isActive {
            // Only while compose has the keyboard: ↩ in Ask or typing in search are theirs.
            guard shortcutsActive else { return false }
            return voice.handleKey(event)
        }
        guard shortcutsActive, ComposeDiscardKey.matches(
            unshifted: ComposeDiscardKey.unshiftedKey(of: event), modifiers: event.modifierFlags
        ) else { return false }
        run(.discard)
        return true
    }

    /// ⌘⇧,: without asking. A window closes and a mailbox window offers Undo.
    private func discardDraft() {
        guard availableCommands.contains(.discard) else { return }
        if let discard {
            discard()
            return
        }
        guard MailboxWindowRegistry.shared.hasWindow else {
            confirmsDiscardWithoutUndo = true
            return
        }
        discardHere()
    }

    private func discardHere() {
        Task {
            guard let snapshot = try? await composer.discardWithUndo() else {
                if composer.statusMessage == nil { close() }
                return
            }
            close()
            MailboxWindowRegistry.shared.offerUndoOfDiscard(snapshot)
        }
    }

    // MARK: Attachments

    /// Attaches each file that fits, read off the main thread with progress under the
    /// fields; the rest are named with the reason.
    /// A photo over the size cap is first offered as a smaller version, as on the iPhone.
    private func attach(_ urls: [URL]) async {
        let existingBytes = composer.attachmentItems.reduce(0) { $0 + $1.byteCount }
        if let offer = await PhotoSizing.choice(for: urls, existingBytes: existingBytes) {
            photoSizing = PendingPhotoSizing(offer: offer)
            return
        }
        await importFiles(urls)
    }

    /// The choice made: the smaller versions, or (Cancel) only the files that fit.
    private func finishSizing(_ pending: PendingPhotoSizing, choosing option: PhotoSizing.Option?) {
        photoSizing = nil
        Task {
            await importFiles(pending.offer.urls(for: option))
            pending.offer.discard()
        }
    }

    private func importFiles(_ urls: [URL]) async {
        let failures = await composer.importAttachments(from: urls) { url, existing in
            try AttachmentImport.attachment(from: url, addingTo: existing)
        }
        if !failures.isEmpty { importFailure = failures.joined(separator: "\n") }
    }

    // MARK: Appearing

    /// The committed To and Cc chips, so the several-people check runs when one is committed
    /// or removed, not on every keystroke.
    private var committedRecipients: [String] {
        (RecipientTokenModel(text: composer.to).tokens + RecipientTokenModel(text: composer.cc).tokens).map(\.id)
    }

    private func connectVoice() {
        voice.draftToken = { [composer] in composer.draftGeneration }
        voice.keepOrphan = { transcript in
            if !MailboxWindowRegistry.shared.keepDictation(transcript) {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(transcript, forType: .string)
            }
        }
        voice.insertRaw = { [composer] in composer.insertDictation($0) }
    }

    private func appear() {
        connectVoice()
        composer.enableAutosave()
        composer.refreshSchedulingAvailability()
        aiMenu?.refresh()
        composer.recipientNameLookup = { [weak suggestions] address in
            suggestions?.knownNames(for: address) ?? []
        }
        if checks == nil {
            checks = ComposeContextCheckModel(
                ownAddresses: { [composer] in
                    Set(composer.fromAccounts.map(\.email.rawValue) + [composer.fixedFromAddress].compactMap { $0 })
                },
                haveCorresponded: { [weak suggestions] people in
                    suggestions?.haveCorresponded(together: people)
                }
            )
        }
        checks?.evaluateRecipients(to: composer.to, cc: composer.cc)
        if let aiMenu, takesAIDraftOnOpen() { Task { await aiMenu.requestDraftReply() } }
        if showsPaletteOnAppear { showsPalette = true }
        revealFieldsIfNeeded()
        // A new message starts in To; a reply in its body.
        if composer.isPreparingContext {
            isBodyFocused = true
        } else if composer.to.isEmpty {
            focus = .to
        } else {
            isBodyFocused = true
        }
    }
}

/// ⌘⇧, by its key rather than its character: Shift turns the comma into ";" or "<", depending on
/// the layout, so a SwiftUI shortcut on "," never fires.
enum ComposeDiscardKey {
    /// With ⌘ applied, as menus read keys: Ukrainian and Russian layouts give "," here for the
    /// same key that gives "б" with no modifiers, and Shift is left out.
    static func unshiftedKey(of event: NSEvent) -> String? {
        event.characters(byApplyingModifiers: [.command])
    }

    static func matches(unshifted: String?, modifiers: NSEvent.ModifierFlags) -> Bool {
        unshifted == "," && modifiers.intersection(.deviceIndependentFlagsMask) == [.command, .shift]
    }
}

/// The composer's footer, one control language and one size in a window and inline: Send (⌘↩),
/// the filled accent primary (a neutral grey pill until it can send), then Send later (⇧⌘L) and Remind me (⇧⌘H) as secondary text 16 pt
/// apart, as Superhuman's are; on the right ⋯ (Send Separately, formatting, Snippets ⌘;, the
/// signature and the quoted text) and at most four icons: ✦ AI (⌘J, with Writing Tools in its
/// menu), Attach (⇧⌘A), Dictate and Discard (⇧⌘,), set 12 pt further off. Send later and Remind
/// me open their choices over the button; pressed with no recipient they say so instead
/// (`ComposerViewModel.beginScheduling()`).
struct ComposeFooterBar: View {
    let composer: ComposerViewModel
    let aiMenu: ComposeAIMenuModel?
    /// The signature library; ⋯ chooses from it. Nil leaves the signature out (the quote stays
    /// for a reply).
    var signatures: SignaturesViewModel? = nil
    /// A window shows where the draft stands here; the inline header shows it instead.
    let showsSaveState: Bool
    @Binding var showsAIBar: Bool
    let bindsAIShortcut: Bool
    let attach: () -> Void
    let openSnippets: () -> Void
    let sendLater: () -> Void
    let remindMe: () -> Void
    /// True to open the choices; false when the route answered instead. Its closure opens them later.
    let requestScheduling: (RemindMeFeature, @escaping () -> Void) -> Bool
    /// A Send Later preset: schedules for then.
    let sendLaterAt: (Date) -> Void
    let send: () -> Void
    let sendSeparately: () -> Void
    let discard: () -> Void
    let startVoice: () -> Void
    /// Opens Writing Tools on the body; nil leaves it out of the ✦ (and the AI bar's More).
    var showWritingTools: (() -> Void)? = nil
    var writingToolsDisabled = false
    /// The formatting row above the body shows; ⋯ toggles it. Nil leaves it out.
    var showsFormatting: Binding<Bool>? = nil
    /// A window's toolbar: a 1 px divider above it separates it from the body.
    var showsTopDivider = false
    /// Send Later's or Remind Me's choices, shown over the button.
    @Binding var options: ComposeSendOptionsSheet.Picker?
    /// The time picker to open once the options have closed.
    @State private var pendingPicker: ComposeSendOptionsSheet.Picker?
    @State private var collapsesText = false
    @Environment(\.displayScale) private var displayScale
    /// In the reader's card stack, Send starts on the messages' text column.
    @Environment(\.composeTextLeading) private var textLeading

    var body: some View {
        row
            .overlay(alignment: .top) {
                if showsTopDivider {
                    // Inset to the page margins, as the fields' hairlines are.
                    Rectangle().fill(PlainpostTokens.Palette.hairline).frame(height: 1 / max(displayScale, 1))
                        .padding(.horizontal, ComposeFooterLayout.rowPadding)
                        .accessibilityHidden(true)
                }
            }
            .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { width in
                collapsesText = ComposeFooterLayout.collapsesText(width: width)
            }
    }

    /// ⋯ has something in it: Send Separately, formatting, snippets, a signature or a quote.
    private var showsMore: Bool {
        composer.canSendSeparately || showsFormatting != nil || composer.templates != nil
            || !ComposeMetaLine(composer: composer, library: signatures?.signatures).isEmpty
    }

    private var row: some View {
        HStack(spacing: ComposeFooterLayout.leadingSpacing) {
            HStack(spacing: ComposeFooterLayout.leadingSpacing) {
                ForEach(ComposeFooterLayout.leading(
                    showsSendLater: composer.offersScheduling(.sendLater), showsRemindMe: composer.offersScheduling(.followUps)
                ), id: \.self, content: item)
            }
            .fixedSize()
            if showsSaveState {
                ComposeSaveStateLabel(composer: composer).padding(.leading, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            }
            if let message = composer.reportedStatusMessage {
                ComposeStatusLine(kind: composer.statusKind, message: message, lineLimit: 2)
                    .padding(.leading, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            } else if composer.statusMessage == nil, let notice = composer.sendNotice ?? composer.schedulingNotice {
                ComposeStatusLine(kind: .neutral, message: notice, lineLimit: 2)
                    .padding(.leading, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            }
            Spacer(minLength: 8)
            HStack(spacing: ComposeFooterLayout.iconFrameSpacing) {
                ForEach(ComposeFooterLayout.trailing(
                    showsMore: showsMore, showsAI: aiMenu != nil, showsWritingTools: showWritingTools != nil
                ), id: \.self) { item in
                    self.item(item)
                        .padding(.leading, item == .discard ? ComposeFooterLayout.destructiveGap : 0)
                }
            }
            .fixedSize()
        }
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        .tint(PlainpostTokens.Palette.secondaryText)
        .padding(.leading, textLeading ?? ComposeFooterLayout.rowPadding)
        .padding(.trailing, ComposeFooterLayout.rowPadding)
        .padding(.vertical, ComposeFooterLayout.verticalPadding)
    }

    @ViewBuilder
    private func item(_ item: ComposeFooterItem) -> some View {
        switch item {
        case .send:
            Group {
                if collapsesText {
                    ComposeSendCircle(composer: composer, send: send, help: "\(composer.sendActionTitle) (⌘↩)")
                } else {
                    ComposeSendCapsule(composer: composer, send: send, help: "\(composer.sendActionTitle) (⌘↩)")
                }
            }
            // The text buttons after it carry their own padding: Send keeps the same, so every
            // gap in the group is `textGap`.
            .padding(.trailing, ComposeFooterLayout.textButtonPadding)
        case .sendLater:
            textButton(item, symbol: "calendar.badge.clock", picker: .sendLater)
        case .remindMe:
            textButton(item, symbol: composer.followUpAt == nil ? "clock" : "bell.badge", picker: .reminder)
        case .more:
            ComposeOverflowMenu(
                composer: composer, library: signatures, showsFormatting: showsFormatting,
                openSnippets: openSnippets, sendSeparately: sendSeparately
            )
        case .formatting:
            // In ⋯ on the Mac.
            EmptyView()
        case .ai:
            ComposeAIFooterButton(
                model: aiMenu, isPresented: $showsAIBar, bindsShortcut: bindsAIShortcut,
                showWritingTools: showWritingTools, writingToolsDisabled: writingToolsDisabled
            )
        case .snippets:
            // In ⋯ on the Mac.
            EmptyView()
        case .attach:
            iconButton(item, action: attach)
                .disabled(composer.attachmentImport != nil)
        case .voice:
            iconButton(item, action: startVoice)
                .disabled(composer.isWorking || composer.isDraftingAIBody || composer.body.ghost != nil)
        case .discard:
            iconButton(item, action: discard)
                .disabled(composer.isWorking || composer.heldScheduledSend != nil)
        }
    }

    private func textButton(
        _ item: ComposeFooterItem, symbol: String, picker: ComposeSendOptionsSheet.Picker
    ) -> some View {
        Button { open(picker) } label: {
            Group {
                if collapsesText {
                    // In the icons' family once its words are gone.
                    Image(systemName: symbol)
                        .font(PlainpostTokens.Typography.glyph(ComposeFooterLayout.iconSize))
                        .frame(width: ComposeFooterLayout.iconFrame, height: ComposeFooterLayout.iconFrame)
                } else {
                    Text(picker == .reminder ? composer.followUpSummary.map { "\(item.title) \($0)" } ?? item.title : item.title)
                        .font(PlainpostTokens.Typography.body.weight(.medium))
                        .padding(.horizontal, ComposeFooterLayout.textButtonPadding).frame(height: 28)
                }
            }
            .contentShape(Rectangle())
        }
        // Clearly enabled secondary text beside Send, lit or not: only Send is gated. With no
        // one to send to a press says so (`ComposerViewModel.beginScheduling()`).
        .buttonStyle(.plainpost(.quiet, size: .inline))
        .disabled(!composer.takesSchedulePress)
        .help(item.help)
        .accessibilityLabel(item.title)
        .accessibilityIdentifier(item.identifier)
        .popover(isPresented: Binding(get: { options == picker }, set: { if !$0 { optionsClosed() } }),
                 arrowEdge: .top) {
            ComposeSendOptionsSheet(
                composer: composer,
                sendLater: sendLaterAt,
                pick: { pendingPicker = $0 },
                only: options
            )
            .onExitCommand { options = nil }
        }
    }

    /// An icon of the cluster.
    private func iconButton(_ item: ComposeFooterItem, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: item.symbol ?? "questionmark")
                .font(PlainpostTokens.Typography.glyph(ComposeFooterLayout.iconSize))
                .frame(width: ComposeFooterLayout.iconFrame, height: ComposeFooterLayout.iconFrame)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plainpostIcon(.none))
        .help(item.help)
        .accessibilityLabel(item.title)
        .accessibilityIdentifier(item.identifier)
    }

    private func open(_ picker: ComposeSendOptionsSheet.Picker) {
        guard composer.beginScheduling() else { return }
        // The options follow the Node as it is now, not as it was when compose opened.
        composer.refreshSchedulingAvailability()
        // Remind me is the one Remind Me popover; Send Later keeps its options.
        if picker == .reminder {
            if requestScheduling(.followUps, remindMe) { remindMe() }
            return
        }
        if requestScheduling(.sendLater, { options = picker }) { options = picker }
    }

    private func optionsClosed() {
        options = nil
        guard let picker = pendingPicker else { return }
        pendingPicker = nil
        switch picker {
        case .sendLater: sendLater()
        case .reminder: remindMe()
        }
    }
}

/// The footer's ⋯: everything that isn't Send, scheduling, AI, Attach, Dictate or Discard
/// (`ComposeOverflowEntry`). Show Quoted Text opens the quote over the button, with its one
/// control. Left out when there's nothing to put in it.
private struct ComposeOverflowMenu: View {
    let composer: ComposerViewModel
    let library: SignaturesViewModel?
    let showsFormatting: Binding<Bool>?
    let openSnippets: () -> Void
    let sendSeparately: () -> Void

    var body: some View {
        if let library {
            ObservingLibrary(content: self, library: library)
        } else {
            Content(menu: self, signatures: nil)
        }
    }

    /// Follows the library, so a signature made in Settings shows up here at once.
    private struct ObservingLibrary: View {
        let content: ComposeOverflowMenu
        @ObservedObject var library: SignaturesViewModel

        var body: some View { Content(menu: content, signatures: library.signatures) }
    }

    private struct SignatureOption: Equatable, Identifiable {
        let id: String
        let name: String
    }

    private struct MenuState: Equatable {
        let sections: [[ComposeOverflowEntry]]
        let signatureTitle: String?
        let signatureID: String?
        let signatures: [SignatureOption]
        let isSendScheduled: Bool
    }

    private struct Content: View {
        let menu: ComposeOverflowMenu
        let signatures: [MailSignature]?
        @Environment(\.openSettings) private var openSettingsWindow
        @State private var showsQuote = false

        private var composer: ComposerViewModel { menu.composer }

        var body: some View {
            let line = ComposeMetaLine(composer: composer, library: signatures)
            let sections = ComposeOverflowEntry.sections(
                canSendSeparately: composer.canSendSeparately,
                formattingShown: menu.showsFormatting?.wrappedValue,
                showsSnippets: composer.templates != nil,
                meta: line
            )
            if !sections.isEmpty {
                let state = MenuState(
                    sections: sections,
                    signatureTitle: line.signatureTitle,
                    signatureID: composer.signatureID,
                    signatures: (signatures ?? []).map { SignatureOption(id: $0.id, name: $0.name) },
                    isSendScheduled: composer.isSendScheduled
                )
                OverflowMenuControl(
                    state: state,
                    sendSeparately: menu.sendSeparately,
                    toggleFormatting: { menu.showsFormatting?.wrappedValue.toggle() },
                    openSnippets: menu.openSnippets,
                    chooseSignature: { composer.chooseSignature($0) },
                    editSignatures: editSignatures,
                    showQuote: { showsQuote = true },
                    toggleIncludeQuote: { composer.includesQuotedHistory.toggle() }
                )
                .equatable()
                .popover(isPresented: $showsQuote, arrowEdge: .top) {
                    ComposeMetaLineView(composer: composer, library: nil, part: .quote)
                        .padding(PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
                        .frame(width: 420, alignment: .leading)
                }
            }
        }

        /// The Settings window on Signatures: the one window that moves.
        private func editSignatures() {
            SettingsSectionRequests.shared.request(.signatures)
            openSettingsWindow()
        }
    }

    /// The menu itself, equatable on its visible entries so composer keystrokes and autosaves
    /// don't rebuild an open `…` or Signatures submenu.
    private struct OverflowMenuControl: View, Equatable {
        let state: MenuState
        let sendSeparately: () -> Void
        let toggleFormatting: () -> Void
        let openSnippets: () -> Void
        let chooseSignature: @MainActor (String?) -> Void
        let editSignatures: () -> Void
        let showQuote: () -> Void
        let toggleIncludeQuote: () -> Void

        nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
            lhs.state == rhs.state
        }

        var body: some View {
            Menu {
                ForEach(Array(state.sections.enumerated()), id: \.offset) { index, section in
                    if index > 0 { Divider() }
                    ForEach(section, id: \.self) { entry($0) }
                }
            } label: {
                Image(systemName: ComposeFooterItem.more.symbol ?? "ellipsis")
                    .font(PlainpostTokens.Typography.glyph(ComposeFooterLayout.iconSize))
                    // A menu's label doesn't take the quiet button style: secondary like the
                    // other icons.
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(width: ComposeFooterLayout.iconFrame, height: ComposeFooterLayout.iconFrame)
                    .contentShape(Rectangle())
            }
            .menuStyle(.button)
            .buttonStyle(.plainpostIcon(.none))
            .menuIndicator(.hidden)
            .fixedSize()
            .help(ComposeFooterItem.more.help)
            .accessibilityLabel(ComposeFooterItem.more.title)
            .accessibilityIdentifier(ComposeFooterItem.more.identifier)
        }

        @ViewBuilder
        private func entry(_ entry: ComposeOverflowEntry) -> some View {
            switch entry {
            case .sendSeparately:
                item(entry, action: sendSeparately)
            case .formatting:
                item(entry, action: toggleFormatting)
            case .snippets:
                item(entry, action: openSnippets)
                    .disabled(state.isSendScheduled)
            case .chooseSignature:
                Menu {
                    Picker(entry.title, selection: Binding(
                        get: { state.signatureID }, set: { chooseSignature($0) }
                    )) {
                        Text("None").tag(String?.none)
                        ForEach(state.signatures) { signature in
                            Text(signature.name).tag(Optional(signature.id))
                        }
                    }
                    .pickerStyle(.inline)
                    .labelsHidden()
                    Divider()
                    Button("Edit Signatures…", action: editSignatures)
                } label: {
                    Label(state.signatureTitle ?? entry.title, systemImage: entry.symbol)
                }
                .accessibilityIdentifier(entry.identifier)
            case .addSignature:
                item(entry, action: editSignatures)
            case .signatureInMessage:
                item(entry) {}
                    .disabled(true)
            case .showQuote:
                item(entry, action: showQuote)
            case .includeQuote:
                item(entry, action: toggleIncludeQuote)
            }
        }

        private func item(_ entry: ComposeOverflowEntry, action: @escaping () -> Void) -> some View {
            Button(action: action) { Label(entry.title, systemImage: entry.symbol) }
                .accessibilityIdentifier(entry.identifier)
        }
    }
}

/// The footer's one ✦ (`ComposeAIFooterAction`): opens the AI bar straight away, whose chips
/// and More hold the rewrites and Writing Tools. With AI off it opens Writing Tools. Left out
/// when neither is there.
private struct ComposeAIFooterButton: View {
    let model: ComposeAIMenuModel?
    @Binding var isPresented: Bool
    let bindsShortcut: Bool
    let showWritingTools: (() -> Void)?
    let writingToolsDisabled: Bool

    var body: some View {
        if let model {
            Observing(model: model, isPresented: $isPresented, bindsShortcut: bindsShortcut,
                      showWritingTools: showWritingTools, writingToolsDisabled: writingToolsDisabled)
        } else if showWritingTools != nil {
            Content(model: nil, isPresented: $isPresented, bindsShortcut: false,
                    showWritingTools: showWritingTools, writingToolsDisabled: writingToolsDisabled)
        }
    }

    /// Follows the AI's status, so the button changes as AI is turned on or off.
    private struct Observing: View {
        @ObservedObject var model: ComposeAIMenuModel
        @Binding var isPresented: Bool
        let bindsShortcut: Bool
        let showWritingTools: (() -> Void)?
        let writingToolsDisabled: Bool

        var body: some View {
            Content(model: model, isPresented: $isPresented, bindsShortcut: bindsShortcut,
                    showWritingTools: showWritingTools, writingToolsDisabled: writingToolsDisabled)
        }
    }

    private struct Content: View {
        let model: ComposeAIMenuModel?
        @Binding var isPresented: Bool
        let bindsShortcut: Bool
        let showWritingTools: (() -> Void)?
        let writingToolsDisabled: Bool

        private var showsAI: Bool { model?.isVisible == true }

        var body: some View {
            if let action = ComposeAIFooterAction.resolve(showsAI: showsAI, showsWritingTools: showWritingTools != nil) {
                Button {
                    switch action {
                    case .openBar: isPresented.toggle()
                    case .writingTools: showWritingTools?()
                    }
                } label: {
                    Image(systemName: ComposeFooterItem.ai.symbol ?? "sparkles")
                        .font(PlainpostTokens.Typography.glyph(ComposeFooterLayout.iconSize))
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .frame(width: ComposeFooterLayout.iconFrame, height: ComposeFooterLayout.iconFrame)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plainpostIcon(.none))
                .disabled(action == .writingTools && writingToolsDisabled)
                .help(action == .openBar ? ComposeFooterItem.ai.help : "Writing Tools (Apple Intelligence)")
                .accessibilityLabel(ComposeFooterItem.ai.title)
                .accessibilityIdentifier(ComposeFooterItem.ai.identifier)
                .popover(isPresented: $isPresented, arrowEdge: .bottom) {
                    if let model {
                        ComposeAIBar(
                            model: model,
                            writingTools: showWritingTools.map {
                                ComposeAIBarWritingTools(open: $0, isDisabled: writingToolsDisabled)
                            }
                        )
                        .frame(width: 400)
                        .padding(.vertical, PlainpostTokens.Spacing.xs)
                    }
                }
                .onChange(of: isPresented) { _, presented in
                    if !presented { model?.discardGhost() }
                }
                .background {
                    // ⌘J opens the bar as the click does, only while this reply has the keyboard.
                    if bindsShortcut, showsAI {
                        Button("AI") { isPresented.toggle() }
                            .keyboardShortcut("j", modifiers: [.command])
                            .opacity(0)
                            .frame(width: 0, height: 0)
                            .accessibilityHidden(true)
                    }
                }
            }
        }
    }
}

/// A compose window's Needs Plainpost Sync sheet; an inline reply uses the mail window's.
private struct ComposeWindowNeedsSyncSheet: ViewModifier {
    let model: NeedsPlainpostSyncModel?
    let host: UUID

    func body(content: Content) -> some View {
        if let model {
            content.modifier(NeedsPlainpostSyncPresenting(model: model, host: host))
        } else {
            content
        }
    }
}

/// ⌘K reaches the focused composer's palette: the app's Command Center command asks here
/// first, so ⌘K means compose's commands while compose has focus, and Command Center otherwise.
@MainActor
public enum ComposeCommandRouting {
    private static var focused: (id: UUID, toggle: () -> Void)? {
        didSet { NotificationCenter.default.post(name: focusDidChange, object: nil) }
    }

    /// Posted when a composer gains or loses the keyboard; the hint strip follows it.
    static let focusDidChange = Notification.Name("Plainpost.composeFocusDidChange")

    /// Whether a composer has the keyboard now.
    static var isComposeFocused: Bool { focused != nil }

    static func register(_ id: UUID, toggle: @escaping () -> Void) {
        focused = (id, toggle)
    }

    static func unregister(_ id: UUID) {
        if focused?.id == id { focused = nil }
    }

    /// Toggles the focused composer's palette; false when no composer has focus.
    public static func togglePaletteIfComposeFocused() -> Bool {
        guard let focused else { return false }
        focused.toggle()
        return true
    }
}
#endif
