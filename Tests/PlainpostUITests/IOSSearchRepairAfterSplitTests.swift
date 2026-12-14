import Foundation
import PlainpostCore
import PlainpostCoreTestSupport
import PlainpostDB
@testable import PlainpostIOSRuntime
import XCTest

/// P5-S2a, the iPhone's split path (phase 5 plan, decision 9), as `MobileLocalMailLaunchModel` runs it: the writer
/// core opens and becomes the reader of its file (`IOSCoreMailEngine.installReader`), the phone's migrate splits the
/// old app database into it (ImportPending deletes the `search_repair` marker), and `finishStorageUpdate` submits
/// `RepairSearch` (`submitSearchRepairAfterSplit`). Mail the old projection left unsearchable becomes searchable. On
/// macOS and the iOS simulator.
final class IOSSearchRepairAfterSplitTests: XCTestCase {
    func testThePhonesSplitPathRepairsTheImportedSearchDocuments() async throws {
        let world = try SearchRepairSplitWorld()
        defer { world.close() }
        IOSCoreMailEngine.installReader(on: world.writer)
        let store = try world.writerStore()
        try store.migrate(splitsStore: true)
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        XCTAssertNil(try world.repairMarker(on: store), "ImportPending took the marker with its copy")
        let gapBefore = try await world.search(SearchRepairSplitWorld.gapWord, on: store)
        XCTAssertEqual(gapBefore, [], "the imported document lost its body")

        let repair = try XCTUnwrap(store.submitSearchRepairAfterSplit())
        let outcome = await repair.value
        XCTAssertEqual(outcome, SearchRepairOutcome(done: true, checked: 2, rewritten: 1))
        let gapAfter = try await world.search(SearchRepairSplitWorld.gapWord, on: store)
        let fineAfter = try await world.search(SearchRepairSplitWorld.fineWord, on: store)
        XCTAssertEqual(gapAfter, ["gap"])
        XCTAssertEqual(fineAfter, ["fine"])
        XCTAssertEqual(try world.repairMarker(on: store), "done")

        // A later start finds the store already split: nothing to submit.
        let reopened = try world.writerStore()
        try reopened.migrate(splitsStore: true)
        XCTAssertEqual(reopened.storeSplitOutcome, .alreadySplit)
        XCTAssertNil(reopened.submitSearchRepairAfterSplit())
    }
}
