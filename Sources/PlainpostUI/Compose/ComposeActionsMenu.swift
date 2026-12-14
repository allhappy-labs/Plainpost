import SwiftUI

/// Visible state of `ComposeActionsMenu`: isolated so typing or autosaving in the composer
/// doesn't rebuild an open `+` / `…` menu or its submenus when none of its items changed.
struct ComposeActionsMenuState: Equatable {
    var offersRemindMe: Bool
    var hasFollowUp: Bool
    var enablesScheduleButtons: Bool
    var offersSendLater: Bool
    var offersSendAndDone: Bool
    var canSendSeparately: Bool
    var hasTemplates: Bool
    var isSnippetsOpen: Bool
    var isSendScheduled: Bool
    var hasFormat: Bool
    var hasPickPhotos: Bool
    var hasTakePhoto: Bool
    var isAttachDisabled: Bool
    var isWorking: Bool
}

/// Compose's + menu. On iPhone and iPad, after Superhuman's: Remind Me and Send Later where the
/// From account has them (a Sync Node account), Send & Done for a reply or forward (the Mac's ⇧⌘↩),
/// Send Separately for a message to several people, then Add Snippet, Format and Attach. On the Mac, whose footer shows the rest as buttons, it
/// holds Send Separately alone.
struct ComposeActionsMenu: View {
    let composer: ComposerViewModel
    /// The snippet panel is open: Add Snippet reads Hide Snippets.
    var isSnippetsOpen = false
    let actions: Actions

    enum Entry: Equatable { case remindMe, sendLater, sendAndDone, sendSeparately, snippets, format, attach }

    #if os(macOS)
    static let entries: [Entry] = [.sendSeparately]
    #else
    static let entries: [Entry] = [.remindMe, .sendLater, .sendAndDone, .sendSeparately, .snippets, .format, .attach]
    #endif

    struct Actions {
        var remindMe: () -> Void = {}
        var sendLater: () -> Void = {}
        var sendSeparately: (() -> Void)? = nil
        /// Send & Done: sends, and the core marks the conversation answered Done once it went out.
        var sendAndDone: (() -> Void)? = nil
        var toggleSnippets: () -> Void = {}
        /// Formats the selection; nil where the editor's own menus format (the Mac).
        var format: ((MarkdownEditorCommand) -> Void)? = nil
        var attachFile: () -> Void = {}
        /// The photo library and the camera, where Attach offers them (the iPhone).
        var pickPhotos: (() -> Void)? = nil
        var takePhoto: (() -> Void)? = nil
        var isAttachDisabled = false
    }

    #if os(macOS)
    fileprivate static let diameter: CGFloat = 28
    #else
    fileprivate static let diameter: CGFloat = 44
    #endif

    private var menuState: ComposeActionsMenuState {
        ComposeActionsMenuState(
            offersRemindMe: Self.entries.contains(.remindMe) && composer.offersScheduling(.followUps),
            hasFollowUp: composer.followUpAt != nil,
            enablesScheduleButtons: composer.enablesScheduleButtons,
            offersSendLater: Self.entries.contains(.sendLater) && composer.offersScheduling(.sendLater),
            offersSendAndDone: Self.entries.contains(.sendAndDone) && actions.sendAndDone != nil && composer.offersSendAndDone,
            canSendSeparately: actions.sendSeparately != nil && composer.canSendSeparately,
            hasTemplates: composer.templates != nil,
            isSnippetsOpen: isSnippetsOpen,
            isSendScheduled: composer.isSendScheduled,
            hasFormat: actions.format != nil,
            hasPickPhotos: actions.pickPhotos != nil,
            hasTakePhoto: actions.takePhoto != nil,
            isAttachDisabled: actions.isAttachDisabled,
            isWorking: composer.isWorking
        )
    }

    var body: some View {
        ComposeActionsMenuContent(state: menuState, actions: actions)
            .equatable()
    }
}

private struct ComposeActionsMenuContent: View, Equatable {
    let state: ComposeActionsMenuState
    let actions: ComposeActionsMenu.Actions

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.state == rhs.state
    }

    var body: some View {
        Menu {
            if state.offersRemindMe {
                Button("Remind Me", systemImage: state.hasFollowUp ? "bell.badge" : "clock", action: actions.remindMe)
                    // Like Send, they wait for someone to send to (the Mac footer's rule too).
                    .disabled(!state.enablesScheduleButtons)
                    .accessibilityIdentifier("compose.plus.remindMe")
            }
            if state.offersSendLater {
                Button("Send Later", systemImage: "calendar.badge.clock", action: actions.sendLater)
                    .disabled(!state.enablesScheduleButtons)
                    .accessibilityIdentifier("compose.plus.sendLater")
            }
            if state.offersSendAndDone, let sendAndDone = actions.sendAndDone {
                Button("Send & Done", systemImage: "checkmark.circle", action: sendAndDone)
                    .accessibilityIdentifier("compose.plus.sendAndDone")
            }
            if state.canSendSeparately, let sendSeparately = actions.sendSeparately {
                Button("Send Separately", systemImage: "person.2", action: sendSeparately)
                    .accessibilityIdentifier("compose.plus.sendSeparately")
            }
            if ComposeActionsMenu.entries.contains(.attach) {
                Section {
                    if state.hasTemplates {
                        Button(state.isSnippetsOpen ? "Hide Snippets" : "Add Snippet", systemImage: "curlybraces",
                               action: actions.toggleSnippets)
                            .disabled(state.isSendScheduled)
                            .accessibilityIdentifier("compose.insert-snippet")
                    }
                    if state.hasFormat, let format = actions.format {
                        Menu {
                            Button("Bold", systemImage: "bold") { format(.bold) }
                            Button("Italic", systemImage: "italic") { format(.italic) }
                            Button("Bulleted List", systemImage: "list.bullet") { format(.bulletList) }
                            Button("Numbered List", systemImage: "list.number") { format(.numberedList) }
                            Button("Quote", systemImage: "text.quote") { format(.quote) }
                            Button("Link", systemImage: "link") { format(.link) }
                        } label: {
                            Label("Format", systemImage: "textformat")
                        }
                        .accessibilityIdentifier("compose.format")
                    }
                    attach
                }
            }
        } label: {
            #if os(macOS)
            // Beside Send on the Mac's footer it is a quiet grey glyph: Send stays the one
            // filled button.
            Image(systemName: "ellipsis")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s))
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: ComposeActionsMenu.diameter, height: ComposeActionsMenu.diameter)
                .contentShape(Rectangle())
            #else
            Image(systemName: "plus")
                .font(PlainpostTokens.Typography.glyph(ComposeActionsMenu.diameter * 0.42, weight: .medium))
                .foregroundStyle(.white)
                .frame(width: ComposeActionsMenu.diameter, height: ComposeActionsMenu.diameter)
                .background(Circle().fill(PlainpostTokens.Palette.inkFill))
                .contentShape(Circle())
            #endif
        }
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        // Remind Me on top and Attach by the button, opening upward as Superhuman's does.
        .menuOrder(.fixed)
        .fixedSize()
        .disabled(state.isWorking)
        .help("More")
        .accessibilityLabel("More")
        .accessibilityIdentifier("compose.plus")
    }

    /// Attach: straight to Files, or (with photos to offer) a submenu of Files, the photo
    /// library and the camera.
    @ViewBuilder
    private var attach: some View {
        if state.hasPickPhotos, let pickPhotos = actions.pickPhotos {
            Menu {
                Button("Choose File", systemImage: "folder", action: actions.attachFile)
                    .accessibilityIdentifier("compose.attach.file")
                Button("Photo Library", systemImage: "photo.on.rectangle", action: pickPhotos)
                    .accessibilityIdentifier("compose.attach.photos")
                if state.hasTakePhoto, let takePhoto = actions.takePhoto {
                    Button("Take Photo", systemImage: "camera", action: takePhoto)
                        .accessibilityIdentifier("compose.attach.camera")
                }
            } label: {
                Label("Attach", systemImage: "paperclip")
            }
            .disabled(state.isAttachDisabled)
            .accessibilityIdentifier("compose.attach")
        } else {
            Button("Attach", systemImage: "paperclip", action: actions.attachFile)
                .disabled(state.isAttachDisabled)
                .accessibilityIdentifier("compose.attach")
        }
    }
}
