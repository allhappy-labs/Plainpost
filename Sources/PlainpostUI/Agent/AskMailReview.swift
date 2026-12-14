import Foundation
import ParleyCore

/// The messages an Ask Mail change would make, as the Mac's mail list shows them for review
/// while its card waits: every one ticked at first; unticked ones stay as they are.
struct AskMailReview: Equatable {
    let confirmationID: String
    /// What the card's button says, e.g. "Mark as read"; the banner says the same.
    let approveTitle: String
    /// The messages still there, in the order the change named them, each once.
    private(set) var rows: [MessageRowModel]
    private(set) var selected: Set<String>
    /// The folder each message was in when the review began, to tell when one has moved.
    let mailboxPaths: [String: String]

    /// `unticked`: messages the user already left out (in Ask Mail's shown list) start unticked.
    init(confirmationID: String, approveTitle: String, rows: [MessageRowModel], mailboxPaths: [String: String] = [:],
         unticked: Set<String> = []) {
        self.confirmationID = confirmationID
        self.approveTitle = approveTitle
        self.rows = rows
        self.mailboxPaths = mailboxPaths
        selected = Set(rows.map(\.id)).subtracting(unticked)
    }

    var selection: ParleyConfirmationSelection { ParleyConfirmationSelection(selected: selected.count, total: rows.count) }

    /// The ticked messages, in row order.
    var orderedSelection: [String] { rows.map(\.id).filter(selected.contains) }

    mutating func toggle(_ id: String) {
        guard rows.contains(where: { $0.id == id }) else { return }
        if selected.contains(id) { selected.remove(id) } else { selected.insert(id) }
    }

    /// Drops the messages that have gone (moved by sync, archived elsewhere) from the list and
    /// the selection.
    mutating func keep(only existing: Set<String>) {
        rows.removeAll { !existing.contains($0.id) }
        selected.formIntersection(existing)
    }

    /// "Ask Mail · 17 emails to mark as read".
    var bannerText: String {
        "Ask Mail · \(rows.count == 1 ? "1 email" : "\(rows.count) emails") to \(approveTitle.lowercased())"
    }
}

/// Messages Ask Mail showed, as the Mac's mail list shows them in place of the folder
/// (Gmail-style) until the user goes back. A change proposed on them turns the list into a review.
struct AskMailShownList: Equatable {
    let title: String
    /// The messages that can still be read, in the order Ask Mail showed them, each once.
    let rows: [MessageRowModel]
    let mailboxPaths: [String: String]
    /// The ticked messages: all at first. "These" in the chat means them.
    private(set) var selected: Set<String>

    init(title: String, rows: [MessageRowModel], mailboxPaths: [String: String]) {
        self.title = title; self.rows = rows; self.mailboxPaths = mailboxPaths
        selected = Set(rows.map(\.id))
    }

    /// The ticked messages, in row order.
    var orderedSelection: [String] { rows.map(\.id).filter(selected.contains) }

    mutating func toggle(_ id: String) {
        guard rows.contains(where: { $0.id == id }) else { return }
        if selected.contains(id) { selected.remove(id) } else { selected.insert(id) }
    }

    /// "Ask Mail · Cleanup candidates · 8 emails".
    var bannerText: String {
        (["Ask Mail"] + (title.isEmpty ? [] : [title]) + [rows.count == 1 ? "1 email" : "\(rows.count) emails"]).joined(separator: " · ")
    }
}

/// The mailbox and folder the mail list showed when a review began, to go back to.
struct AskMailReviewReturn: Equatable {
    let destination: PlainpostDestination
    let rowsSource: FolderRowsModel.Source?
}

/// How the screen changes so a review shows: to All Inboxes from a work area without the mail
/// list (`destination`), and back from the reader to the list (`returnsToList`).
struct AskMailReviewSwitch: Equatable {
    let destination: PlainpostDestination?
    let returnsToList: Bool
}
