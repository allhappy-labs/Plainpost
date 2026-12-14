import XCTest
@testable import PlainpostUI

/// The alert's stand-in: counts what the announcer asked for.
@MainActor
final class RecordingLockedVaultNotice: PlainpostLockedVaultNoticing {
    private(set) var posts = 0
    private(set) var removals = 0
    func post() { posts += 1 }
    func remove() { removals += 1 }
}

@MainActor
final class PlainpostLockedVaultAnnouncerTests: XCTestCase {
    func testALockNobodyAskedForIsAnnouncedOncePerLockedStretch() {
        let notice = RecordingLockedVaultNotice()
        let announcer = PlainpostLockedVaultAnnouncer(notice: notice, isApplicationActive: { false })

        announcer.foundLocked(askedFor: false)
        announcer.foundLocked(askedFor: false) // the next re-check finds it locked still
        XCTAssertEqual(notice.posts, 1)

        announcer.foundOpen()
        XCTAssertEqual(notice.removals, 1)

        announcer.foundLocked(askedFor: false) // the service restarted again
        XCTAssertEqual(notice.posts, 2)
    }

    func testALockThePersonAskedForIsNotAnnounced() {
        let notice = RecordingLockedVaultNotice()
        let announcer = PlainpostLockedVaultAnnouncer(notice: notice, isApplicationActive: { false })
        announcer.foundLocked(askedFor: true)
        XCTAssertEqual(notice.posts, 0)
    }

    func testNothingIsAnnouncedWhileTheAppIsInFront() {
        let notice = RecordingLockedVaultNotice()
        var active = true
        let announcer = PlainpostLockedVaultAnnouncer(notice: notice, isApplicationActive: { active })
        announcer.foundLocked(askedFor: false)
        XCTAssertEqual(notice.posts, 0, "the window shows the unlock screen")

        // Still locked when the person has gone elsewhere: the next re-check says so.
        active = false
        announcer.foundLocked(askedFor: false)
        XCTAssertEqual(notice.posts, 1)
    }

    func testATapOnTheAlertUnlocksAndOtherCategoriesAreLeftAlone() {
        var unlocks = 0
        PlainpostLockedVaultNoticeTap.unlock = { unlocks += 1 }
        defer { PlainpostLockedVaultNoticeTap.unlock = nil }

        XCTAssertFalse(PlainpostLockedVaultNoticeTap.handle(categoryIdentifier: "PLAINPOST_SERVICE"))
        XCTAssertEqual(unlocks, 0)
        XCTAssertTrue(PlainpostLockedVaultNoticeTap.handle(categoryIdentifier: PlainpostLockedVaultNotice.categoryIdentifier))
        XCTAssertEqual(unlocks, 1)
    }
}
