import Foundation
import PlainpostCoreBridge
@testable import PlainpostDB
@testable import PlainpostService
import XCTest

/// The service's mail runs on its core only once the store split ran (R4 B1): a blocked or untried split builds no
/// engine, no Node writer and no core channel for the app's writes (`PlainpostServiceComposition.production`).
final class ServiceStoreSplitGateTests: XCTestCase {
    func testTheServicesMailRunsOnTheCoreOnlyOnASplitStore() {
        XCTAssertTrue(PlainpostServiceComposition.mailRunsOnCore(.split(importedRows: 3)))
        XCTAssertTrue(PlainpostServiceComposition.mailRunsOnCore(.alreadySplit))
        XCTAssertFalse(PlainpostServiceComposition.mailRunsOnCore(.notAttempted))
        for block in [
            StoreSplitBlock.importFailed(table: "drafts", reason: "x"), .changedDuringImport(table: "messages"),
            .coreAlreadyLive(table: "core_changes"),
        ] {
            XCTAssertFalse(PlainpostServiceComposition.mailRunsOnCore(.blocked(block)), "\(block)")
        }
    }

    /// The service records what its start found for the app: its split's block, and its core's fault.
    func testTheServiceRecordsItsCoreAndSplitForTheApp() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("service-split-gate-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let path = directory.appendingPathComponent("Plainpost.sqlite").path
        let service = try SQLiteMailStore(path: path)
        try service.migrate(splitsStore: true)
        XCTAssertTrue(PlainpostServiceComposition.mailRunsOnCore(service.storeSplitOutcome))
        try service.recordWriterCoreStart(fault: "the core's file is not a database")
        let app = try SQLiteMailStore(path: path)
        try app.migrate(splitsStore: false)
        XCTAssertEqual(try app.mailStoreStartupReport()?.writerCoreFault, "the core's file is not a database")
    }

    /// A writer store the core can't use (`openStoreUnusable`, R4-F1) is "Mail can't start" with the shared words;
    /// any other open failure as the core gave it.
    func testTheServiceRecordsAnUnusableStoreInWords() {
        let unusable = PlainpostServiceComposition.coreOpenFault(PlainpostCore.CoreError.openFailed(PlainpostCore.openStoreUnusable))
        XCTAssertTrue(unusable.contains("can't be used"), unusable)
        XCTAssertTrue(unusable.contains("pp_core_open -4"), unusable)
        let other = PlainpostServiceComposition.coreOpenFault(PlainpostCore.CoreError.openFailed(-3))
        XCTAssertEqual(other, PlainpostCore.CoreError.openFailed(-3).localizedDescription)
    }
}
