import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI

/// The hint strip's status line while mail syncs, and the split Inbox's empty and first-sync
/// states (spec §4.3).
final class InboxStatusLineTests: XCTestCase {
    private static let us = Locale(identifier: "en_US")

    private func sync(_ id: String, _ progress: MailActivityProgress? = nil) -> MailActivity {
        MailActivity(id: id, kind: .sync, title: "Syncing \(id)", detail: nil, fraction: nil, retry: false, progress: progress)
    }

    /// Unrelated syncs are never summed into one number: the first that counts speaks.
    func testStatusNeverSumsUnrelatedProgress() {
        let activities = [
            sync("a", MailActivityProgress(completed: 1_000, total: 8_000)),
            sync("b", MailActivityProgress(completed: 240, total: 300)),
            sync("c"),
        ]
        XCTAssertEqual(InboxStatusLine.text(activities: activities, locale: Self.us), "Updating 1,000 of 8,000")
    }

    /// A sync that says what it does, by mailbox, wins over counts.
    func testStatusNamesTheWork() {
        var named = sync("b", MailActivityProgress(completed: 200, total: 808))
        named.statusLine = "Downloading Sent Mail · 200 of 808"
        let activities = [sync("a", MailActivityProgress(completed: 1, total: 2)), named]
        XCTAssertEqual(InboxStatusLine.text(activities: activities, locale: Self.us), "Downloading Sent Mail · 200 of 808")
    }

    /// A routine check or a small catch-up is the header's indicator alone: no line on either app.
    func testRoutineSyncsAreNoLine() {
        var checking = sync("c")
        checking.statusLine = "Checking Inbox…"
        var small = sync("s", MailActivityProgress(completed: 3, total: 15))
        small.statusLine = "Downloading Sent Mail · 3 of 15"
        for activities in [[checking], [small], [checking, small], [sync("a")]] {
            XCTAssertNil(InboxStatusLine.phoneText(bulkCommit: nil, activities: activities))
            XCTAssertNil(InboxStatusLine.macText(bulkCommit: nil, activities: activities, fallback: nil))
        }
        XCTAssertEqual(InboxStatusLine.text(activities: [checking]), "Checking Inbox…", "it is still the indicator's label")
    }

    /// A long sync keeps its line: an account's first sync, a history backfill, or a big download.
    func testLongSyncsKeepTheirLine() {
        var big = sync("b", MailActivityProgress(completed: 200, total: 808))
        big.statusLine = "Downloading Sent Mail · 200 of 808"
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: nil, activities: [big]), "Downloading Sent Mail · 200 of 808")
        var history = sync("h", MailActivityProgress(completed: 10, total: 90))
        history.isHistory = true
        history.statusLine = "Downloading Archive history · 10 of 90"
        XCTAssertEqual(InboxStatusLine.macText(bulkCommit: nil, activities: [history], fallback: nil), "Downloading Archive history · 10 of 90")
        var first = sync("f", MailActivityProgress(completed: 4, total: 40))
        first.isFirstSync = true
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: nil, activities: [first], locale: Self.us), "Updating 4 of 40")
        var firstUncounted = sync("u")
        firstUncounted.isFirstSync = true
        XCTAssertNil(InboxStatusLine.phoneText(bulkCommit: nil, activities: [firstUncounted]), "a long sync with nothing to count is the indicator")
        var checking = sync("c")
        checking.statusLine = "Checking Inbox…"
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: nil, activities: [checking, big]), "Downloading Sent Mail · 200 of 808",
                       "a routine check never speaks over a long sync")
    }

    /// The header indicator: a sync, then a send going out, then a change waiting to leave.
    func testSyncIndicator() {
        var checking = sync("c")
        checking.statusLine = "Checking Inbox…"
        XCTAssertEqual(MailSyncIndicator.resolve(activities: [checking], sending: true, waitingToSync: "Waiting to sync"),
                       MailSyncIndicator(kind: .working, label: "Checking Inbox…"))
        XCTAssertEqual(MailSyncIndicator.resolve(activities: [], sending: true, waitingToSync: "Waiting to sync"),
                       MailSyncIndicator(kind: .working, label: "Sending…"))
        XCTAssertEqual(MailSyncIndicator.resolve(activities: [], sending: false, waitingToSync: "Waiting to sync"),
                       MailSyncIndicator(kind: .waiting, label: "Waiting to sync"))
        XCTAssertNil(MailSyncIndicator.resolve(activities: [], sending: false, waitingToSync: nil))
        let failure = MailActivity(id: "f", kind: .syncFailure, title: "Couldn't sync", detail: nil, fraction: nil, retry: true)
        XCTAssertNil(MailSyncIndicator.resolve(activities: [failure], sending: false, waitingToSync: nil), "a failure is its own row, not a spinner")
    }

    /// The waiting clock takes the spinner's size, whatever the text size: it used to follow the footnote font and
    /// stood out larger than the spinner it replaces.
    @MainActor
    func testWaitingGlyphIsTheSpinnersSize() throws {
        for size in [DynamicTypeSize.large, .accessibility5] {
            let renderer = ImageRenderer(content: MailSyncWaitingGlyph().padding(10).environment(\.dynamicTypeSize, size))
            renderer.scale = 4
            let image = try XCTUnwrap(renderer.cgImage)
            let drawn = try XCTUnwrap(Self.drawnBounds(image), "nothing drawn at \(size)")
            let side = MailSyncIndicatorView.glyphSide
            XCTAssertLessThanOrEqual(drawn.width / 4, side + 0.5, "width at \(size)")
            XCTAssertLessThanOrEqual(drawn.height / 4, side + 0.5, "height at \(size)")
            XCTAssertGreaterThanOrEqual(max(drawn.width, drawn.height) / 4, side - 1.5, "fills the spinner's size at \(size)")
        }
    }

    /// The box around an image's visible pixels, in pixels.
    private static func drawnBounds(_ image: CGImage) -> CGRect? {
        let width = image.width, height = image.height
        var pixels = [UInt8](repeating: 0, count: width * height * 4)
        guard let context = CGContext(
            data: &pixels, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
            space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else { return nil }
        context.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))
        var minX = width, minY = height, maxX = -1, maxY = -1
        for y in 0..<height {
            for x in 0..<width where pixels[(y * width + x) * 4 + 3] > 40 {
                minX = min(minX, x); maxX = max(maxX, x); minY = min(minY, y); maxY = max(maxY, y)
            }
        }
        guard maxX >= minX else { return nil }
        return CGRect(x: minX, y: minY, width: maxX - minX + 1, height: maxY - minY + 1)
    }

    func testStatusWithoutCountsSaysUpdating() {
        XCTAssertEqual(InboxStatusLine.text(activities: [sync("a")]), "Updating…")
        // A count of nothing yet says nothing either.
        XCTAssertEqual(InboxStatusLine.text(activities: [sync("a", MailActivityProgress(completed: 0, total: 0))]), "Updating…")
    }

    /// The line above the pill (and the Mac's strip): a large Done committing, else a long sync; a
    /// sync without counts says nothing there.
    func testStatusLineWhileCommitting() {
        let counted = sync("a", MailActivityProgress(completed: 1_000, total: 4_000))
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: "Marking 60 Done…", activities: [counted]), "Marking 60 Done…")
        XCTAssertEqual(InboxStatusLine.phoneText(bulkCommit: nil, activities: [counted], locale: Self.us), "Updating 1,000 of 4,000")
        XCTAssertNil(InboxStatusLine.phoneText(bulkCommit: nil, activities: [sync("a")]))
        XCTAssertNil(InboxStatusLine.phoneText(bulkCommit: nil, activities: []))
    }

    func testNoSyncNoStatus() {
        XCTAssertNil(InboxStatusLine.text(activities: []))
        let others = [
            MailActivity(id: "smart", kind: .smartInbox, title: "Sorting Smart Inbox", detail: "12 left", fraction: 0.5, retry: false),
            MailActivity(id: "sync-failure", kind: .syncFailure, title: "Couldn't sync", detail: "Offline", fraction: nil, retry: true),
        ]
        XCTAssertNil(InboxStatusLine.text(activities: others))
    }

    /// The Mac's own sync carries the account sync's counted progress, as Settings words it.
    @MainActor
    func testSyncActivityCarriesCountedProgress() {
        func activity(_ progress: IMAPSyncProgress?) -> MailActivity? {
            MailActivityCoordinator.activities(
                smartInbox: nil, syncState: .idle, isSyncing: true, syncProgress: progress
            ).first { $0.kind == .sync }
        }
        XCTAssertEqual(activity(.downloading(completed: 10, total: 40))?.progress, MailActivityProgress(completed: 10, total: 40))
        XCTAssertEqual(
            activity(.syncingMailbox(path: "INBOX", phase: "headers", completed: 3, total: 9))?.progress,
            MailActivityProgress(completed: 3, total: 9)
        )
        XCTAssertNil(activity(.connecting)?.progress)
        XCTAssertNil(activity(nil)?.progress)
        XCTAssertEqual(InboxStatusLine.text(activities: [activity(.downloading(completed: 1_240, total: 8_300))!], locale: Self.us),
                       "Updating 1,240 of 8,300")
    }

    func testEmptySplitCopy() {
        XCTAssertEqual(MailListEmptyState.title, "You're all done")
        XCTAssertEqual(MailListEmptyState.detail(splitTitle: "Newsletters"), "Nothing in Newsletters")
    }

    func testSkeletonWhileFirstSyncRuns() {
        XCTAssertEqual(MailListInboxPlaceholder.resolve(showsSplitTabs: true, splitTitle: "Important", isFirstSync: true, isLoading: false),
                       .skeleton)
        XCTAssertEqual(MailListInboxPlaceholder.resolve(showsSplitTabs: true, splitTitle: "Important", isFirstSync: true, isLoading: true),
                       .skeleton)
        XCTAssertEqual(MailListInboxPlaceholder.resolve(showsSplitTabs: true, splitTitle: "Important", isFirstSync: false, isLoading: true),
                       .loading, "switching to an empty split: blank until the read lands, no skeleton flash")
        XCTAssertEqual(MailListInboxPlaceholder.resolve(showsSplitTabs: true, splitTitle: "Newsletters", isFirstSync: false, isLoading: false),
                       .allDone(splitTitle: "Newsletters"))
    }

    func testOtherMailboxesKeepTheirEmptyStates() throws {
        XCTAssertNil(MailListInboxPlaceholder.resolve(showsSplitTabs: false, splitTitle: "Important", isFirstSync: true, isLoading: false))
        XCTAssertNil(MailListInboxPlaceholder.resolve(showsSplitTabs: false, splitTitle: "Important", isFirstSync: false, isLoading: false))
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("emptyState: mailbox.showsDone ? PlainpostDestination.archive.utilityState"),
                      "the Done view keeps Done's empty state")
        XCTAssertTrue(root.contains(": mailbox.showsMuted ? MutedView.emptyState"))
        XCTAssertTrue(root.contains("inboxPlaceholder: inboxListPlaceholder"))
        XCTAssertTrue(root.contains("isFirstSync: activity.activities.contains { $0.isFirstSync && session.inboxScopeIncludes($0.accountID) }"),
                      "first sync is the per-account latch, not an empty Inbox")
    }

    /// Both apps render `MailSyncIndicatorView` in their mail list headers, including Drafts / Not Sent,
    /// and route older-mail footers through the shared `MailListOlderMail`.
    func testMacAndIPhoneHeaderAndOlderMailParity() throws {
        let uiRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI")
        let macRoot = try String(contentsOf: uiRoot.appendingPathComponent("PlainpostRootView.swift"), encoding: .utf8)
        let mobileList = try String(contentsOf: uiRoot.appendingPathComponent("Mobile/MobileMailboxListScreen.swift"), encoding: .utf8)
        let mobileDrafts = try String(contentsOf: uiRoot.appendingPathComponent("Mobile/MobileSavedDraftsScreen.swift"), encoding: .utf8)

        XCTAssertTrue(macRoot.contains("MailSyncIndicatorView("), "Mac mailListHeader renders the sync indicator")
        XCTAssertTrue(mobileList.contains("MailSyncIndicatorView("), "iPhone mail list renders the sync indicator")
        XCTAssertTrue(mobileDrafts.contains("MailSyncIndicatorView("), "iPhone Drafts / Not Sent renders the sync indicator")
        XCTAssertTrue(macRoot.contains("MailListOlderMail("), "Mac routes older mail through the shared MailListOlderMail")
        XCTAssertTrue(mobileList.contains("MailListOlderMail("), "iPhone routes older mail through the shared MailListOlderMail")
    }
}
