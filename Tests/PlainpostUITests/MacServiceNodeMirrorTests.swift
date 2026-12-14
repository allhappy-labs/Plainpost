import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostRuntimeTestSupport
import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest

/// The Mac's Sync Node mirror runs in its service: Sync now, the account rows and the post-sync
/// work reach it over XPC, through the same runtime path the iPhone's in-app mirror takes.
@MainActor
final class MacServiceNodeMirrorTests: XCTestCase {
    private func macRuntime(_ fixture: TwoDirectAccountsFixture, service: MirrorServiceStub) throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: fixture.databaseURL, serviceClient: service),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
    }

    func testSyncNowWakesTheServiceMirrorAndWaitsForItsPass() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let service = MirrorServiceStub()
        let runtime = try macRuntime(fixture, service: service)
        defer { Task { await runtime.shutdown() } }

        let synced = await runtime.syncDeviceNodeMailNow()
        XCTAssertEqual(synced, true)
        let wakes = await service.wakes
        XCTAssertEqual(wakes, 1)
        let lastSync = await runtime.syncNodeMirrorLastSucceededAt()
        XCTAssertNotNil(lastSync)

        await service.setReachable(false)
        let unreached = await runtime.syncDeviceNodeMailNow()
        XCTAssertEqual(unreached, false, "a failed pass is Couldn't reach, not success")
    }

    /// An XPC read that fails is unknown, not zero passes: Sync now neither says Couldn't reach
    /// nor finishes at once, and waits for a real reading of the pass it asked for.
    func testSyncNowSkipsStatusReadsTheServiceDidntAnswer() async {
        // The read before the ask fails, and so does one while the pass runs.
        let flaky = FlakyMirrorService(finished: 5, failingReads: [0, 2], passEndsOnRead: 4)
        let synced = await PlainpostServiceNodeMirror(client: flaky).syncNow(timeout: .seconds(5), poll: .milliseconds(5))
        XCTAssertTrue(synced, "the pass succeeded once the service answered again")

        // A real baseline, then a failed read mid-pass, must not read as a pass that ended.
        let midPass = FlakyMirrorService(finished: 5, failingReads: [1], passEndsOnRead: 3)
        let midSynced = await PlainpostServiceNodeMirror(client: midPass).syncNow(timeout: .seconds(5), poll: .milliseconds(5))
        XCTAssertTrue(midSynced)

        let failed = FlakyMirrorService(finished: 5, failingReads: [0, 1], passEndsOnRead: 3, succeeds: false)
        let unreached = await PlainpostServiceNodeMirror(client: failed).syncNow(timeout: .seconds(5), poll: .milliseconds(5))
        XCTAssertFalse(unreached, "a pass that really ended without success is still Couldn't reach")
    }

    #if DEBUG
    #if os(macOS)
    /// The seeded Debug app doesn't hear the installed service's commit signal.
    func testTheSeededAppDoesntHearTheInstalledServicesCommits() {
        XCTAssertNil(PlainpostAppRuntime.nodeMirrorSignalCenter, "the real app hears the distributed center")
        MailStoreChangeSignal.debugKeepsChangesInProcess = true
        defer { MailStoreChangeSignal.debugKeepsChangesInProcess = false }
        let center = PlainpostAppRuntime.nodeMirrorSignalCenter
        XCTAssertNotNil(center)
        XCTAssertFalse(center === DistributedNotificationCenter.default())
        XCTAssertFalse(center === NotificationCenter.default)
    }
    #endif
    #endif

    func testSyncNowIsNilWithoutASyncNodeAccount() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let service = MirrorServiceStub()
        let runtime = try macRuntime(fixture, service: service)
        defer { Task { await runtime.shutdown() } }
        let synced = await runtime.syncDeviceNodeMailNow()
        XCTAssertNil(synced)
        let wakes = await service.wakes
        XCTAssertEqual(wakes, 0)
    }

    func testTheServiceMirrorsStatesMarkTheAccountRows() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let node = try XCTUnwrap(fixture.node)
        let service = MirrorServiceStub()
        await service.setStates([node.id: .unreachable])
        let runtime = try macRuntime(fixture, service: service)
        defer { Task { await runtime.shutdown() } }
        var statuses = await runtime.accountSyncStatuses()
        XCTAssertEqual(statuses[node.id], .syncNodeUnreachable)
        XCTAssertNil(statuses[fixture.first.id])

        await service.setStates([node.id: .noLongerOnSyncNode])
        statuses = await runtime.accountSyncStatuses()
        XCTAssertEqual(statuses[node.id], .noLongerOnSyncNode)

        // The Node holds the account and can't serve it: "Problem on your Sync Node" (issue #68).
        await service.setStates([node.id: .unavailableOnSyncNode])
        statuses = await runtime.accountSyncStatuses()
        XCTAssertEqual(statuses[node.id], .syncNodeProblem)
    }

    /// Both drawers put the same row under an account that can't sync: its settings page.
    func testABrokenAccountsSectionLinksToItsSettingsPage() {
        let id = AccountID("acc")
        var section = MailboxAccountSection(id: id, title: "A", folders: [])
        XCTAssertNil(section.settingsLink)
        for status in [AccountSyncStatus.syncNodeUnreachable, .noLongerOnSyncNode, .syncNodeProblem] {
            section.status = status
            XCTAssertEqual(section.settingsLink, AccountSyncSettingsLink(title: "Account Settings", destination: .account(id)))
        }
        section.status = .syncNodeNeedsSignIn
        XCTAssertEqual(section.settingsLink?.title, "Sign In Again")
        XCTAssertEqual(section.settingsLink?.destination, .account(id))
        section.status = .failed
        XCTAssertNil(section.settingsLink)
    }

    /// Mail the service mirrored reaches the app as a signal; a burst of them runs the
    /// post-sync work once more after the current run, never once each, and clearing stops it.
    func testTheServicesCommitSignalRunsThePostSyncWork() async throws {
        let center = NotificationCenter()
        let mirror = PlainpostServiceNodeMirror(client: MirrorServiceStub(), notificationCenter: center)
        let runs = RunCounter()
        await mirror.setAfterMirroring { _ in await runs.run() }
        center.post(name: PlainpostNodeMirrorSignal.mailCommittedName, object: nil)
        for _ in 0..<200 where await runs.count == 0 { try await Task.sleep(for: .milliseconds(5)) }
        let first = await runs.count
        XCTAssertEqual(first, 1)

        await mirror.setAfterMirroring(nil)
        center.post(name: PlainpostNodeMirrorSignal.mailCommittedName, object: nil)
        try await Task.sleep(for: .milliseconds(50))
        let after = await runs.count
        XCTAssertEqual(after, 1)
    }

    func testTheMirrorStatusSurvivesTheWire() throws {
        let passes = DeviceNodeMirrorPasses(inFlight: true, finished: 3, lastSucceededAt: Date(timeIntervalSince1970: 1_800_000_000))
        let states: [AccountID: DeviceNodeAccountState] = [AccountID("a"): .ready, AccountID("b"): .unreachable, AccountID("c"): .noLongerOnSyncNode, AccountID("d"): .unavailableOnSyncNode]
        let reply = PlainpostNodeAccountReply(mirror: PlainpostNodeMirrorStatus(passes: passes, states: states))
        let decoded = try PlainpostNodeAccountReply.decode(try reply.encoded())
        XCTAssertEqual(decoded.mirror?.passes, passes)
        XCTAssertEqual(decoded.mirror?.states, states)
        // A reply from before the field decodes without it.
        let old = try PlainpostNodeAccountReply.decode(Data(#"{"pending":[],"signedInHere":[],"nodeConnected":false}"#.utf8))
        XCTAssertNil(old.mirror)
        // A mirror status from a service older than the unavailable accounts reads as none of them.
        let earlier = try JSONDecoder().decode(PlainpostNodeMirrorStatus.self, from: Data(
            #"{"inFlight":false,"finished":2,"ready":["a"],"unreachable":[],"noLongerOnSyncNode":["c"]}"#.utf8))
        XCTAssertEqual(earlier.states, [AccountID("a"): .ready, AccountID("c"): .noLongerOnSyncNode])
    }
}

private actor RunCounter {
    private(set) var count = 0
    func run() { count += 1 }
}

/// PlainpostService's Node mirror: a wake ends a pass at once, which succeeds while reachable.
private actor MirrorServiceStub: PlainpostServiceClientProtocol {
    private(set) var wakes = 0
    private var finished = 0
    private var lastSucceededAt: Date?
    private var reachable = true
    private var states: [AccountID: DeviceNodeAccountState] = [:]

    func setReachable(_ value: Bool) { reachable = value }
    func setStates(_ value: [AccountID: DeviceNodeAccountState]) { states = value }

    nonisolated func status() async throws -> PlainpostVaultStatus { PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1) }
    nonisolated func unlock(reason: String) async throws {}
    nonisolated func lock() async throws {}

    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        switch command {
        case .wakeMirror:
            wakes += 1
            finished += 1
            if reachable { lastSucceededAt = Date() }
        case .mirrorStatus:
            break
        default:
            throw PlainpostServiceClientError.operationFailed
        }
        let passes = DeviceNodeMirrorPasses(inFlight: false, finished: finished, lastSucceededAt: lastSucceededAt)
        return PlainpostNodeAccountReply(mirror: PlainpostNodeMirrorStatus(passes: passes, states: states))
    }
}

/// A service whose status reads fail at `failingReads` (0-based), and whose pass, started by
/// the wake, ends on read `passEndsOnRead`.
private actor FlakyMirrorService: PlainpostServiceClientProtocol {
    private var finished: Int
    private let failingReads: Set<Int>
    private let passEndsOnRead: Int
    private let succeeds: Bool
    private var reads = 0
    private var woken = false
    private var lastSucceededAt: Date?

    init(finished: Int, failingReads: Set<Int>, passEndsOnRead: Int, succeeds: Bool = true) {
        self.finished = finished
        self.failingReads = failingReads
        self.passEndsOnRead = passEndsOnRead
        self.succeeds = succeeds
    }

    nonisolated func status() async throws -> PlainpostVaultStatus { PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1) }
    nonisolated func unlock(reason: String) async throws {}
    nonisolated func lock() async throws {}

    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        switch command {
        case .wakeMirror:
            woken = true
        case .mirrorStatus:
            defer { reads += 1 }
            if failingReads.contains(reads) { throw PlainpostServiceClientError.operationFailed }
            if woken, reads == passEndsOnRead {
                finished += 1
                if succeeds { lastSucceededAt = Date() }
            }
        default:
            throw PlainpostServiceClientError.operationFailed
        }
        let inFlight = woken && reads < passEndsOnRead
        let passes = DeviceNodeMirrorPasses(inFlight: inFlight, finished: finished, lastSucceededAt: lastSucceededAt)
        return PlainpostNodeAccountReply(mirror: PlainpostNodeMirrorStatus(passes: passes, states: [:]))
    }
}
