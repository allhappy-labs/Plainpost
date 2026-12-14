#if os(iOS)
import SwiftUI

/// The Block sheet, the snooze time sheet and their toasts, from the topmost iPhone host.
///
/// A sheet can only present from the top of the stack: the shell can't show one while Ask Mail
/// or the ✦ chat is up, and a chat can't while its source reader is open. So each host applies
/// this, and only the one on top presents:
/// - the shell, while no chat sheet is up;
/// - a chat sheet, while its source reader is closed;
/// - the source reader, always.
///
/// Compose over a chat works the same way (`MobileAgentChatSheetContent`).
struct MobileMailActionPresenting: ViewModifier {
    let session: MailSession
    @ObservedObject var blockSender: BlockSenderController
    let isTopmost: Bool
    /// Where the toasts sit above the host's bottom controls; nil when the host lays them out
    /// itself (the shell stacks them with its other notices).
    var noticeBottomInset: CGFloat?

    private var blockSheet: Binding<BlockSenderSheetModel?> {
        Binding(get: { isTopmost ? blockSender.sheet : nil }, set: { blockSender.sheet = $0 })
    }

    func body(content: Content) -> some View {
        content
            .sheet(item: blockSheet) { model in
                BlockSenderSheet(controller: blockSender, model: model)
            }
            .modifier(SnoozePresenting(model: session.snoozedMail, isActive: isTopmost))
            .modifier(UnsubscribePresenting(controller: session.unsubscribe, isActive: isTopmost))
            // Compose's page shows the sheet itself while it's up.
            .modifier(NeedsPlainpostSyncPresenting(
                model: session.needsPlainpostSync,
                isActive: isTopmost && !(session.compose.isPresented && session.compose.embeddedStyle == .sheet)
            ))
            .overlay(alignment: .bottom) {
                if isTopmost, let noticeBottomInset {
                    MobileMailActionNotices(session: session, blockSender: blockSender)
                        .padding(.horizontal, PlainpostTokens.Spacing.l)
                        .padding(.bottom, noticeBottomInset)
                }
            }
    }
}

/// The window's toast (Done · Undo, Muted · Undo, Undo Send, Scheduled, Reminder set…: the newest only), and why
/// blocking failed. Shown by whichever host is on top.
struct MobileMailActionNotices: View {
    let session: MailSession
    @ObservedObject var blockSender: BlockSenderController

    var body: some View {
        VStack(spacing: PlainpostTokens.Spacing.s) {
            PlainpostToastSlot(presenter: session.toasts)
            if let failure = blockSender.failure {
                MailPassingNotice(message: failure) { blockSender.failure = nil }
            }
        }
    }
}
#endif
