import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
@testable import PlainpostService
import XCTest

/// P5-r0b, the Mac service's host install (phase 5 plan, decision 5): once its mail runs on its writer core,
/// `PlainpostServiceComposition.production` installs that core as the reader of its file
/// (`installCoreReader`, pinned in the composition by `Scripts/plainpost/assert-service-vault-boundary.sh`).
final class ServiceCoreReadInstallTests: XCTestCase {
    func testTheServicesWriterCoreReadsForEveryStoreOnceItsMailRunsOnIt() throws {
        let world = try CoreReadInstallWorld()
        defer { world.close() }
        PlainpostServiceComposition.installCoreReader(world.writer)
        XCTAssertTrue(CoreMailStoreReader.isInstalled(on: world.writer))
        let store = try world.store()
        XCTAssertTrue((store.coreMailReader as? CoreMailStoreReader)?.core === world.writer, "the writer core, not a test reader")
        XCTAssertEqual(try world.readMessage(through: store).map(\.subject), [CoreReadInstallWorld.subject])
    }

    /// No core (it didn't open, or the split is blocked): no reader, so a read of a moved table refuses rather
    /// than answer from a core file the mail doesn't run on.
    func testWithoutItsMailOnTheCoreTheServiceInstallsNoReader() throws {
        let world = try CoreReadInstallWorld()
        defer { world.close() }
        PlainpostServiceComposition.installCoreReader(nil)
        XCTAssertNil(world.installedReader())
    }
}
