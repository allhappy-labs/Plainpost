import SwiftUI

/// What the split Inbox shows instead of rows (spec §4.3): skeleton rows only while an
/// account's first sync runs (a durable per-account latch, `AccountSyncProgress.isFirstSync`),
/// nothing while the list's read is out (switching to an empty split keeps it blank until
/// the read lands, no skeleton flash), else "You're all done". A later sync (Sync now, after
/// Get Me To Zero) never turns an empty split into skeletons.
enum MailListInboxPlaceholder: Equatable {
    case skeleton
    case loading
    case allDone(splitTitle: String)

    /// Nil for any list without split tabs: those keep their own empty states (Done's, Muted's,
    /// "No messages").
    static func resolve(showsSplitTabs: Bool, splitTitle: String, isFirstSync: Bool, isLoading: Bool) -> Self? {
        guard showsSplitTabs else { return nil }
        if isFirstSync { return .skeleton }
        return isLoading ? .loading : .allDone(splitTitle: splitTitle)
    }
}

/// Grey stand-ins for mail rows, shaped like the list's (sender and time, subject, snippet).
/// VoiceOver reads them as one "Loading mail".
struct MailListSkeletonRows: View {
    let count: Int

    init(count: Int = 8) {
        self.count = count
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            ForEach(0..<count, id: \.self) { index in
                row(index)
                Divider().opacity(0.5)
            }
            Spacer(minLength: 0)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("Loading mail")
        .accessibilityIdentifier("mail.list.skeleton")
    }

    /// Widths vary a little from row to row so the column doesn't read as a grid.
    private func row(_ index: Int) -> some View {
        let sender: CGFloat = [120, 96, 140, 110][index % 4]
        let subject: CGFloat = [0.62, 0.48, 0.7, 0.55][index % 4]
        return VStack(alignment: .leading, spacing: 7) {
            HStack {
                bar(width: sender, height: 10)
                Spacer()
                bar(width: 34, height: 8)
            }
            GeometryReader { proxy in
                VStack(alignment: .leading, spacing: 6) {
                    bar(width: proxy.size.width * subject, height: 9)
                    bar(width: proxy.size.width * 0.85, height: 8)
                }
            }
            .frame(height: 23)
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
    }

    private func bar(width: CGFloat, height: CGFloat) -> some View {
        RoundedRectangle(cornerRadius: height / 2)
            .fill(Color.secondary.opacity(0.14))
            .frame(width: width, height: height)
    }
}

/// An empty split: "You're all done", with "Nothing in <Split>" under it. No art.
struct MailListEmptyState: View {
    static let title = "You're all done"

    static func detail(splitTitle: String) -> String { "Nothing in \(splitTitle)" }

    let splitTitle: String

    init(splitTitle: String) {
        self.splitTitle = splitTitle
    }

    var body: some View {
        EmptyState(Self.title, systemImage: "checkmark.circle", message: Self.detail(splitTitle: splitTitle),
                       tint: MailEmptyStateTint.done)
            .accessibilityIdentifier("mail.list.empty")
    }
}
