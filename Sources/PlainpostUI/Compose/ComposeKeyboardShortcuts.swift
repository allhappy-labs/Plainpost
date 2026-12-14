import Foundation
import PlainpostCore
#if os(iOS)
import SwiftUI

/// Compose's hardware-keyboard shortcuts on iPad, and on an iPhone with a keyboard: the Mac's
/// set (`ComposeCommand.shortcut`), ⌘↩ Send, ⌘K the compose palette and Esc Close.
///
/// They are zero-size, invisible buttons: iPadOS lists them under their titles in the
/// ⌘-hold overlay, and with no hardware keyboard nothing can press them. A command that
/// can't be done now (Send Later without a Sync Node, Change From with one account) has no
/// button, so it isn't listed and its keys do nothing.
struct ComposeKeyboardShortcuts: View {
    /// The commands that can be done now (`ComposeCommand.available`).
    let available: [ComposeCommand]
    let canSend: Bool
    let run: (ComposeCommand) -> Void
    let send: () -> Void
    let togglePalette: () -> Void
    /// Esc: closes the palette when it shows, else compose (which saves).
    let escape: () -> Void

    /// Commands with a shortcut that iOS compose has. Open in Window is the Mac's alone.
    static let commands = ComposeCommand.allCases.filter { $0.shortcut != nil && $0 != .popOut && $0 != .discard }

    var body: some View {
        ZStack {
            ForEach(Self.commands.filter(available.contains)) { command in
                if let shortcut = command.shortcut {
                    Button(command.title) { run(command) }
                        .keyboardShortcut(shortcut.keyEquivalent, modifiers: shortcut.modifiers)
                }
            }
            Button("Send") { send() }
                .keyboardShortcut(.return, modifiers: [.command])
                .disabled(!canSend)
            Button("Compose Commands") { togglePalette() }
                .keyboardShortcut("k", modifiers: [.command])
            Button("Close") { escape() }
                .keyboardShortcut(.cancelAction)
        }
        .opacity(0)
        .frame(width: 0, height: 0)
        .accessibilityHidden(true)
    }
}

extension ComposeCommand {
    /// What iOS compose can do now, for its palette and shortcuts. Cc and Bcc stay available
    /// once shown: the command then moves to the field.
    @MainActor
    static func availableOnIOS(composer: ComposerViewModel, aiVisible: Bool, canChangeFrom: Bool) -> [ComposeCommand] {
        allCases.filter { command in
            switch command {
            case .remindMe: composer.followUpAvailability != .hidden && composer.canRemindMe
            case .sendLater: composer.sendLaterAvailability != .hidden && composer.canSendLater
            case .insertSnippet: !(composer.templates?.templates.isEmpty ?? true)
            case .addCc, .addBcc: true
            case .changeFrom: canChangeFrom
            case .attach: composer.attachmentImport == nil
            case .ai: aiVisible
            case .sendSeparately: composer.canSendSeparately
            case .sendAndDone: composer.offersSendAndDone
            case .popOut, .discard: false
            }
        }
    }
}
#endif

/// What Esc does in compose: the innermost thing open closes, and only that.
enum ComposeEscape: Equatable {
    case closePalette, closeSchedulePopover, closeCompose

    /// - Parameter schedulePopoverJustClosed: the same Esc closed it first. A popover without the
    ///   keyboard closes on the key before compose hears it.
    static func action(
        showsPalette: Bool, showsSchedulePopover: Bool, schedulePopoverJustClosed: Bool = false
    ) -> ComposeEscape {
        if showsPalette { return .closePalette }
        return showsSchedulePopover || schedulePopoverJustClosed ? .closeSchedulePopover : .closeCompose
    }
}

/// When compose's Send later or Remind me popover last closed, read by the Esc that may have closed it.
final class ComposePopoverCloseClock {
    static let sameKeyPress: TimeInterval = 0.25
    private var closedAt: Date?

    func noteClosed(at now: Date = Date()) { closedAt = now }

    func justClosed(at now: Date = Date()) -> Bool {
        closedAt.map { now.timeIntervalSince($0) < Self.sameKeyPress } ?? false
    }
}
