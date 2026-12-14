#if os(iOS)
import Parley
import SwiftUI

/// What both iPhone chat sheets show: the Ask Mail sheet and the ✦ conversation chat sheet.
/// Each chat behaves the same way:
/// - A message row opens the source reader over the chat, and closing it returns to the chat
///   as it was. Show in Mailbox opens the message once the reader has closed.
/// - Reply, Reply All and Forward from the reader, and the chat's own drafts, open Compose over
///   the chat (a sheet in the sheet, as Compose over Ask Mail always was).
/// - Block and Snooze open over the chat, or over the reader while it shows.
/// It observes the chat and Compose, so a row tap or a compose request presents here; the
/// shell and the conversation screen don't observe the chat.
///
/// No accessibility identifier goes on a container here: it would override the chat's and the
/// reader's own identifiers for UI tests.
struct MobileAgentChatSheetContent<ComposeSheet: View>: View {
    @ObservedObject var chat: AgentChatModel
    @ObservedObject var compose: ComposeCoordinator
    let session: MailSession
    let close: () -> Void
    let composeSheet: () -> ComposeSheet

    init(chat: AgentChatModel, compose: ComposeCoordinator, session: MailSession,
         close: @escaping () -> Void, composeSheet: @escaping () -> ComposeSheet) {
        self.chat = chat
        self.compose = compose
        self.session = session
        self.close = close
        self.composeSheet = composeSheet
    }

    /// Compose over this chat. Never while the reader shows: it closes first, then Compose opens.
    private var composeOverChat: Binding<Bool> {
        Binding(get: { compose.isPresented && compose.embeddedStyle == .sheet && chat.presentedSource == nil },
                set: { if !$0, compose.embeddedStyle == .sheet { compose.isPresented = false } })
    }

    /// Keeps toasts above the chat's text field.
    static var noticeBottomInset: CGFloat { 76 }

    var body: some View {
        AgentChatView(model: chat, close: close)
            .sheet(item: $chat.presentedSource, onDismiss: {
                chat.openMailboxAfterSource()
                guard let next = chat.takeComposeAfterSource() else { return }
                Task { await session.openSourceCompose(next) }
            }) { source in
                MobileSourceReaderSheet(reader: chat.makeSourceReader(for: source), session: session)
            }
            .sheet(isPresented: composeOverChat, content: composeSheet)
            // Block, Snooze and their toasts over this chat, unless the reader is up over it.
            .modifier(MobileMailActionPresenting(
                session: session, blockSender: session.blockSender, isTopmost: chat.presentedSource == nil,
                noticeBottomInset: Self.noticeBottomInset
            ))
            .onAppear {
                // iPhone: a row opens over the chat, not in the mailbox under it.
                chat.presentsSourcesOverChat = true
                // A message moved elsewhere while the chat was closed says so.
                Task { await chat.refreshSourceRows() }
            }
    }
}

/// A chat sheet that opens tall enough for the empty chat, its suggestions and its text field,
/// and goes up to full height. Until the chat has been measured it opens at half height. The
/// fit is kept in `fitHeight`, outside the sheet, so it opens at that height the next time.
struct MobileAgentChatFitDetents: ViewModifier {
    @Binding var selection: PresentationDetent
    @Binding var fitHeight: CGFloat

    static func fit(_ height: CGFloat) -> PresentationDetent { height > 0 ? .height(height) : .medium }

    func body(content: Content) -> some View {
        content
            .presentationDetents([Self.fit(fitHeight), .large], selection: $selection)
            .onPreferenceChange(ParleyFittingHeightKey.self) { [selection = $selection, fitHeight = $fitHeight] height in
                MainActor.assumeIsolated {
                    // Zero once the chat has items: the sheet keeps the height it has.
                    guard height > 0, height != fitHeight.wrappedValue else { return }
                    let wasFit = selection.wrappedValue != .large
                    fitHeight.wrappedValue = height
                    if wasFit { selection.wrappedValue = Self.fit(height) }
                }
            }
    }
}
#endif
