#if os(macOS)
import Combine
import SwiftUI

/// Shows Ask Mail's review in place of the mail list (`showsList`) while a change waits for it,
/// or else the messages Ask Mail showed.
struct AskMailReviewHost<Content: View>: View {
    /// Not observed: the chat changes many times a second while it answers, and only its
    /// review concerns the mail column.
    let chat: AgentChatModel
    let showsList: Bool
    let open: (String) -> Void
    @ViewBuilder let content: () -> Content
    @State private var review: AskMailReview?
    @State private var shown: AskMailShownList?

    var body: some View {
        Group {
            if showsList, let review {
                AskMailReviewList(review: review, toggle: chat.toggleReview, open: open, back: chat.cancelReview)
            } else if showsList, let shown {
                AskMailReviewList(shown: shown, toggle: chat.toggleShown, open: open, back: chat.closeShownList)
            } else {
                content()
            }
        }
        .onReceive(chat.$review) { review = $0 }
        .onReceive(chat.$shownList) { shown = $0 }
    }
}

/// What the root view watches for Ask Mail's list in the mail list: a review or shown messages
/// starting or ending, another mailbox or folder
/// chosen (which may decline it), and mail changing (messages filed elsewhere leave it).
struct AskMailReviewObservers: ViewModifier {
    let chat: AgentChatModel
    let destination: PlainpostDestination
    let rowsSource: FolderRowsModel.Source?
    /// Observed here, not by the window around it (#47).
    @ObservedObject var storeChanges: MailStoreChangeMonitor
    /// Ask Mail's list (a review or shown messages) began or ended showing in the mail list.
    let reviewChanged: (Bool) -> Void
    /// Other messages show in Ask Mail's list.
    let shownChanged: () -> Void
    let navigated: () -> Void
    let mailChanged: () -> Void
    @State private var isShowing = false

    func body(content: Content) -> some View {
        content
            .onReceive(chat.$review.combineLatest(chat.$shownList).map { $0 != nil || $1 != nil }.removeDuplicates()) { showing in
                guard showing != isShowing else { return }
                isShowing = showing
                reviewChanged(showing)
            }
            // Other messages, or other ticks: "these" changes for the chat.
            .onReceive(chat.$shownList.map { $0?.orderedSelection }.removeDuplicates().dropFirst()) { _ in shownChanged() }
            .onChange(of: destination) { _, _ in navigated() }
            .onChange(of: rowsSource) { _, _ in navigated() }
            .onChange(of: storeChanges.mailboxRevision) { _, _ in mailChanged() }
    }
}

/// The mail list while Ask Mail's messages show in it: the messages a change would make (a
/// review) or the ones it found, each with a checkbox, under a banner saying what they are.
/// The rows are the mail list's own, without their per-row actions: a change goes through the
/// chat. Unticking a message leaves it out; a row opens its message; Back returns to the mail.
struct AskMailReviewList: View {
    let bannerText: String
    let rows: [MessageRowModel]
    let selected: Set<String>
    let toggle: (String) -> Void
    let open: (String) -> Void
    let back: () -> Void
    let backHint: String
    /// The row's action model; Ask Mail's rows run none, but the row reads its pending state.
    var mailActions = InboxMailActionViewModel.preview()
    /// Whether the rows show if each message is read: not here, where only what to change matters.
    static let showsReadState = false
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset
    @State private var widthClass: MailboxListWidthClass = .wide

    init(review: AskMailReview, toggle: @escaping (String) -> Void, open: @escaping (String) -> Void, back: @escaping () -> Void) {
        bannerText = review.bannerText; rows = review.rows; selected = review.selected
        self.toggle = toggle; self.open = open; self.back = back
        backHint = "Cancels the change and shows your mail again"
    }

    init(shown: AskMailShownList, toggle: @escaping (String) -> Void = { _ in }, open: @escaping (String) -> Void, back: @escaping () -> Void) {
        bannerText = shown.bannerText; rows = shown.rows; selected = shown.selected
        self.toggle = toggle; self.open = open; self.back = back
        backHint = "Shows your mail again"
    }

    func toggleRow(_ id: String) { toggle(id) }
    func openRow(_ id: String) { open(id) }

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 10) {
                Image(systemName: "sparkles").foregroundStyle(PlainpostTokens.Palette.accent)
                Text(bannerText).font(.headline).lineLimit(1)
                Spacer(minLength: 8)
                Button("Back", action: back)
                    .accessibilityHint(Text(backHint))
                    .accessibilityIdentifier("ask-mail.review.back")
            }
            .padding(.horizontal, 20)
            .padding(.vertical, 12)
            .padding(.trailing, overlayInset)
            Divider()
            List {
                ForEach(rows) { row in
                    MailMessageListRow(
                        row: row, selected: false, widthClass: widthClass, mailActions: mailActions,
                        openMessage: openRow, performMessageAction: { _, _ in },
                        check: MailRowCheck(isOn: selected.contains(row.id)) { toggleRow(row.id) },
                        allowsActions: false,
                        showsReadState: Self.showsReadState
                    )
                    .padding(.trailing, overlayInset)
                    .opacity(selected.contains(row.id) ? 1 : 0.55)
                    .accessibilityIdentifier("ask-mail.review.row.\(row.id)")
                }
            }
            // The same width classes as the mail list, so the rows lay out as they do there.
            .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { width in
                widthClass = MailboxListWidthClass.resolve(availableWidth: width - overlayInset)
            }
        }
        .accessibilityIdentifier("ask-mail.review.list")
    }
}
#endif
