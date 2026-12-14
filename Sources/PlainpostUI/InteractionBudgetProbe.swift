#if DEBUG
import Foundation
import os
import PlainpostCore
#if os(macOS)
import AppKit
#elseif os(iOS)
import UIKit
#endif

/// `PLAINPOST_PERF_INTERACTIONS=1` (DEBUG fixtures only): once the mail list shows, drives the §7.1 interactions
/// through the same shared controllers a tap, a key or a gesture reaches, so their `InteractionSignposts` intervals
/// fire as they do for a user, then logs `interaction_probe done`. `Scripts/measure-interaction-budgets.sh` runs it
/// on the seeded Mac app and the iPhone simulator and reads the intervals back. One driver for both apps; only the
/// scroll step and showing search are per shell.
///
/// In order: archive the top row and Undo it (`PLAINPOST_PERF_ROUNDS`, default 5), open and close conversations,
/// load more pages (`PLAINPOST_PERF_LOAD_MORE_PAGES`, default 8), scroll the list down and back in steps of a
/// quarter of its height until it ends (`PLAINPOST_PERF_SCROLL_STEPS`, at most 120), then type queries into search
/// a key every 120 ms (`PLAINPOST_PERF_SEARCH_QUERIES`, comma-separated; by default a word from each of the first
/// rows' subjects, so each finds mail). Search goes last: on the iPhone it leaves
/// the list.
@MainActor
enum InteractionBudgetProbe {
    static let environmentKey = "PLAINPOST_PERF_INTERACTIONS"
    /// Posted for the shell to show search (the iPhone's tab); the Mac shows it through `SearchController.present`.
    static let showSearchNotification = Notification.Name("com.plainpost.performance.probe.showSearch")
    private static let logger = Logger(subsystem: InteractionSignposts.subsystem, category: InteractionSignposts.category)

    /// `PLAINPOST_PERF_ARCHIVE_ONE=1`: the relaunch check of a store-first change (client-runtime A5), on both apps.
    /// Once the list shows, archives its first row (of `PLAINPOST_PERF_ARCHIVE_ACCOUNT`'s, when set) and logs
    /// `interaction_probe archived <id>` (at error level, so the log keeps it), with no Undo; `PLAINPOST_PERF_ARCHIVE_ID`
    /// names the message instead; the script then quits the app inside the undo window and
    /// reads the store, relaunches it and reads again.
    static let archiveOneEnvironmentKey = "PLAINPOST_PERF_ARCHIVE_ONE"

    static func runIfRequested(_ session: MailSession) async {
        let environment = ProcessInfo.processInfo.environment
        if environment[archiveOneEnvironmentKey] == "1" {
            await archiveOne(session, account: environment["PLAINPOST_PERF_ARCHIVE_ACCOUNT"],
                             messageID: environment["PLAINPOST_PERF_ARCHIVE_ID"])
            return
        }
        guard environment[environmentKey] == "1" else { return }
        let rounds = environment["PLAINPOST_PERF_ROUNDS"].flatMap(Int.init) ?? 5
        let pages = environment["PLAINPOST_PERF_LOAD_MORE_PAGES"].flatMap(Int.init) ?? 8
        let scrollSteps = environment["PLAINPOST_PERF_SCROLL_STEPS"].flatMap(Int.init) ?? 120
        let queries = environment["PLAINPOST_PERF_SEARCH_QUERIES"]?.split(separator: ",").map(String.init)
        do {
            try await run(session, rounds: rounds, pages: pages, scrollSteps: scrollSteps, queries: queries)
            logger.info("interaction_probe done")
        } catch {
            logger.error("interaction_probe failed \(String(describing: error), privacy: .public)")
        }
    }

    private static func archiveOne(_ session: MailSession, account: String?, messageID: String?) async {
        let snapshot = session.inboxSnapshot
        if let messageID {
            // A named message (`PLAINPOST_PERF_ARCHIVE_ID`), wherever the list shows it, once the list has read.
            try? await waitUntil(timeout: .seconds(180)) { snapshot.hasRefreshed }
            session.actions.perform(.archive, messageID: messageID, shownIn: "INBOX")
            await session.actions.waitForStartedActions()
            logger.error("interaction_probe archived \(messageID, privacy: .public)")
            return
        }
        do {
            try await waitUntil(timeout: .seconds(180)) {
                snapshot.hasRefreshed && snapshot.model.classicRows.contains { row in
                    account == nil || session.menuAccount(forMessageID: row.id)?.id.rawValue == account
                }
            }
            guard let row = snapshot.model.classicRows.first(where: { row in
                account == nil || session.menuAccount(forMessageID: row.id)?.id.rawValue == account
            }) else { throw ProbeError(description: "no row to archive") }
            session.actions.perform(.archive, messageID: row.id)
            await session.actions.waitForStartedActions()
            logger.error("interaction_probe archived \(row.id, privacy: .public)")
        } catch {
            logger.error("interaction_probe failed \(String(describing: error), privacy: .public)")
        }
    }

    private struct ProbeError: Error, CustomStringConvertible {
        let description: String
    }

    private static func run(_ session: MailSession, rounds: Int, pages: Int, scrollSteps: Int, queries: [String]?) async throws {
        let snapshot = session.inboxSnapshot
        logger.info("interaction_probe start")
        try await waitUntil(timeout: .seconds(180)) { snapshot.hasRefreshed && !snapshot.model.classicRows.isEmpty }
        // Launch work (the first replay, avatars, counts, Smart Inbox) settles first.
        try await Task.sleep(for: .seconds(4))

        logger.info("interaction_probe phase=archive-undo rows=\(snapshot.model.classicRows.count, privacy: .public)")
        for _ in 0..<rounds {
            guard let row = snapshot.model.classicRows.first else { throw ProbeError(description: "no row to archive") }
            session.actions.perform(.archive, messageID: row.id)
            try await Task.sleep(for: .milliseconds(700))
            session.actions.undo()
            try await Task.sleep(for: .milliseconds(1200))
        }
        // Nothing to commit: each archive and its undo are in the core already.
        await session.actions.waitForStartedActions()

        logger.info("interaction_probe phase=open")
        for index in 0..<rounds {
            let rows = snapshot.model.classicRows
            guard rows.count > index + 1 else { break }
            session.openMailboxMessage(rows[index + 1].id, destination: .allInboxes, from: session.mailbox.currentListContext())
            try await Task.sleep(for: .milliseconds(1200))
            session.mailbox.returnToList()
            try await Task.sleep(for: .milliseconds(800))
        }

        logger.info("interaction_probe phase=load-more")
        for _ in 0..<pages {
            guard snapshot.model.hasMoreRows else { break }
            await snapshot.loadMore(selectedMessageID: nil)
            try await Task.sleep(for: .milliseconds(400))
        }

        logger.info("interaction_probe phase=scroll rows=\(snapshot.model.classicRows.count, privacy: .public)")
        try await Task.sleep(for: .seconds(1))
        try await scroll(steps: scrollSteps)

        logger.info("interaction_probe phase=search")
        #if os(macOS)
        session.search.present(query: nil)
        #else
        NotificationCenter.default.post(name: showSearchNotification, object: nil)
        #endif
        try await Task.sleep(for: .seconds(1))
        let search = session.search.search
        for query in queries ?? searchWords(in: snapshot.model.classicRows, count: rounds) {
            search.query = ""
            try await Task.sleep(for: .milliseconds(500))
            for length in 1...query.count {
                search.query = String(query.prefix(length))
                try await Task.sleep(for: .milliseconds(120))
            }
            try await Task.sleep(for: .seconds(2))
        }
    }

    /// Words the mail shown has, so each search finds something: the first long word of each row's subject.
    private static func searchWords(in rows: [MessageRowModel], count: Int) -> [String] {
        var words: [String] = []
        for row in rows {
            guard let word = row.subject.split(whereSeparator: { !$0.isLetter }).first(where: { $0.count >= 5 })
                .map({ String($0).lowercased() }), !words.contains(word) else { continue }
            words.append(word)
            if words.count == count { break }
        }
        return words.isEmpty ? ["mail"] : words
    }

    private static func waitUntil(timeout: Duration, _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while !condition() {
            guard ContinuousClock.now < deadline else { throw ProbeError(description: "timed out waiting for the mail list") }
            try await Task.sleep(for: .milliseconds(50))
        }
    }

    /// Down the list and back, a quarter of its visible height a step: each step one `ScrollStep` interval, from
    /// moving the content until the rows it brings in are laid out and committed. The next step starts a frame later.
    private static func scroll(steps: Int) async throws {
        guard let list = MailListScroller.find() else { throw ProbeError(description: "no mail list to scroll") }
        let stride = max(1, list.visibleHeight / 4)
        var index = 0
        func step(to offset: CGFloat) async throws {
            let step = InteractionSignposts.begin(.scrollStep, "step=\(index)")
            list.scroll(to: offset)
            InteractionSignposts.endAfterCommit(step)
            index += 1
            try await Task.sleep(for: .milliseconds(12))
        }
        // Down until the list ends (its height is re-read each step: rows lay out as they come in), then back up.
        var visited: [CGFloat] = []
        var offset: CGFloat = 0
        while visited.count < max(1, steps / 2), offset + stride <= list.maximumOffset {
            offset += stride
            visited.append(offset)
            try await step(to: offset)
        }
        for offset in visited.reversed().dropFirst() + [0] { try await step(to: offset) }
    }
}

/// The platform list's scroll view, found in the window: the Mac's mail table (`mailbox.list`), the iPhone's tallest
/// scrolling collection.
@MainActor
private struct MailListScroller {
    #if os(macOS)
    let view: NSScrollView

    static func find() -> MailListScroller? {
        for window in NSApp.windows where window.isVisible {
            if let table = table(in: window.contentView), let scroll = table.enclosingScrollView { return MailListScroller(view: scroll) }
        }
        return nil
    }

    private static func table(in view: NSView?) -> NSTableView? {
        guard let view else { return nil }
        if let table = view as? NSTableView, table.accessibilityIdentifier() == "mailbox.list" { return table }
        for subview in view.subviews {
            if let found = table(in: subview) { return found }
        }
        return nil
    }

    var visibleHeight: CGFloat { view.contentView.bounds.height }
    var maximumOffset: CGFloat { max(0, (view.documentView?.frame.height ?? 0) - visibleHeight) }

    func scroll(to offset: CGFloat) {
        view.contentView.scroll(to: NSPoint(x: view.contentView.bounds.origin.x, y: offset))
        view.reflectScrolledClipView(view.contentView)
    }
    #elseif os(iOS)
    let view: UIScrollView

    static func find() -> MailListScroller? {
        let windows = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.flatMap(\.windows)
        let candidates = windows.filter { !$0.isHidden }.flatMap { scrollViews(in: $0) }
        return candidates.max { $0.contentSize.height < $1.contentSize.height }.map(MailListScroller.init)
    }

    private static func scrollViews(in view: UIView) -> [UIScrollView] {
        var found: [UIScrollView] = []
        if let scroll = view as? UIScrollView, scroll.isScrollEnabled, scroll.contentSize.height > scroll.bounds.height * 2 {
            found.append(scroll)
        }
        for subview in view.subviews { found += scrollViews(in: subview) }
        return found
    }

    var visibleHeight: CGFloat { view.bounds.height }
    var maximumOffset: CGFloat { max(0, view.contentSize.height - view.bounds.height + view.adjustedContentInset.bottom) }

    func scroll(to offset: CGFloat) {
        view.setContentOffset(CGPoint(x: view.contentOffset.x, y: offset - view.adjustedContentInset.top), animated: false)
    }
    #endif
}
#endif
