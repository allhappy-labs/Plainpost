import Foundation
import PlainpostCore
import PlainpostCoreTestSupport
import PlainpostDB
@testable import PlainpostService
import XCTest

/// P5-S2a, the Mac's split path (phase 5 plan, decision 9): the service's migrate splits an old app database into
/// the core's file (ImportPending deletes the `search_repair` marker with its copy), `installCoreReader` makes the
/// writer core the store's reader, and `repairSearchAfterSplit` (the next line of `production`) has the core
/// recompute the imported search documents. Mail the old projection left unsearchable becomes searchable.
final class ServiceSearchRepairAfterSplitTests: XCTestCase {
    func testTheServicesSplitPathRepairsTheImportedSearchDocuments() async throws {
        let world = try SearchRepairSplitWorld()
        defer { world.close() }
        let store = try world.writerStore()
        try store.migrate(splitsStore: true)
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        XCTAssertTrue(PlainpostServiceComposition.mailRunsOnCore(store.storeSplitOutcome))
        XCTAssertNil(try world.repairMarker(on: store), "ImportPending took the marker with its copy")

        PlainpostServiceComposition.installCoreReader(world.writer)
        let fineBefore = try await world.search(SearchRepairSplitWorld.fineWord, on: store)
        let gapBefore = try await world.search(SearchRepairSplitWorld.gapWord, on: store)
        XCTAssertEqual(fineBefore, ["fine"])
        XCTAssertEqual(gapBefore, [], "the imported document lost its body")

        let repair = try XCTUnwrap(PlainpostServiceComposition.repairSearchAfterSplit(store, core: world.writer))
        let outcome = await repair.value
        XCTAssertEqual(outcome, SearchRepairOutcome(done: true, checked: 2, rewritten: 1))
        let gapAfter = try await world.search(SearchRepairSplitWorld.gapWord, on: store)
        XCTAssertEqual(gapAfter, ["gap"])
        XCTAssertEqual(try world.repairMarker(on: store), "done")

        XCTAssertNil(PlainpostServiceComposition.repairSearchAfterSplit(store, core: nil), "no core: its mail doesn't run")
        let again = await store.submitSearchRepairAfterSplit()?.value
        XCTAssertEqual(again, SearchRepairOutcome(done: true, checked: 0, rewritten: 0), "a repaired file needs no pass")
    }
}
