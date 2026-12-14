import Foundation
import PlainpostDB
import PlainpostProtocolTypes

/// One page of a list's conversation rows (core-api-v1 `MailboxRows`, client-runtime B3) and the cursor of the page
/// after it, nil at the list's end. The cursor is opaque: the core's keyset (signed, tied to the query and to the
/// store as of that page), or for a list read in memory (a Sync Node snapshot) an offset. Both apps page every list
/// this way: the Inbox (`InboxProjectionRepository.mailboxPage`) and the Muted and label lists (`FolderRowsModel`).
///
/// A list holds a window of rows: page 1 grown by one page each time it scrolls to its end. "Load more" reads only
/// the page after `next`; a refresh (the mail changed) reads the window again from page 1. A cursor read before a later
/// write is refused (`stale_cursor`), and the window is read again from page 1.
///
/// `older` is the list's older mail (scroll past the window), set on its last page only: the list ends at the
/// device's edge and `LoadOlderMail` brings the next page from the server (`OlderMailPaging`). A load commits mail,
/// so the window's cursor goes stale and the list reads its window again.
struct MailRowsPage: Equatable, Sendable {
    var rows: [MessageRowModel]
    var next: String?
    var older: ListOlderMail? = nil

    static let empty = MailRowsPage(rows: [], next: nil)

    /// Whether an account folder's list groups its mail into conversations: only its Inbox (any ASCII case), as the
    /// All-accounts Inbox does (#120); its split tabs do too. Every other folder lists one row per message (#97).
    static func groupsConversations(folder path: String) -> Bool {
        FolderUnread.folderKey(path) == "INBOX"
    }

    /// The most rows one call reads (`MailboxQuery.limit`'s bound).
    static let callLimit = CoreAPIV1.mailboxQueryLimitMaximum

    /// Whether the core refused a cursor as stale: the store changed since its page, so page 1 is read again.
    static func isStaleCursor(_ error: Error) -> Bool {
        (error as? CoreReadClient.ReadError)?.isStaleCursor == true
    }

    /// The list's first `window` rows: page 1 read `window` rows at a time (at most a call's bound), then followed
    /// through `next` until it holds them or the list ends. A cursor gone stale on the way starts over once.
    static func first(window: Int, read: (_ after: String?, _ limit: Int) throws -> MailRowsPage) throws -> MailRowsPage {
        do {
            return try walk(from: .empty, isFirst: true, window: max(window, 1), read: read)
        } catch where isStaleCursor(error) {
            return try walk(from: .empty, isFirst: true, window: max(window, 1), read: read)
        }
    }

    /// The window grown by `count` rows: only the page after `next` is read. A stale cursor reads the grown window
    /// again from page 1.
    func extended(by count: Int, read: (_ after: String?, _ limit: Int) throws -> MailRowsPage) throws -> MailRowsPage {
        guard next != nil else { return self }
        do {
            return try Self.walk(from: self, isFirst: false, window: rows.count + max(count, 1), read: read)
        } catch where Self.isStaleCursor(error) {
            return try Self.first(window: rows.count + max(count, 1), read: read)
        }
    }

    /// `first(window:read:)` for a list model's async reads (`FolderRowsModel`, on the main actor).
    @MainActor
    static func first(
        window: Int, read: (_ after: String?, _ limit: Int) async throws -> MailRowsPage
    ) async throws -> MailRowsPage {
        do {
            return try await walk(from: .empty, isFirst: true, window: max(window, 1), read: read)
        } catch where isStaleCursor(error) {
            return try await walk(from: .empty, isFirst: true, window: max(window, 1), read: read)
        }
    }

    @MainActor
    func extended(
        by count: Int, read: (_ after: String?, _ limit: Int) async throws -> MailRowsPage
    ) async throws -> MailRowsPage {
        guard next != nil else { return self }
        do {
            return try await Self.walk(from: self, isFirst: false, window: rows.count + max(count, 1), read: read)
        } catch where Self.isStaleCursor(error) {
            return try await Self.first(window: rows.count + max(count, 1), read: read)
        }
    }

    /// Reads pages after `page` until it holds `window` rows or the list ends.
    private static func walk(
        from page: MailRowsPage, isFirst: Bool, window: Int,
        read: (_ after: String?, _ limit: Int) throws -> MailRowsPage
    ) throws -> MailRowsPage {
        var page = page
        var first = isFirst
        while first || (page.rows.count < window && page.next != nil) {
            let more = try read(first ? nil : page.next, min(window - page.rows.count, callLimit))
            page.append(more)
            first = false
        }
        return page
    }

    @MainActor
    private static func walk(
        from page: MailRowsPage, isFirst: Bool, window: Int,
        read: (_ after: String?, _ limit: Int) async throws -> MailRowsPage
    ) async throws -> MailRowsPage {
        var page = page
        var first = isFirst
        while first || (page.rows.count < window && page.next != nil) {
            let more = try await read(first ? nil : page.next, min(window - page.rows.count, callLimit))
            page.append(more)
            first = false
        }
        return page
    }

    /// The page after this one appended; a row already listed isn't listed twice.
    private mutating func append(_ page: MailRowsPage) {
        if rows.isEmpty {
            rows = page.rows
        } else {
            let listed = Set(rows.map(\.id))
            rows += page.rows.filter { !listed.contains($0.id) }
        }
        next = page.next
        older = page.older
    }

    /// A page of a list read whole in memory (a Sync Node snapshot's, a test's): `limit` rows after the offset
    /// `cursor` names. `rows(n)` answers the list's first `n` rows.
    static func offset(after cursor: String?, limit: Int, rows: (Int) throws -> [MessageRowModel]) rethrows -> MailRowsPage {
        let start = cursor.flatMap { $0.hasPrefix(offsetPrefix) ? Int($0.dropFirst(offsetPrefix.count)) : nil } ?? 0
        let end = start + max(limit, 1)
        let read = try rows(end + 1)
        return MailRowsPage(
            rows: Array(read.dropFirst(start).prefix(max(limit, 1))),
            next: read.count > end ? "\(offsetPrefix)\(end)" : nil
        )
    }

    private static let offsetPrefix = "offset:"
}
