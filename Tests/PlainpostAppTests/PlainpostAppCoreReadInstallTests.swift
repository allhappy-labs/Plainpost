import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
import XCTest
@testable import PlainpostApp
import PlainpostProtocolTypes

/// P5-r0b, the Mac app's and the DEBUG seeded app's host installs (phase 5 plan, decisions 4 and 5).
@MainActor
final class PlainpostAppCoreReadInstallTests: XCTestCase {
    /// The Mac app's reader core of the service's file answers every store's reads, in the app process
    /// (`PlainpostAppCore.start` and `startSeeded` install it); its lists read through it too (P4-f2).
    func testTheAppsReaderCoreReadsForEveryStoreOnTheServicesFile() throws {
        let world = try CoreReadInstallWorld()
        defer { world.close() }
        let reader = try PlainpostCore(configuration: .init(dataDirectory: world.coreDirectory, role: .reader))
        defer { reader.close() }
        PlainpostAppCore.installReader(reader)
        XCTAssertTrue(CoreMailStoreReader.isInstalled(on: reader))
        let store = try world.store()
        XCTAssertTrue((store.coreMailReader as? CoreMailStoreReader)?.core === reader, "the app's reader core, not a test reader")
        XCTAssertEqual(try world.readMessage(through: store).map(\.subject), [CoreReadInstallWorld.subject])
        XCTAssertNotNil(store.coreReadTransport, "the runtime's lists read through it too")
    }

    /// A reader core that didn't open installs nothing: a read of a moved table then refuses (`noCoreReader`).
    func testWithoutItsReaderCoreTheAppInstallsNoReader() throws {
        let world = try CoreReadInstallWorld()
        defer { world.close() }
        PlainpostAppCore.installReader(nil)
        XCTAssertNil(world.installedReader())
    }

    /// The seeded app's seed reads the moved tables through the writer core it seeds with, and leaves no reader
    /// behind when that core closes (`PlainpostAppCore.startSeeded` installs the app's own next).
    func testTheSeededStoresSeedReadsThroughItsWriterCore() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("seeded-read-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let databaseURL = directory.appendingPathComponent("Plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: databaseURL)
        var readDuringSeed: AccountID?
        var seedCoreReads = false
        try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: Date(timeIntervalSince1970: 1_793_000_000)) {
            try DebugSeededMailFixture.seed(databaseURL: $0, now: $1)
            let store = try SQLiteMailStore(path: $0.path)
            seedCoreReads = CoreMailStoreReaders.installedReader(forCoreFile: coreFile.path) is CoreMailStoreReader
            readDuringSeed = try store.coreReads().messageAccount(MessageID("seeded-personal-brief"))
        }
        XCTAssertTrue(seedCoreReads, "the seeding writer core is the reader while the seed runs")
        XCTAssertEqual(readDuringSeed, DebugSeededMailFixture.personalAccountID)
        XCTAssertNil(CoreMailStoreReaders.installedReader(forCoreFile: coreFile.path), "its reader goes with its core")
    }
}
