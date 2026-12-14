import Foundation
import PlainpostAccountRuntime
import PlainpostDB
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostUI

/// The device account's calendar hears mail-account changes from whichever thread posts them (shared by both apps).
@MainActor
final class DeviceAccountCalendarSignalTests: XCTestCase {
    /// The core engine posts `MailStoreChangeSignal` from its event task: the model must not run its main-actor sink
    /// there (it trapped the isolation check on the seeded Mac, P7-seed), and it still re-prepares the calendar.
    func testAnAccountsChangeFromABackgroundThreadReachesTheModelOnMain() async {
        let built = expectation(description: "the calendar is prepared again on main")
        built.assertForOverFulfill = false
        let service = CoreCalendarService(transport: .init(
            call: { _ in throw CancellationError() }, submit: { _ in throw CancellationError() }))
        let model = DeviceAccountModel(
            isNodeAccount: true,
            calendarAuthorityFactory: {
                XCTAssertTrue(Thread.isMainThread)
                built.fulfill()
                throw CancellationError()
            },
            calendarService: service)
        DispatchQueue.global().async { MailStoreChangeSignal.post(scope: .accounts) }
        await fulfillment(of: [built], timeout: 5)
        _ = model
    }

    /// A merged calendar over the accounts the model was told to cover stays across account changes (the seeded
    /// calendar's account isn't a Node-backed mail account): rebuilding it closed what the iPhone had open (P7-seed).
    func testTheCalendarStaysWhileItsAccountsAreTheSame() async {
        // The core knows no Node-backed mail account: without the model's own list, every check would rebuild.
        let service = CoreCalendarService(transport: .init(
            call: { request in
                guard case .mailSources = request else { throw CancellationError() }
                return .init(ok: true, result: .mailSourcesResult(.init(sources: [])))
            },
            submit: { _ in throw CancellationError() }))
        let builds = Counter()
        let model = DeviceAccountModel(
            isNodeAccount: true,
            calendarAuthorityFactory: { builds.add(); return await service.merged(accountIDs: ["seeded"]) },
            calendarService: service,
            calendarAccountIDs: { ["seeded"] })
        await model.prepareCalendarAuthority()
        await model.prepareCalendarAuthority()
        XCTAssertNotNil(model.calendarAuthority)
        XCTAssertEqual(builds.value, 1, "the same accounts keep the calendar that is open")
    }
}

private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func add() { lock.withLock { count += 1 } }
}
