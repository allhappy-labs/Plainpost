import Foundation
import PlainpostCLI
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
import XCTest
@testable import plainpost
import PlainpostProtocolTypes

/// P5-r0b, the CLI's host install (phase 5 plan, decision 5): on an installed store the `plainpost` executable's
/// hook installs the service's writer over the CLI's core channel and a reader core of the CLI's own, before the
/// CLI opens the store (`PlainpostCLIExecutable.installCoreHooks`).
final class CLICoreReadInstallTests: XCTestCase {
    func testTheCLIReadsAnInstalledStoreThroughAReaderCoreOfItsOwn() throws {
        let world = try CoreReadInstallWorld()
        defer { world.close() }
        let previous = PlainpostCLI.coreWriterInstaller
        defer { PlainpostCLI.coreWriterInstaller = previous }
        PlainpostCLIExecutable.installCoreHooks()
        let install = try XCTUnwrap(PlainpostCLI.coreWriterInstaller)
        install(world.coreDirectory)

        let reader = try XCTUnwrap(world.installedReader() as? CoreMailStoreReader)
        XCTAssertFalse(reader.core === world.writer, "the CLI's own core, not the service's")
        XCTAssertEqual(reader.core.configuration.role, .reader)
        let store = try world.store()
        XCTAssertNotNil(store.coreMailWriter, "its writes go to the service's writer core")
        XCTAssertTrue((store.coreMailReader as? CoreMailStoreReader)?.core === reader.core)
        XCTAssertEqual(try world.readMessage(through: store).map(\.subject), [CoreReadInstallWorld.subject])

        // The hook runs before every store the CLI opens: the same reader core stays.
        install(world.coreDirectory)
        XCTAssertTrue((world.installedReader() as? CoreMailStoreReader)?.core === reader.core)
    }
}
