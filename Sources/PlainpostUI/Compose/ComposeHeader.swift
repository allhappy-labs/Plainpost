import SwiftUI

/// Where the draft stands, as a small caption: "Saving…", "Saved", "Couldn't save"; nothing
/// while it is new or being edited. With a `title` it is compose's centred title with the
/// caption under it. It reads only the save state, so typing in the body doesn't redraw it.
struct ComposeSaveStateLabel: View {
    let composer: ComposerViewModel
    var title: String? = nil

    /// The state in words, for VoiceOver and tests.
    static func text(for state: ComposerSaveState) -> String {
        switch state {
        case .new: "New message"
        case .editing: "Editing"
        case .saving: "Saving…"
        case .saved: "Saved"
        case .failed: "Couldn't save"
        }
    }

    /// What the caption shows: only a save under way, done, or failed.
    static func caption(for state: ComposerSaveState) -> String? {
        switch state {
        case .saving, .saved, .failed: text(for: state)
        case .new, .editing: nil
        }
    }

    var body: some View {
        let state = composer.saveState
        let caption = Text(Self.caption(for: state) ?? " ")
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(state == .failed ? PlainpostTokens.Palette.statusError : PlainpostTokens.Palette.tertiaryText)
            .lineLimit(1)
            // No cross-fade: autosave flips Saving… and Saved quickly, and the fade left both
            // words drawn over each other.
        if let title {
            VStack(spacing: 1) {
                Text(title)
                    .font(PlainpostTokens.Typography.headline)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(1)
                caption
            }
            .frame(maxWidth: .infinity)
            .contentShape(Rectangle())
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(title)
            .accessibilityValue(Self.text(for: state))
            .accessibilityIdentifier("compose.saveState")
        } else {
            caption
                .accessibilityLabel(Self.text(for: state))
                .accessibilityIdentifier("compose.saveState")
        }
    }
}

/// A compose window's save state, for its toolbar.
public struct ComposeWindowSaveState: View {
    let composer: ComposerViewModel

    public init(composer: ComposerViewModel) {
        self.composer = composer
    }

    public var body: some View {
        ComposeSaveStateLabel(composer: composer)
    }
}

/// Send on a wide card: the kit's small primary capsule (24 pt tall on the Mac, 14 pt either side),
/// its word in white 13 pt semibold, the one primary action (r10 panel: at 28 pt it was the loudest object
/// on the page). Always lit (r7 panel, all three: a grey Send
/// read weaker than its secondary actions); a press that can't send leaves a notice in the
/// footer instead (`ComposerViewModel.beginSend()`).
struct ComposeSendCapsule: View {
    let composer: ComposerViewModel
    let send: () -> Void
    let help: String

    var body: some View {
        Button(action: send) {
            Text(composer.sendActionTitle)
                .font(PlainpostTokens.Typography.headline)
        }
        .buttonStyle(.plainpost(.primary, size: .small, shape: .capsule))
        .help(help)
        .accessibilityLabel(composer.sendActionTitle)
        .accessibilityIdentifier("compose.send")
    }
}

/// Send: one accent-fill circle with a paper plane (a checkmark while it saves an edit of a
/// scheduled message), always lit like the capsule: a press that can't send says why
/// (`ComposerViewModel.beginSend()`). It only sends: Send Later, Remind Me and Send Separately
/// are in the + menu.
struct ComposeSendCircle: View {
    let composer: ComposerViewModel
    let send: () -> Void
    #if os(macOS)
    var diameter: CGFloat = 30
    #else
    var diameter: CGFloat = 44
    #endif
    /// The tooltip, where there is a pointer.
    var help: String? = nil

    var body: some View {
        Button(action: send) {
            Image(systemName: composer.sendActionSymbol(sending: "paperplane.fill"))
                .offset(x: composer.heldScheduledSend == nil ? -1 : 0, y: composer.heldScheduledSend == nil ? 1 : 0)
        }
        .buttonStyle(.plainpostIcon(.accent, diameter: diameter))
        .help(help ?? composer.sendActionTitle)
        .accessibilityLabel(composer.sendActionTitle)
        .accessibilityIdentifier("compose.send")
    }
}

