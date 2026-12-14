import Foundation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostRuntimeTestSupport
import PlainpostSecrets
@testable import PlainpostUI
import XCTest
import PlainpostNodeSeeding
import PlainpostDB
import PlainpostCoreTestSupport

/// The runtime's feature gate asks the core (`FeatureAvailability`, CR-8), which answers from the account's source and
/// the Node's feature list it keeps (here seeded as a capability read of its lane would store it). The iPhone's Sync
/// Node page still reads the list through the app's own Node session, for display only, and keeps nothing across
/// launches.
@MainActor
final class DeviceWideSyncNodeFeatureGateTests: XCTestCase {
    private static let nodeID = "00112233-4455-6677-8899-aabbccddeeff"

    private func makeRuntime(
        _ fixture: TwoDirectAccountsFixture, sender: FeatureSender
    ) throws -> PlainpostAppRuntime {
        let dependencies = InMemoryAppRuntimeDependencies(credentials: InMemoryCredentialVault())
        dependencies.nodeAppSender = sender
        return try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: fixture.databaseURL, runtimeDependencies: dependencies),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
    }

    private func setMode(_ mode: NodeBackedMode, of account: Account, in fixture: TwoDirectAccountsFixture) throws {
        let store = try fixture.store()
        let source = try store.mailSource(accountID: account.id)
        _ = try store.replaceMailSource(source.withMode(mode), expectedGeneration: source.generation)
    }

    func testTheGateAnswersFromTheCoresNodeFeatures() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let runtime = try makeRuntime(fixture, sender: FeatureSender([]))
        defer { Task { await runtime.shutdown() } }
        let gate = runtime.syncNodeFeatureGate
        let node = try XCTUnwrap(fixture.node).id

        XCTAssertEqual(gate.answer(of: .snooze, for: node), .hidden(.connecting, definite: false), "nothing is known before the first read")
        try CoreTestNodeFeatures.seed(["snooze.v1"], nodeID: Self.nodeID, forDatabaseAt: fixture.databaseURL.path)
        gate.reload()
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available)
        XCTAssertEqual(gate.answer(of: .rules, for: node), .hidden(.nodeLacksFeature, definite: true), "the Node does not list rules")
        XCTAssertEqual(gate.availability(of: .snooze, for: fixture.first.id), .availableOnDevice,
                       "a Direct account's Remind Me runs on this device")
        XCTAssertTrue(gate.isDefinitelyHidden(.rules, for: fixture.first.id), "a Direct account has no Node rules")
    }

    func testFallbackShowsTheFeatureDisabled() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let node = try XCTUnwrap(fixture.node)
        let runtime = try makeRuntime(fixture, sender: FeatureSender([]))
        defer { Task { await runtime.shutdown() } }
        try CoreTestNodeFeatures.seed(["snooze.v1"], nodeID: Self.nodeID, forDatabaseAt: fixture.databaseURL.path)
        try setMode(.fallback, of: node, in: fixture)
        XCTAssertEqual(runtime.syncNodeFeatureGate.availability(of: .snooze, for: node.id),
                       .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason),
                       "a Node that is down still shows its features disabled: the core kept its list")
    }

    func testThePageReadsTheNodesListAndAnOlderNodeListsNothing() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let runtime = try makeRuntime(fixture, sender: FeatureSender([.status(404)]))
        defer { Task { await runtime.shutdown() } }
        XCTAssertNil(runtime.deviceNodeFeatureSource.features, "nothing kept across launches")
        await runtime.refreshDeviceNodeFeatures()
        XCTAssertEqual(runtime.deviceNodeFeatureSource.features, [])
    }

    func testAnUnreadableNodeKeepsTheLastKnownList() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let sender = FeatureSender([.features(["snooze.v1"])])
        let runtime = try makeRuntime(fixture, sender: sender)
        defer { Task { await runtime.shutdown() } }
        await runtime.refreshDeviceNodeFeatures()
        XCTAssertEqual(runtime.deviceNodeFeatureSource.features, ["snooze.v1"])
        let node = try XCTUnwrap(fixture.node)
        try setMode(.fallback, of: node, in: fixture)
        await runtime.refreshDeviceNodeFeatures()
        try setMode(.node, of: node, in: fixture)
        await runtime.refreshDeviceNodeFeatures()
        XCTAssertEqual(runtime.deviceNodeFeatureSource.features, ["snooze.v1"], "a failed read keeps the last list")
    }

    func testReadsAgainWhenTheNodeComesBackFromFallback() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let node = try XCTUnwrap(fixture.node)
        let sender = FeatureSender([.features(["snooze.v1"]), .features(["rules.v1", "snooze.v1"])])
        let runtime = try makeRuntime(fixture, sender: sender)
        defer { Task { await runtime.shutdown() } }
        await runtime.refreshDeviceNodeFeatures()
        await runtime.refreshDeviceNodeFeatures()
        var requests = await sender.requests
        XCTAssertEqual(requests.count, 1, "while the Node stays reachable the list is not read again")

        try setMode(.fallback, of: node, in: fixture)
        await runtime.refreshDeviceNodeFeatures()
        requests = await sender.requests
        XCTAssertEqual(requests.count, 1, "the Node is away")

        try setMode(.node, of: node, in: fixture)
        await runtime.refreshDeviceNodeFeatures()
        requests = await sender.requests
        XCTAssertEqual(requests, ["GET /v1/capabilities", "GET /v1/capabilities"])
        XCTAssertEqual(runtime.deviceNodeFeatureSource.features, ["rules.v1", "snooze.v1"])
    }
}

private actor FeatureSender: NodeSessionRequestSending {
    enum Answer { case features([String]), status(Int), fail }
    private var answers: [Answer]
    private(set) var requests: [String] = []

    init(_ answers: [Answer]) { self.answers = answers }

    func script(_ more: [Answer]) { answers += more }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        requests.append("\(method) \(path)")
        let answer = answers.isEmpty ? Answer.fail : answers.removeFirst()
        let url = URL(string: "plainpost-test:/")!
        switch answer {
        case let .features(list):
            let data = try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: list))
            return NodeHTTPResponse(statusCode: 200, url: url, headers: ["Content-Type": "application/json"], body: data)
        case let .status(code):
            return NodeHTTPResponse(statusCode: code, url: url, headers: [:], body: Data())
        case .fail:
            throw NodeSessionError.transportFailure
        }
    }
}
