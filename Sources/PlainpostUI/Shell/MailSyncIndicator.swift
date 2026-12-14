import SwiftUI

/// The header's quiet sync indicator, on both apps, beside the mailbox title: a small spinner while mail syncs or a
/// send goes out, a clock while a change has waited to leave, nothing otherwise. It replaces the status lines that
/// said "Checking Inbox…" on every pass; what it does is its help (Mac hover) and its spoken label, and a tap on the
/// iPhone. A long sync's counts still get a line (`InboxStatusLine`).
struct MailSyncIndicator: Equatable {
    enum Kind: Equatable { case working, waiting }

    let kind: Kind
    /// "Checking Inbox…", "Downloading Sent Mail · 200 of 808", "Sending…", "Waiting to sync".
    let label: String

    static let sendingLabel = "Sending…"

    /// A running sync wins, then a send on its way, then a change waiting to leave.
    static func resolve(
        activities: [MailActivity], sending: Bool, waitingToSync: String?, locale: Locale = .current
    ) -> MailSyncIndicator? {
        if let line = InboxStatusLine.text(activities: activities, locale: locale) {
            return MailSyncIndicator(kind: .working, label: line)
        }
        if sending { return MailSyncIndicator(kind: .working, label: sendingLabel) }
        if let waitingToSync { return MailSyncIndicator(kind: .waiting, label: waitingToSync) }
        return nil
    }
}

/// `MailSyncIndicator` in its slot: always the same size, so the title and tabs beside it never move.
struct MailSyncIndicatorView: View {
    @ObservedObject var activity: MailActivityCoordinator
    @ObservedObject var queued: QueuedMailChanges
    @ObservedObject var undoSend: UndoSendCoordinator
    #if os(iOS)
    @State private var showsLabel = false
    #endif

    static let side: CGFloat = 16
    /// How wide the spinner's spokes reach, so any glyph shown in its place is the same size: the iPhone's small
    /// spinner spans about 13 points, the Mac's (scaled to 0.7) about 11. Fixed, like the spinner, not Dynamic Type.
    #if os(macOS)
    static let glyphSide: CGFloat = 11
    #else
    static let glyphSide: CGFloat = 13
    #endif

    private var indicator: MailSyncIndicator? {
        MailSyncIndicator.resolve(
            activities: activity.activities, sending: undoSend.snackbarState == .sending, waitingToSync: queued.status
        )
    }

    var body: some View {
        let indicator = indicator
        ZStack {
            switch indicator?.kind {
            case .working?:
                ProgressView()
                    .controlSize(.small)
                    #if os(macOS)
                    .scaleEffect(0.7)
                    #endif
            case .waiting?:
                MailSyncWaitingGlyph()
            case nil:
                EmptyView()
            }
        }
        .frame(width: Self.side, height: Self.side)
        .animation(.easeOut(duration: 0.15), value: indicator)
        .contentShape(Rectangle())
        #if os(macOS)
        .help(indicator?.label ?? "")
        #else
        .onTapGesture { if indicator != nil { showsLabel = true } }
        .popover(isPresented: $showsLabel) {
            Text(indicator?.label ?? "Up to date")
                .font(PlainpostTokens.Typography.footnote)
                .padding(.horizontal, PlainpostTokens.Spacing.m)
                .padding(.vertical, PlainpostTokens.Spacing.s)
                .presentationCompactAdaptation(.popover)
        }
        #endif
        .accessibilityHidden(indicator == nil)
        .accessibilityLabel(indicator?.label ?? "")
        .accessibilityIdentifier("mail.sync-indicator")
    }
}

/// The clock shown while a change waits to leave, fitted to the spinner's size (`MailSyncIndicatorView.glyphSide`).
struct MailSyncWaitingGlyph: View {
    var body: some View {
        Image(systemName: "clock.arrow.circlepath")
            .resizable()
            .scaledToFit()
            .fontWeight(.medium)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .frame(width: MailSyncIndicatorView.glyphSide, height: MailSyncIndicatorView.glyphSide)
    }
}
