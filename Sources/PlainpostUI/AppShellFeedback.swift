import SwiftUI

// The app shells' feedback (the Mac app's launch screens and the iPhone app's runtime
// screens and strips), on the kit. The shells are other modules, so these wrappers are the
// kit's public face for them: the words stay with each shell's states, the look is the kit's.

/// What a shell strip shows before its words: the kit's spinner while something is under way,
/// or a kind's glyph.
public enum AppShellStripStatus: Equatable, Sendable {
    case working
    case notice(StatusKind, systemImage: String? = nil)
}

/// A full-width status band above the mail, on both apps (the Mac's saved-mail strip, the
/// iPhone's switch-hold and released-send strips): a notice strip, or the same strip with the
/// kit's loading line while something is under way. The identifier lands on the strip; its
/// buttons keep their own.
public struct AppShellStatusStrip<Actions: View>: View {
    let status: AppShellStripStatus
    let message: String
    let identifier: String?
    let dismiss: (() -> Void)?
    let dismissIdentifier: String?
    let actions: Actions

    public init(
        _ status: AppShellStripStatus, message: String, identifier: String? = nil,
        dismiss: (() -> Void)? = nil, dismissIdentifier: String? = nil,
        @ViewBuilder actions: () -> Actions
    ) {
        self.status = status
        self.message = message
        self.identifier = identifier
        self.dismiss = dismiss
        self.dismissIdentifier = dismissIdentifier
        self.actions = actions()
    }

    public var body: some View {
        let working = status == .working
        let kind: StatusKind
        let systemImage: String?
        switch status {
        case .working: (kind, systemImage) = (.neutral, nil)
        case let .notice(noticeKind, image): (kind, systemImage) = (noticeKind, image)
        }
        return PlainpostNotice(
            kind, message: message, systemImage: systemImage, style: .strip, actionsPlacement: .trailing,
            dismiss: dismiss, dismissIdentifier: dismissIdentifier, isWorking: working
        ) { actions }
        .accessibilityIdentifier(identifier ?? "")
    }
}

extension AppShellStatusStrip where Actions == EmptyView {
    public init(
        _ status: AppShellStripStatus, message: String, identifier: String? = nil,
        dismiss: (() -> Void)? = nil, dismissIdentifier: String? = nil
    ) {
        self.init(
            status, message: message, identifier: identifier, dismiss: dismiss, dismissIdentifier: dismissIdentifier
        ) { EmptyView() }
    }
}

/// One of a shell prompt's buttons: its words, identifier and what it does.
public struct AppShellPromptAction {
    let title: String
    let identifier: String?
    let action: () -> Void

    public init(_ title: String, identifier: String? = nil, action: @escaping () -> Void) {
        self.title = title
        self.identifier = identifier
        self.action = action
    }
}

/// A shell screen in place of the mail (Unlock Mail, a vault problem, "Plainpost could not
/// start", "Mail unavailable"): the kit's empty state with its ways out, the first primary
/// and taking Return (nothing else on the screen wants it), the rest secondary, and an
/// optional status line under them (a start-over that failed).
public struct AppShellPrompt: View {
    let systemImage: String
    let title: String
    let message: String?
    let tint: Color
    let actions: [AppShellPromptAction]
    let statusKind: StatusKind
    let statusMessage: String?

    public init(
        systemImage: String, title: String, message: String? = nil, tint: Color = PlainpostTokens.Palette.accent,
        actions: [AppShellPromptAction] = [], statusKind: StatusKind = .warning, statusMessage: String? = nil
    ) {
        self.systemImage = systemImage
        self.title = title
        self.message = message
        self.tint = tint
        self.actions = actions
        self.statusKind = statusKind
        self.statusMessage = statusMessage
    }

    /// The prompt for something that failed: the warning tint.
    public static func failure(
        systemImage: String = "exclamationmark.triangle", title: String, message: String?,
        actions: [AppShellPromptAction] = []
    ) -> AppShellPrompt {
        AppShellPrompt(
            systemImage: systemImage, title: title, message: message, tint: PlainpostTokens.Palette.statusWarning,
            actions: actions)
    }

    /// A neutral tint, for a problem that isn't the user's to fix in place (a vault issue).
    public static let neutralTint = MailEmptyStateTint.neutral

    public var body: some View {
        // Return takes the primary: nothing else on a shell screen wants it.
        ActionPrompt(
            systemImage: systemImage, title: title, message: message, tint: tint,
            actions: actions.map { PlainpostPromptAction($0.title, identifier: $0.identifier, action: $0.action) },
            primaryTakesReturn: true, status: statusMessage.map { (statusKind, $0) })
    }
}

/// A shell screen while something opens ("Opening Plainpost…", "Opening mail…"): the kit's
/// loading line, with an optional quieter line under it, centred in the window.
public struct AppShellLoadingView: View {
    let title: String
    let detail: String?

    public init(_ title: String, detail: String? = nil) {
        self.title = title
        self.detail = detail
    }

    public var body: some View {
        VStack(spacing: PlainpostTokens.Spacing.xs) {
            LoadingRow(title)
            if let detail {
                Text(detail)
                    .font(PlainpostTokens.Typography.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .multilineTextAlignment(.center)
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xxl)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .accessibilityElement(children: .combine)
    }
}

/// The kit's inline status line for the app shells (a failed account switch over the mail).
public struct AppShellStatusMessage: View {
    let kind: StatusKind
    let text: String
    let compact: Bool

    public init(_ kind: StatusKind, _ text: String, compact: Bool = false) {
        self.kind = kind
        self.text = text
        self.compact = compact
    }

    public var body: some View {
        StatusMessage(kind, text, size: compact ? .compact : .regular)
    }
}
