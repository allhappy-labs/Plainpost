import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
@testable import PlainpostIOSRuntime
import PlainpostProtocolTypes
import XCTest

/// P5-r0b, the iPhone's host install (phase 5 plan, decision 5): the phone reads the moved tables through its
/// writer core. `IOSCoreMailEngine.installReader` installs it for the core's file as soon as the core opens
/// (`MobileLocalMailLaunchModel.startWriterCore`, before launch routing's first read), and the engine installs it
/// again, so every store on the file, read-only ones included, reads a message through that core. On macOS and
/// the iOS simulator.
final class IOSCoreReadInstallTests: XCTestCase {
    private var world: CoreReadInstallWorld!

    override func setUpWithError() throws {
        world = try CoreReadInstallWorld()
    }

    override func tearDown() {
        world?.close()
        world = nil
    }

    func testThePhonesWriterCoreReadsForEveryStoreFromItsOpen() throws {
        let store = try world.store()
        XCTAssertFalse(store.coreStoreSeeding, "the production attach")
        XCTAssertNil(world.installedReader())
        IOSCoreMailEngine.installReader(on: world.writer)
        XCTAssertTrue(CoreMailStoreReader.isInstalled(on: world.writer))
        XCTAssertTrue((store.coreMailReader as? CoreMailStoreReader)?.core === world.writer, "the writer core, not a test reader")
        XCTAssertEqual(try world.readMessage(through: store).map(\.subject), [CoreReadInstallWorld.subject])
        let badge = try world.store(readOnly: true)
        XCTAssertEqual(try world.readMessage(through: badge).map(\.subject), [CoreReadInstallWorld.subject])
    }

    func testThePhonesEngineInstallsItsCoreAsTheReader() async throws {
        let engine = IOSCoreMailEngine(core: world.writer)
        defer { withExtendedLifetime(engine) {} }
        XCTAssertTrue(CoreMailStoreReader.isInstalled(on: world.writer))
        XCTAssertEqual(try world.readMessage(through: try world.store()).map(\.subject), [CoreReadInstallWorld.subject])
        // A submit (a long read's path, decision 3) answers from the same core.
        let reads = try world.store().coreReads()
        guard case .messageAccountResult(let result) = try await reads.submit(.messageAccount(.init(
            messageID: CoreReadInstallWorld.messageID.rawValue))) else { return XCTFail("not a MessageAccount result") }
        XCTAssertEqual(result.accountID, CoreReadInstallWorld.accountID.rawValue)
    }
}
