#if os(iOS)
import PhotosUI
import PlainpostCore
import SwiftUI
import UniformTypeIdentifiers

/// The iPhone composer for new mail, Reply, Reply All, Forward and AI replies, after
/// Superhuman, in one of two layouts sharing everything else:
/// - `.sheet`: the full page. A round ✕ (long-press for Discard Draft), the title with where
///   the draft stands under it, and ↙ back to the card it was expanded from. Recipients read
///   as text; cc bcc shows at the end of the To row while To is edited; From has a row of its
///   own when there's more than one account.
/// - `.card`: a reply docked under its conversation, over the keyboard: ↩ ▾ (Reply, Reply
///   All, Forward), "To: …", ✕ and ↗ for the full page, then the message.
/// The full page ends in the signature that goes out (the card keeps it out of the way: it goes
/// out all the same, and ↗ is where to change it), then both end in one row: + (Remind Me, Send
/// Later, snippets, formatting, attachments), ✦ AI, the mic, and Send at the right. While dictating the
/// row becomes the recording bar, Send turning into Stop. The draft saves itself as it's written and when compose closes, so closing never
/// asks.
struct MobileComposeSheet: View {
    @Bindable var composer: ComposerViewModel
    let suggestions: RecipientSuggestionProvider
    /// A Sync Node runtime's account, shown when the user has more than one account. A Direct
    /// composer offers its own From choice instead (`composer.fromAccounts`).
    let fromAddress: String?
    /// The AI writing menu for this composer (Draft reply for a reply, then the rewrites).
    let aiMenu: ComposeAIMenuModel
    /// True once when the sheet opened from the Reply menu's Draft with AI: Draft reply starts at once.
    var takesAIDraftOnOpen: () -> Bool = { false }
    /// Why this account can't send (it is read-only), shown above the fields; nil when it can.
    /// Send stays disabled while it is set.
    let readOnlyReason: String?
    /// The host's status lines (a held switch, a released failed send, a notification waiting
    /// for this draft). The sheet covers the screens that show them, so it shows them too.
    let banner: AnyView?
    let close: () -> Void
    /// Discard Draft: deleted without asking, compose closes and the list offers Undo.
    var discard: () -> Void = {}
    /// Words said for a draft that's gone (compose closed while recording): kept for a toast to copy.
    var keepDictation: (String) -> Void = { _ in }
    var layout: Layout = .sheet
    /// A reply's ↩ ▾ (Reply, Reply All, Forward), and the card's ↗.
    var card: CardControls? = nil
    /// True once when the sheet was expanded from the card's "To:": it opens on To.
    var opensOnRecipients: () -> Bool = { false }

    enum Layout { case sheet, card }

    struct CardControls {
        /// ↩ ▾, the Mac's inline reply's too (`ComposeCoordinator.replyModeControls`).
        var replyModes: ReplyModeControls
        /// ↗, or a tap on "To:" (`onRecipients`).
        var expand: (_ onRecipients: Bool) -> Void
    }
    @Environment(\.scenePhase) private var scenePhase
    @State private var editor = ComposeEditorController()
    @State private var showsCcBcc = false
    @FocusState private var focus: ComposeField?
    @State private var isBodyFocused = false
    /// ✦ in the bottom row shows the AI bar above it.
    @State private var showsAIBar = false
    @State private var isImporting = false
    @State private var isPickingPhotos = false
    @State private var pickedPhotos: [PhotosPickerItem] = []
    @State private var isPreparingPhotos = false
    @State private var isTakingPhoto = false
    @State private var photoSizing: PendingPhotoSizing?
    @State private var importFailure: String?
    /// The + menu's Send Later or Remind Me: the options sheet, showing just that.
    @State private var sendOptions: SendOptionsRequest?
    /// ✕ found the draft can't be saved: Discard or keep editing.
    @State private var isConfirmingUnsavedClose = false
    /// The time picker to open once the send options have closed.
    @State private var pendingPicker: ComposeSendOptionsSheet.Picker?
    @State private var showsSendLater = false
    @State private var showsRemindMe = false
    /// The several-people and missing-attachment checks; made on appear, from this sheet's
    /// composer and suggestions.
    @State private var checks: ComposeContextCheckModel?
    /// The send waiting on the missing-attachment prompt, while it shows.
    @State private var pendingSend: PendingSend?
    /// ⌘K with a hardware keyboard: compose's command palette.
    @State private var showsPalette = false
    /// ⇧⌘F: the From choice, when there's more than one account.
    @State private var choosesFrom = false
    /// The opening focus (To, or the body) has been given.
    @State private var hasFocusedOnOpen = false
    /// Where the page's bottom row (and the AI bar or snippets over it) begins, in global
    /// coordinates: the editor ends there.
    @State private var bottomBarsTop: CGFloat?
    @StateObject private var voice = VoiceDraftModel(makeTranscriber: ComposeVoice.makeTranscriber)

    private enum PendingSend { case send, separately, sendAndDone }

    /// Cc and Bcc show once asked for, or once either holds someone.
    private var isShowingCcBcc: Bool { showsCcBcc || !composer.cc.isEmpty || !composer.bcc.isEmpty }

    var body: some View {
        Group {
            switch layout {
            case .sheet: sheetLayout
            case .card: cardLayout
            }
        }
        .tint(PlainpostTokens.Palette.accent)
        .overlay(alignment: .top) {
            if showsPalette {
                ComposeCommandPalette(available: availableCommands, run: run, close: { showsPalette = false })
                    .padding(.top, PlainpostTokens.Spacing.s)
                    .padding(.horizontal, PlainpostTokens.Spacing.m)
            }
        }
        .background {
            ComposeKeyboardShortcuts(
                available: availableCommands, canSend: true, run: run,
                send: sendOrSave, togglePalette: { showsPalette.toggle() }, escape: escape
            )
        }
        .sheet(isPresented: $choosesFrom) {
            ComposeFromChooser(composer: composer) { choosesFrom = false }
                .presentationDetents([.medium])
        }
        .fileImporter(isPresented: $isImporting, allowedContentTypes: [.item], allowsMultipleSelection: true) { result in
            switch result {
            case let .success(urls): attach(urls, staged: [])
            case .failure: importFailure = "Plainpost couldn't open the file picker."
            }
        }
        .photosPicker(
            isPresented: $isPickingPhotos,
            selection: $pickedPhotos,
            maxSelectionCount: DraftAttachmentContract.maximumCount,
            matching: .any(of: [.images, .videos]),
            preferredItemEncoding: .compatible
        )
        .onChange(of: pickedPhotos) { _, items in
            guard !items.isEmpty else { return }
            pickedPhotos = []
            attachPhotos(items)
        }
        .fullScreenCover(isPresented: $isTakingPhoto) {
            MobileCameraPicker { image in attachCameraPhoto(image) }
                .ignoresSafeArea()
        }
        .photoSizingAlert($photoSizing, choose: finishSizing)
        .alert("Attachment", isPresented: Binding(get: { importFailure != nil }, set: { if !$0 { importFailure = nil } })) {
            Button("OK") { importFailure = nil }
        } message: {
            Text(importFailure ?? "")
        }
        // By item, so the sheet is built with the section it was opened for.
        .sheet(item: $sendOptions, onDismiss: openPendingPicker) { request in
            ComposeSendOptionsSheet(
                composer: composer,
                sendLater: { date in
                    Task { if await composer.sendLater(at: date) { close() } }
                },
                pick: { pendingPicker = $0 },
                only: request.only
            )
        }
        .modifier(ComposeNeedsSyncPresenting(model: layout == .sheet ? composer.schedulingRouter?.needsSync : nil))
        .composerSchedulePickers(composer: composer, showsSendLater: $showsSendLater, showsRemindMe: $showsRemindMe, onScheduled: {})
        .modifier(MobileComposeSheetPresentation(
            isSheet: layout == .sheet,
            // Swiping down saves on the way out, unless a send is under way or the save can't
            // happen: then ✕ is the way out, and it asks.
            blocksSwipeDown: composer.isWorking || composer.closeNeedsConfirmation
                || (composer.sendBlockedReason != nil && composer.hasUnsavedChanges)
        ))
        .alert("This draft couldn't be saved", isPresented: $isConfirmingUnsavedClose) {
            Button("Try Again") { requestClose() }
            Button("Discard Changes", role: .destructive, action: close)
            Button("Keep Editing", role: .cancel) {}
        } message: {
            Text("Closing now loses what you wrote.")
        }
        .onChange(of: composer.isSendScheduled) { _, scheduled in
            if scheduled { close() }
        }
        .onChange(of: voice.notice) { _, notice in
            if let notice { composer.statusMessage = notice }
        }
        // Going to another field closes the snippet panel, as typing in the body does.
        .onChange(of: focus) { _, field in
            if field != nil, editor.snippet != nil { editor.closeSnippetPicker() }
        }
        .onChange(of: committedRecipients) { _, _ in evaluateRecipients() }
        .onChange(of: composer.attachmentItems.isEmpty) { _, isEmpty in
            if !isEmpty, pendingSend != nil { pendingSend = nil }
        }
        .onReceive(suggestions.$hasLoadedHistory) { loaded in
            if loaded { checks?.historyDidLoad() }
        }
        // A reply all opens with its recipients in place: the groups they've written in
        // together are needed before any field is focused.
        .task { await suggestions.loadHistoryIfNeeded() }
        #if DEBUG
        .task { attachUITestFixtureIfAsked() }
        #endif
        .onChange(of: readOnlyReason, initial: true) { _, reason in
            composer.sendBlockedReason = reason
        }
        .onChange(of: scenePhase) { _, phase in
            switch phase {
            // The Node may have gone to fallback, or come back, while the app was away.
            case .active: composer.refreshSchedulingAvailability()
            // Leaving the app saves at once rather than after the pause, under a background-task
            // assertion so a Node save can finish.
            case .background:
                MailSessionBackgroundCommit().perform(MailSessionBackgroundCommit.draftSaveTaskName) { [composer] in
                    await composer.autosaveNow()
                }
            default: break
            }
        }
        .onAppear {
            connectVoice()
            composer.enableAutosave()
            composer.refreshSchedulingAvailability()
            aiMenu.refresh()
            aiMenu.textSelection = editor
            editor.snippetTemplates = { [weak composer] in composer?.templates?.templates ?? [] }
            if takesAIDraftOnOpen() { Task { await aiMenu.requestDraftReply() } }
            composer.recipientNameLookup = { [weak suggestions] address in
                suggestions?.knownNames(for: address) ?? []
            }
            if checks == nil {
                checks = ComposeContextCheckModel(
                    ownAddresses: { [composer, fromAddress] in
                        Set(composer.fromAccounts.map(\.email.rawValue)
                            + [composer.fixedFromAddress, fromAddress].compactMap { $0 })
                    },
                    haveCorresponded: { [weak suggestions] people in
                        suggestions?.haveCorresponded(together: people)
                    }
                )
            }
            evaluateRecipients()
            focusOnOpen()
        }
        .onDisappear {
            voice.composerWentAway()
            aiMenu.stop()
        }
    }

    /// Dictation goes into this composer's draft as said. Words whose draft is gone are kept
    /// for the list's toast, which offers Copy.
    private func connectVoice() {
        voice.draftToken = { [composer] in composer.draftGeneration }
        voice.keepOrphan = keepDictation
        voice.insertRaw = { [composer] in composer.insertDictation($0) }
    }

    /// A new message, or a forward with nobody to send to yet, opens on To so the keyboard
    /// comes up there, as in Superhuman; a reply, or a draft that already has recipients,
    /// opens in the body. Once per sheet, once it has come up (a sheet still sliding in
    /// doesn't take focus), and not if the person already chose a field.
    private func focusOnOpen() {
        guard !hasFocusedOnOpen else { return }
        hasFocusedOnOpen = true
        // The card has no To field: a forward's recipients are added on the page ("To: add someone").
        let opensOnTo = layout == .sheet
            && (opensOnRecipients() || composer.to.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        Task { @MainActor in
            try? await Task.sleep(for: .milliseconds(350))
            guard focus == nil, !isBodyFocused else { return }
            if opensOnTo {
                focus = .to
            } else {
                isBodyFocused = true
            }
        }
    }

    /// ✕ closes, saving the draft; a long-press offers Discard Draft, with Undo after. Isolated
    /// behind `Equatable` so keystrokes and autosaves landing while it's open don't rebuild the
    /// glass menu under the finger. A draft saved where this device can't delete it says so when it's tried.
    private var closeButton: some View {
        MobileComposeCloseButton(requestClose: requestClose, discard: discard)
            .equatable()
    }

    /// Who it's from, and ✕, as in Superhuman: no title, the page says what it is.
    private var header: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            MobileComposeFromRow(
                accounts: composer.fromAccounts.map {
                    MobileComposeFromOption(id: $0.id, email: $0.email.rawValue)
                },
                selectedAccountID: composer.fromAccountID,
                fixedFromAddress: composer.fixedFromAddress,
                fromAddress: fromAddress,
                selectAccount: { composer.selectFromAccount($0) }
            )
            .equatable()
            Spacer(minLength: 0)
            closeButton
        }
        .padding(.leading, PlainpostTokens.Metrics.pageMargin)
        .padding(.trailing, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .padding(.vertical, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
    }


    /// A reply goes back with its subject, so only a new message and a forward show Subject.
    private var showsSubject: Bool {
        if case .reply = composer.presentationMode { return false }
        return true
    }

    private var fields: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let readOnlyReason {
                Label(readOnlyReason, systemImage: "lock")
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(maxWidth: .infinity, minHeight: 36, alignment: .leading)
                    .padding(.horizontal, PlainpostTokens.Metrics.pageMargin)
                    .accessibilityIdentifier("compose.read-only")
            }
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.xs) {
                if let card {
                    ReplyModeMenu(controls: card.replyModes)
                        .padding(.leading, PlainpostTokens.Metrics.pageMargin)
                }
                recipientField(.to, text: $composer.to, field: .to, showsLabel: card == nil) {
                    // ⌄ only while To is edited, as "cc bcc" was. Shown all the time (here or
                    // beside the field), it broke typing after a name — the next letter became a
                    // name of its own — and the long-press Paste menu (found by UI tests,
                    // 2026-10-25; the cause wasn't pinned down).
                    if focus == .to {
                    Button {
                        showsCcBcc.toggle()
                        if showsCcBcc { focus = .cc }
                    } label: {
                        Image(systemName: isShowingCcBcc ? "chevron.up" : "chevron.down")
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .medium))
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .frame(width: 36, height: 30)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .disabled(!composer.cc.isEmpty || !composer.bcc.isEmpty)
                    .accessibilityLabel(isShowingCcBcc ? "Hide Cc and Bcc" : "Show Cc and Bcc")
                    .accessibilityIdentifier("compose.show-cc-bcc")
                    }
                }
            }
            .padding(.vertical, PlainpostTokens.Spacing.s)
            MobileComposeHairline()
            if isShowingCcBcc {
                recipientField(.cc, text: $composer.cc, field: .cc) { EmptyView() }
                    .padding(.vertical, PlainpostTokens.Spacing.s)
                MobileComposeHairline()
                recipientField(.bcc, text: $composer.bcc, field: .bcc) { EmptyView() }
                    .padding(.vertical, PlainpostTokens.Spacing.s)
                MobileComposeHairline()
            }
            if showsSubject {
                TextField("Subject", text: $composer.subject)
                    .font(PlainpostTokens.Typography.body.weight(.medium))
                    .focused($focus, equals: .subject)
                    .submitLabel(.next)
                    .onSubmit { advance(from: .subject) }
                    .accessibilityLabel("Subject")
                    .padding(.horizontal, PlainpostTokens.Metrics.pageMargin)
                    .padding(.top, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
                    .frame(minHeight: 48)
            }
            ComposeStatusRows(composer: composer, aiMenu: aiMenu, offersAIUndo: false, showsQuoteToggle: true,
                              isPreparingPhotos: isPreparingPhotos, reportsStatus: true)
        }
        .disabled(composer.isWorking)
    }

    /// The full page: From and ✕, To, Subject for a new message, then the body filling what
    /// they leave, so a tap anywhere below them writes; + · ✦ and Send float over the bottom.
    private var sheetLayout: some View {
        ComposerScrollingContent(minimumEditorHeight: 120, bottomEdge: bottomBarsTop) {
            fields
        } editor: {
            bodyEditor(placeholder: ComposePlaceholder.text(mode: composer.presentationMode))
        }
        .safeAreaInset(edge: .top, spacing: 0) {
            VStack(spacing: 0) {
                header
                MobileComposeHairline()
                banner
                contextBanners
            }
            .background(PlainpostTokens.Palette.canvas)
        }
        // A UITextView doesn't get SwiftUI's keyboard toolbar, so the row rides the keyboard
        // here, floating over the page.
        .safeAreaInset(edge: .bottom, spacing: 0) {
            bottomBars(grouped: true)
                .onGeometryChange(for: CGFloat.self) { $0.frame(in: .global).minY } action: { bottomBarsTop = $0 }
                // The body runs on under the row when the fields and a banner leave it less than
                // its least height, or while it scrolls; the page's canvas, fading in at the top,
                // keeps its words from showing through the signature line and around the glass.
                .background(alignment: .top) { MobileComposeBottomBackdrop() }
        }
        .background(PlainpostTokens.Palette.canvas)
    }

    /// The card under a conversation: ↩ ▾, "To: …" and ↗, the message growing as it's
    /// written, then the bottom row, on glass.
    private var cardLayout: some View {
        VStack(alignment: .leading, spacing: 0) {
            contextBanners
            cardHeader
            ComposeStatusRows(composer: composer, aiMenu: aiMenu, offersAIUndo: false,
                              isPreparingPhotos: isPreparingPhotos, reportsStatus: true)
            bodyEditor(placeholder: ComposePlaceholder.text(mode: composer.presentationMode), growth: 30...220)
            bottomBars(grouped: false)
        }
        .padding(.top, PlainpostTokens.Spacing.xs)
        .padding(.bottom, PlainpostTokens.Spacing.s)
        .disabled(composer.isWorking)
        .glassEffect(.regular, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.sheet, style: .continuous))
        .padding(.horizontal, PlainpostTokens.Spacing.s)
        .padding(.bottom, PlainpostTokens.Spacing.xs)
    }

    private func bodyEditor(placeholder: String, growth: ClosedRange<CGFloat>? = nil) -> some View {
        MobileComposeBodyEditor(composer: composer, editor: editor, isFocused: $isBodyFocused, escape: escape,
                                placeholder: placeholder, growth: growth)
            // A confirmationDialog nested inside this sheet renders as a compact popover
            // that drops the .cancel-role button entirely, regardless of
            // presentationCompactAdaptation (confirmed empirically: F-Task23b). .alert
            // never adapts to that popover form, so Cancel always stays visible.
            .composeAIAlerts(aiMenu)
    }

    /// ↩ ▾, who it goes to (a tap opens the page on To), ✕ (saving it as a draft) and ↗.
    private var cardHeader: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            if let card { ReplyModeMenu(controls: card.replyModes) }
            Button { card?.expand(true) } label: {
                MobileComposeRecipientSummary(composer: composer, suggestions: suggestions)
                    .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("compose.card.recipients")
            Button(action: requestClose) {
                Image(systemName: "xmark")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .medium))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(width: 40, height: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Close")
            .accessibilityIdentifier("compose.close")
            Button { card?.expand(false) } label: {
                Image(systemName: "arrow.up.left.and.arrow.down.right")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.l))
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .frame(width: 40, height: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Expand")
            .accessibilityIdentifier("compose.expand")
        }
        .padding(.leading, 18)
        .padding(.trailing, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
    }

    /// The snippet panel and the AI bar when open, then + · ✦ · Send; the sheet groups + and
    /// ✦ on a glass capsule.
    private func bottomBars(grouped: Bool) -> some View {
        MobileComposeBottomBars(
            grouped: grouped,
            composer: composer,
            aiMenu: aiMenu,
            editor: editor,
            showsAIBar: $showsAIBar,
            voice: voice,
            actions: ComposeActionsMenu.Actions(
                remindMe: { openIfRouted(.followUps, only: .reminder) },
                sendLater: { openIfRouted(.sendLater, only: .sendLater) },
                sendSeparately: { run(.sendSeparately) },
                sendAndDone: { run(.sendAndDone) },
                toggleSnippets: {
                    isBodyFocused = true
                    editor.toggleSnippetPicker()
                },
                format: { editor.apply($0) },
                attachFile: { isImporting = true },
                pickPhotos: { isPickingPhotos = true },
                takePhoto: MobileCameraPicker.isAvailable ? { isTakingPhoto = true } : nil,
                isAttachDisabled: composer.attachmentImport != nil || isPreparingPhotos
            ),
            send: sendOrSave
        )
    }

    private func recipientField<Accessory: View>(
        _ kind: RecipientFieldKind,
        text: Binding<String>,
        field: ComposeField,
        showsLabel: Bool = true,
        @ViewBuilder accessory: @escaping () -> Accessory
    ) -> some View {
        RecipientTokenField(
            kind: kind,
            text: text,
            suggestions: suggestions,
            focus: $focus,
            field: field,
            onReturn: { advance(from: field) },
            moveTargets: RecipientFieldKind.allCases.filter { $0 != kind },
            move: { token, target in move(token, from: kind, to: target) },
            showsLabel: showsLabel,
            accessory: accessory
        )
        .padding(.leading, showsLabel ? PlainpostTokens.Metrics.pageMargin : 0)
        .padding(.trailing, PlainpostTokens.Metrics.pageMargin - 8)
    }

    /// A name's Move to: out of one field's text and into another's, keeping its name.
    private func move(_ token: RecipientToken, from source: RecipientFieldKind, to destination: RecipientFieldKind) {
        let moved = RecipientTokenModel.move(token.id, from: text(of: source), to: text(of: destination))
        setText(moved.source, of: source)
        setText(moved.destination, of: destination)
        if destination != .to { showsCcBcc = true }
    }

    private func text(of kind: RecipientFieldKind) -> String {
        switch kind {
        case .to: composer.to
        case .cc: composer.cc
        case .bcc: composer.bcc
        }
    }

    private func setText(_ text: String, of kind: RecipientFieldKind) {
        switch kind {
        case .to: composer.to = text
        case .cc: composer.cc = text
        case .bcc: composer.bcc = text
        }
    }

    /// Return moves To → Cc → Bcc (when shown) → Subject → the body.
    private func advance(from field: ComposeField) {
        var next = field.next(showsCcBcc: isShowingCcBcc)
        if next == .subject, !showsSubject { next = .body }
        if next == .body {
            focus = nil
            isBodyFocused = true
        } else {
            focus = next
        }
    }

    // MARK: Hardware keyboard

    /// What ⌘K's palette and the keyboard shortcuts offer now.
    private var availableCommands: [ComposeCommand] {
        ComposeCommand.availableOnIOS(composer: composer, aiVisible: aiMenu.isVisible,
                                      canChangeFrom: composer.fromAccounts.count > 1)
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
            showsCcBcc = true
            focus = .cc
        case .addBcc:
            showsCcBcc = true
            focus = .bcc
        case .changeFrom: choosesFrom = true
        case .attach: isImporting = true
        case .ai: showsAIBar = true
        case .sendSeparately:
            guard composer.canSendSeparately, !asksAboutMissingAttachment(before: .separately) else { return }
            perform(.separately)
        case .sendAndDone:
            // Send, and the core marks the conversation Done once it went out (its list follows the change).
            guard composer.offersSendAndDone, !voice.isActive, composer.beginSend(),
                  !asksAboutMissingAttachment(before: .sendAndDone) else { return }
            perform(.sendAndDone)
        case .popOut, .discard: break
        }
    }

    /// Esc: closes the palette when it shows, else the sheet, saving as ✕ does.
    private func escape() {
        if showsPalette {
            showsPalette = false
        } else {
            requestClose()
        }
    }

    /// ✕ saves first and closes once the draft is safe; when it can't be saved, it asks.
    /// Swipe-down closes straight away and the coordinator's close saves the draft.
    private func requestClose() {
        guard !composer.isWorking else { return }
        Task {
            if await composer.saveBeforeClosing() {
                close()
            } else {
                isConfirmingUnsavedClose = true
            }
        }
    }

    /// Send (its Undo window closes the sheet), or Save an in-place edit of a scheduled message.
    /// A message that mentions an attachment and has none asks first.
    private func sendOrSave() {
        showsPalette = false
        // Send is always lit: a press that can't send says why on the status line (`beginSend()`).
        guard !voice.isActive, composer.beginSend(), !asksAboutMissingAttachment(before: .send) else { return }
        perform(.send)
    }

    private func perform(_ send: PendingSend) {
        pendingSend = nil
        switch send {
        case .send: Task { if await composer.performSendAction() { close() } }
        case .separately: Task { if await composer.sendSeparately() { close() } }
        case .sendAndDone: Task { if await composer.performSendAndDone(originWindowID: nil) { close() } }
        }
    }

    /// Shows the missing-attachment prompt and holds `send` behind it, when the body mentions
    /// an attachment and none is attached. Saving an in-place edit of a scheduled message
    /// doesn't ask: it was asked when first sent.
    private func asksAboutMissingAttachment(before send: PendingSend) -> Bool {
        guard composer.heldScheduledSend == nil, let checks,
              checks.needsAttachmentPrompt(bodyMarkdown: composer.bodyMarkdown,
                                           attachmentCount: composer.attachmentItems.count)
        else { return false }
        pendingSend = send
        return true
    }

    /// The committed To and Cc chips (not the address being typed), so the several-people
    /// check runs when a chip is committed or removed rather than on every keystroke.
    private var committedRecipients: [String] {
        (RecipientTokenModel(text: composer.to).tokens + RecipientTokenModel(text: composer.cc).tokens).map(\.id)
    }

    private func evaluateRecipients() {
        checks?.evaluateRecipients(to: composer.to, cc: composer.cc)
    }

    /// Above the fields, pinned so they stay in sight while the body scrolls: the several-people
    /// banner, and the missing-attachment prompt once Send was pressed.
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
                    guard composer.canSendSeparately,
                          !asksAboutMissingAttachment(before: .separately) else { return }
                    perform(.separately)
                },
                canSendSeparately: composer.canSendSeparately,
                moveToBcc: {
                    composer.moveRecipientsToBcc()
                    showsCcBcc = true
                },
                keep: { checks?.keep() }
            )
        }
    }

    /// A Direct account answers with Needs Plainpost Sync; Turn on then resumes the picker.
    private func openIfRouted(_ feature: RemindMeFeature, only: ComposeSendOptionsSheet.Picker) {
        if composer.requestScheduling(feature, resume: { openSendOptions(only: only) }) {
            openSendOptions(only: only)
        }
    }

    private func openSendOptions(only: ComposeSendOptionsSheet.Picker? = nil) {
        // The options follow the Node as it is now, not as it was when compose opened.
        composer.refreshSchedulingAvailability()
        sendOptions = SendOptionsRequest(only: only)
    }

    private func openPendingPicker() {
        switch pendingPicker {
        case .sendLater: showsSendLater = true
        case .reminder: showsRemindMe = true
        case nil: break
        }
        pendingPicker = nil
    }

    /// Copies each picked photo or video out of the library, then attaches them like files.
    private func attachPhotos(_ items: [PhotosPickerItem]) {
        isPreparingPhotos = true
        Task {
            var urls: [URL] = []
            var unreadable = 0
            for item in items {
                if let file = try? await item.loadTransferable(type: PickedMediaFile.self) {
                    urls.append(file.url)
                } else {
                    unreadable += 1
                }
            }
            let note = unreadable == 1
                ? "Plainpost couldn't read one of the photos."
                : "Plainpost couldn't read \(unreadable) of the photos."
            attach(urls, staged: urls, notes: unreadable > 0 ? [note] : [])
        }
    }

    private func attachCameraPhoto(_ image: UIImage) {
        guard let url = try? MobileAttachmentStaging.photo(image) else {
            importFailure = "Plainpost couldn't save that photo."
            return
        }
        attach([url], staged: [url])
    }

    /// Attaches each picked file that fits, read off the main thread with progress below the
    /// fields; the rest are named with the reason. A photo over the size cap is first offered
    /// as a smaller version. `staged` are temporary copies, removed once read; `notes` are
    /// reported with the import's own failures.
    #if DEBUG
    /// UI tests can't drive the file picker: `PLAINPOST_UI_TEST_COMPOSE_ATTACHMENT` names a small
    /// PDF that compose attaches as it opens, through the picker's own import.
    private func attachUITestFixtureIfAsked() {
        guard let name = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_COMPOSE_ATTACHMENT"], !name.isEmpty,
              composer.attachmentItems.isEmpty else { return }
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(name)
        guard (try? Data("%PDF-1.4\n% Plainpost UI test fixture\n%%EOF\n".utf8).write(to: url)) != nil else { return }
        attach([url], staged: [])
    }
    #endif

    private func attach(_ urls: [URL], staged: [URL], notes: [String] = []) {
        guard !urls.isEmpty else {
            isPreparingPhotos = false
            if !notes.isEmpty { importFailure = notes.joined(separator: "\n") }
            return
        }
        isPreparingPhotos = true
        let existingBytes = composer.attachmentItems.reduce(0) { $0 + $1.byteCount }
        Task {
            let offer = await PhotoSizing.choice(for: urls, existingBytes: existingBytes)
            isPreparingPhotos = false
            if let offer {
                photoSizing = PendingPhotoSizing(offer: offer, staged: staged, notes: notes)
                return
            }
            await importAndReport(urls, staged: staged, notes: notes)
        }
    }

    private func finishSizing(_ pending: PendingPhotoSizing, choosing option: PhotoSizing.Option?) {
        photoSizing = nil
        Task {
            await importAndReport(pending.offer.urls(for: option), staged: pending.staged, notes: pending.notes)
            pending.offer.discard()
        }
    }

    private func importAndReport(_ urls: [URL], staged: [URL], notes: [String]) async {
        let failures = notes + (await importFiles(urls))
        MobileAttachmentStaging.remove(staged)
        if !failures.isEmpty { importFailure = failures.joined(separator: "\n") }
    }

    private func importFiles(_ urls: [URL]) async -> [String] {
        await composer.importAttachments(from: urls) { url, existing in
            try AttachmentImport.attachment(from: url, addingTo: existing)
        }
    }
}

/// The body editor, on its own so typing redraws only it: nothing else in compose reads the
/// body. In the card it grows with the text (`growth`), which is why it reads the body there.
/// While AI writes, or its text waits for Keep or Undo, the editor holds still but keeps the
/// keyboard, so the AI bar stays where it is.
private struct MobileComposeBodyEditor: View {
    let composer: ComposerViewModel
    let editor: ComposeEditorController
    let isFocused: Binding<Bool>
    /// Esc with a hardware keyboard, once the snippet picker is closed.
    let escape: () -> Void
    let placeholder: String
    let growth: ClosedRange<CGFloat>?

    var body: some View {
        ComposeTextView(
            composer: composer,
            controller: editor,
            placeholder: placeholder,
            onCancel: escape,
            isFocused: isFocused,
            horizontalInset: PlainpostTokens.Metrics.pageMargin - 4,
            growth: growth,
            measuredText: growth == nil ? nil : composer.bodyMarkdown
        )
        .disabled(composer.isWorking)
    }
}

/// The page under the bottom row: its canvas, fading in over the body above the row.
private struct MobileComposeBottomBackdrop: View {
    private static let fade: CGFloat = PlainpostTokens.Spacing.l

    var body: some View {
        let canvas = PlainpostTokens.Palette.canvas
        VStack(spacing: 0) {
            LinearGradient(colors: [canvas.opacity(0), canvas], startPoint: .top, endPoint: .bottom)
                .frame(height: Self.fade)
            canvas
        }
        .padding(.top, -Self.fade)
        .ignoresSafeArea(edges: .bottom)
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }
}

/// What sits under the message: the snippet panel (for a ";" word or + ▸ Add Snippet), the
/// ✦ AI bar, then + · ✦ · Send. On its own, so a picker filtering as you type redraws only it.
/// Dictating, + ✦ and the mic give way to the recording bar in the same place while Send turns
/// into Stop, one spring moving it all, so the row keeps its height and Send its spot.
private struct MobileComposeBottomBars: View {
    /// + and ✦ on a glass capsule of their own (the sheet); bare inside the card's glass.
    let grouped: Bool
    let composer: ComposerViewModel
    @ObservedObject var aiMenu: ComposeAIMenuModel
    let editor: ComposeEditorController
    @Binding var showsAIBar: Bool
    @ObservedObject var voice: VoiceDraftModel
    let actions: ComposeActionsMenu.Actions
    let send: () -> Void
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var showsAI: Bool { aiMenu.isVisible && (showsAIBar || aiMenu.ghost != nil) }

    private var motion: Animation {
        reduceMotion ? .easeInOut(duration: 0.2) : .spring(duration: 0.42, bounce: 0.14)
    }

    /// Which of dictation's steps shows; its progress and levels move without the spring.
    private var voiceStep: Int {
        switch voice.state {
        case .idle: 0
        case .preparing: 1
        case .recording: 2
        case .writing: 3
        case .failed: 4
        }
    }

    private var isVoiceFailed: Bool {
        if case .failed = voice.state { return true }
        return false
    }

    var body: some View {
        VStack(spacing: 0) {
            if editor.snippet != nil, let templates = composer.templates {
                ComposeSnippetPicker(controller: editor, templates: templates, maxHeight: 200)
                    .plainpostSurface(.inset, radius: PlainpostTokens.Radius.sheet)
                    .padding(.horizontal, PlainpostTokens.Spacing.m)
                    .padding(.top, PlainpostTokens.Spacing.xs)
                    .padding(.bottom, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            }
            if showsAI {
                ComposeAIBar(model: aiMenu, close: {
                    aiMenu.discardGhost()
                    showsAIBar = false
                })
                .transition(.blurReplace(.upUp).combined(with: .opacity))
            }
            // Only on the full page; the card is the quick reply.
            if grouped, let signatures = composer.signatures {
                MobileSignatureRow(composer: composer, library: signatures)
            }
            if let notice = composer.sendNotice, !voice.isActive {
                // What a Send press is waiting for, by the circle that was pressed.
                Text(notice)
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(maxWidth: .infinity, alignment: .trailing)
                    .padding(.horizontal, grouped ? PlainpostTokens.Metrics.pageMargin : PlainpostTokens.Spacing.m)
                    .padding(.top, PlainpostTokens.Spacing.xs)
                    .transition(.opacity)
                    .accessibilityIdentifier("compose.send.notice")
            }
            HStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                leading
                if !voice.isActive { Spacer(minLength: 0) }
                if !isVoiceFailed {
                    MobileComposeSendStopCircle(composer: composer, voice: voice, diameter: grouped ? 50 : 44, send: send)
                        .transition(.blurReplace.combined(with: .scale(0.6)))
                }
            }
            .padding(.horizontal, grouped ? PlainpostTokens.Metrics.pageMargin : PlainpostTokens.Spacing.m)
            .padding(.top, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            .padding(.bottom, grouped ? PlainpostTokens.Spacing.s : PlainpostTokens.Spacing.xs)
        }
        .animation(motion, value: showsAI)
        .animation(motion, value: voiceStep)
    }

    /// + ✦ and the mic, or the recording bar: one place, so on the page their capsule stretches
    /// toward Stop and back, and what it holds blurs from one into the other.
    @ViewBuilder
    private var leading: some View {
        let content = ZStack(alignment: .leading) {
            if voice.isActive {
                VoiceInputBar(model: voice)
                    .padding(.leading, grouped ? PlainpostTokens.Spacing.xxs : 0)
                    .transition(.blurReplace)
            } else {
                tools
                    .transition(.blurReplace)
            }
        }
        .frame(maxWidth: voice.isActive ? .infinity : nil, alignment: .leading)
        if grouped {
            content
                .padding(PlainpostTokens.Spacing.xs)
                .padding(.trailing, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
                // Not .glassEffect: glass over the page stops the system edit menu (Paste)
                // from showing in To and the body.
                .plainpostSurface(.raised)
        } else {
            content
        }
    }

    private var tools: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            ComposeActionsMenu(
                composer: composer,
                isSnippetsOpen: editor.snippet != nil && editor.snippet?.tokenRange == nil,
                actions: actions
            )
            if aiMenu.isVisible {
                aiButton
            }
            micButton
        }
    }

    /// The mic: dictates into the draft. The recording bar takes the row's place.
    private var micButton: some View {
        VoiceInputButton(model: voice)
            .disabled(composer.isWorking)
    }

    /// ✦: shows or hides the AI bar, with a bounce; it breathes while AI writes.
    private var aiButton: some View {
        let isLit = showsAIBar || aiMenu.isRunning
        return Button {
            if showsAIBar { aiMenu.discardGhost() }
            showsAIBar.toggle()
        } label: {
            Image(systemName: "wand.and.sparkles")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                .symbolEffect(.bounce.up.byLayer, options: .nonRepeating, value: showsAIBar)
                .composeAIBreathes(aiMenu.isRunning)
                .animation(motion, value: isLit)
                .frame(width: PlainpostTokens.Metrics.hitTarget, height: PlainpostTokens.Metrics.hitTarget)
        }
        .buttonStyle(.plainpostIcon(.none, isActive: isLit))
        .sensoryFeedback(.selection, trigger: showsAIBar)
        .accessibilityLabel(showsAIBar ? "Hide AI" : "AI")
        .accessibilityValue(aiMenu.isRunning ? "Writing" : "")
        .accessibilityAddTraits(showsAIBar ? .isSelected : [])
        .accessibilityIdentifier("compose.ai-menu")
        .disabled(composer.isWorking)
    }
}

/// The row's right-hand circle: Send, then Stop while recording, then a spinner while the words
/// are written, keeping its place and its accent through all of it.
private struct MobileComposeSendStopCircle: View {
    let composer: ComposerViewModel
    @ObservedObject var voice: VoiceDraftModel
    let diameter: CGFloat
    let send: () -> Void

    /// Getting the microphone ready, or writing the words down.
    private var isBusy: Bool { voice.isActive && !voice.isRecording }

    var body: some View {
        let showsStop = voice.isActive
        let symbol = showsStop ? "stop.fill" : composer.sendActionSymbol(sending: "paperplane.fill")
        let nudges = !showsStop && composer.heldScheduledSend == nil
        Button {
            if voice.isRecording { voice.stop() } else if !voice.isActive { send() }
        } label: {
            ZStack {
                Image(systemName: symbol)
                    .contentTransition(.symbolEffect(.replace.downUp.byLayer))
                    .offset(x: nudges ? -1 : 0, y: nudges ? 1 : 0)
                    .opacity(isBusy ? 0 : 1)
                    .blur(radius: isBusy ? 3 : 0)
                    .scaleEffect(isBusy ? 0.5 : 1)
                if isBusy {
                    ProgressView()
                        .tint(.white)
                        .transition(.blurReplace)
                }
            }
        }
        .buttonStyle(.plainpostIcon(.accent, diameter: diameter, isBusy: isBusy))
        // Always lit: a press that can't send says why above it (`ComposerViewModel.beginSend()`).
        .disabled(voice.isActive && !voice.isRecording)
        .help(voice.isRecording ? "Stop" : composer.sendActionTitle)
        .accessibilityLabel(voice.isRecording ? "Stop" : (isBusy ? "Dictating" : composer.sendActionTitle))
        .accessibilityIdentifier(voice.isRecording ? "compose.voice.stop" : (isBusy ? "compose.voice.busy" : "compose.send"))
    }
}

/// The card's "To: Maria Chen, Tom Ito", names rather than addresses (the message answered
/// names its sender; anyone else is named from the people written to); "To: add someone"
/// while there's nobody yet (a forward).
private struct MobileComposeRecipientSummary: View {
    let composer: ComposerViewModel
    @ObservedObject var suggestions: RecipientSuggestionProvider

    private func name(_ token: RecipientToken) -> String {
        if let name = token.name { return name }
        if let reply = composer.replyContext,
           MailSenderDisplay.address(reply.recipient).caseInsensitiveCompare(token.address) == .orderedSame,
           !reply.senderName.contains("@") {
            return MailSenderDisplay.name(displayName: reply.senderName, address: token.address)
        }
        return suggestions.knownNames(for: token.address).first ?? token.displayName
    }

    var body: some View {
        let names = (RecipientTokenModel.prefilled(composer.to).tokens + RecipientTokenModel.prefilled(composer.cc).tokens)
            .map(name)
        HStack(spacing: PlainpostTokens.Spacing.xs) {
            Text("To:")
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
            Text(names.isEmpty ? "add someone" : names.joined(separator: ", "))
                .foregroundStyle(names.isEmpty ? PlainpostTokens.Palette.tertiaryText : PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
                .truncationMode(.tail)
        }
        .font(PlainpostTokens.Typography.body.weight(.medium))
        .accessibilityElement(children: .combine)
    }
}

/// The sheet's presentation choices, which mean nothing for (and mustn't leak from) the card.
private struct MobileComposeSheetPresentation: ViewModifier {
    let isSheet: Bool
    let blocksSwipeDown: Bool

    func body(content: Content) -> some View {
        if isSheet {
            content
                .presentationDetents([.large])
                .interactiveDismissDisabled(blocksSwipeDown)
        } else {
            content
        }
    }
}

/// Isolated close / long-press Discard Draft glass menu: never changes once mounted, so composer
/// keystrokes and autosaves never rebuild it under the finger.
private struct MobileComposeCloseButton: View, Equatable {
    let requestClose: () -> Void
    let discard: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool { true }

    var body: some View {
        Menu {
            Button("Discard Draft", systemImage: "trash", role: .destructive, action: discard)
                .accessibilityIdentifier("compose.discardDraft")
        } label: {
            Image(systemName: "xmark")
                .plainpostIconControl(.glass)
        } primaryAction: {
            requestClose()
        }
        .accessibilityLabel("Close")
        .accessibilityIdentifier("compose.close")
    }
}

private struct MobileComposeFromOption: Equatable, Identifiable {
    let id: AccountID
    let email: String
}

/// The page's top line: who it's from, a round initial and the address, as in Superhuman. A
/// new message from someone with more than one account chooses here; a reply's is fixed. Equatable
/// on the visible account choices so composer keystrokes/autosaves don't rebuild an open From menu.
private struct MobileComposeFromRow: View, Equatable {
    let accounts: [MobileComposeFromOption]
    let selectedAccountID: AccountID?
    let fixedFromAddress: String?
    let fromAddress: String?
    let selectAccount: (AccountID) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.accounts == rhs.accounts
            && lhs.selectedAccountID == rhs.selectedAccountID
            && lhs.fixedFromAddress == rhs.fixedFromAddress
            && lhs.fromAddress == rhs.fromAddress
    }

    var body: some View {
        Group {
            if accounts.count > 1 {
                let current = accounts.first { $0.id == selectedAccountID }?.email ?? ""
                Menu {
                    Picker("From", selection: Binding(
                        get: { selectedAccountID },
                        set: { if let id = $0 { selectAccount(id) } }
                    )) {
                        ForEach(accounts) { account in
                            Text(account.email).tag(Optional(account.id))
                        }
                    }
                } label: {
                    label(current, chooses: true)
                }
                .buttonStyle(.plain)
                .accessibilityLabel("From")
                .accessibilityValue(current)
                .accessibilityIdentifier("compose.from-picker")
            } else if let address = fixedFromAddress ?? fromAddress {
                label(address, chooses: false)
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("compose.from")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// The address is what the user picks by, so it wraps whole rather than losing its middle. On
    /// one line it centres on the avatar; wrapped, the avatar stays by its first line, the chevron
    /// at that line's baseline.
    private func label(_ address: String, chooses: Bool) -> some View {
        let avatarDiameter: CGFloat = 40
        return HStack(alignment: .top, spacing: PlainpostTokens.Spacing.m) {
            RecipientAvatar(initial: RecipientToken(address: address, name: nil).initial, diameter: avatarDiameter)
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
                Text(identifier: address)
                    .font(PlainpostTokens.Typography.body)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .identifierWrapping()
                if chooses {
                    Image(systemName: "chevron.down")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                }
            }
            .frame(minHeight: avatarDiameter)
        }
        .contentShape(Rectangle())
    }
}

/// The page's thin rules between From, To and the rest.
private struct MobileComposeHairline: View {
    var body: some View {
        Rectangle()
            .fill(PlainpostTokens.Palette.hairline)
            .frame(height: 0.5)
    }
}

/// Send Later's or Remind Me's choices, asked for from the + menu.
private struct SendOptionsRequest: Identifiable {
    let id = UUID()
    let only: ComposeSendOptionsSheet.Picker?
}

/// Needs Plainpost Sync over compose's page, where the mail under it can't present one.
private struct ComposeNeedsSyncPresenting: ViewModifier {
    let model: NeedsPlainpostSyncModel?

    func body(content: Content) -> some View {
        if let model {
            content.modifier(NeedsPlainpostSyncPresenting(model: model))
        } else {
            content
        }
    }
}
#endif
