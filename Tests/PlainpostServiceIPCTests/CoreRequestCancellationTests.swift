import Foundation
import PlainpostProtocolTypes
import PlainpostSecrets
import XCTest
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// A search's Node page over XPC is cancellable (P6-u4): the service keeps each connection's tagged core requests
/// until they answer, and the app's cancel ends that connection's request alone, its core submit included.
final class CoreRequestCancellationTests: XCTestCase {
    private static let search = CoreAPIV1.Request.nodeSearch(.init(
        nodeAccountID: "member-1", query: "lighthouse", scope: .init(accountIDs: ["acc-1"], mailboxIDs: []),
        mode: .conversations, limit: 50, cursor: nil))

    private static func envelope(_ request: CoreAPIV1.Request = search) throws -> Data {
        try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: request))
    }

    func testTheInterfaceAdmitsOnlyDataForTaggedRequests() {
        let interface = PlainpostServiceXPCInterface.make()
        let selector = #selector(PlainpostServiceXPCProtocol.performCoreRequest(_:submit:operationID:reply:))
        for ofReply in [false, true] {
            let classes = interface.classes(for: selector, argumentIndex: 0, ofReply: ofReply)
            XCTAssertEqual(classes.count, 1)
            XCTAssertTrue(classes.contains { ($0 as? AnyClass) == NSData.self })
        }
        for selector in [#selector(PlainpostServiceXPCProtocol.performCoreRequest(_:submit:operationID:reply:)),
                         #selector(PlainpostServiceXPCProtocol.cancelCoreRequest(operationID:))] {
            XCTAssertNotNil(protocol_getMethodDescription(PlainpostServiceXPCProtocol.self, selector, true, true).name)
        }
    }

    /// The cancelled page's task ends in the service (its core submit sees the cancellation, which in the writer core
    /// is `CancelSubmit`), it answers with an error, and the connection's map is empty again.
    func testACancelledSearchEndsItsTaskInTheService() async throws {
        let core = GatedCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let export = listener.exportedService(for: .app)

        let answer = Self.perform(export, try Self.envelope(), operationID: 7)
        await core.waitForStarts(1)
        XCTAssertEqual(export.runningCoreOperationCount, 1)
        export.cancelCoreRequest(operationID: 99) // unknown: a no-op
        XCTAssertEqual(core.cancelled, 0)

        export.cancelCoreRequest(operationID: 7)
        let reply = await answer.value
        XCTAssertNil(reply.response)
        XCTAssertNotNil(reply.error)
        XCTAssertEqual(core.cancelled, 1, "the core submit saw the cancellation")
        await Self.waitUntil { export.runningCoreOperationCount == 0 }
        XCTAssertEqual(export.runningCoreOperationCount, 0)
        export.cancelCoreRequest(operationID: 7) // finished: a no-op
    }

    /// Two windows' searches on two connections, with the same operation ID: cancelling one leaves the other, which
    /// answers.
    func testCancellingOneConnectionsSearchLeavesAnotherConnectionsSearch() async throws {
        let core = GatedCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let first = listener.exportedService(for: .app)
        let second = listener.exportedService(for: .app)

        let cancelled = Self.perform(first, try Self.envelope(), operationID: 1)
        let kept = Self.perform(second, try Self.envelope(), operationID: 1)
        let keptOther = Self.perform(second, try Self.envelope(), operationID: 2)
        await core.waitForStarts(3)

        first.cancelCoreRequest(operationID: 1)
        let cancelledReply = await cancelled.value
        XCTAssertNotNil(cancelledReply.error)
        XCTAssertEqual(core.cancelled, 1)
        XCTAssertEqual(second.runningCoreOperationCount, 2)

        core.open()
        let keptReply = await kept.value
        let keptOtherReply = await keptOther.value
        XCTAssertNil(keptReply.error)
        XCTAssertEqual(keptReply.response, GatedCore.answer)
        XCTAssertEqual(keptOtherReply.response, GatedCore.answer)
        XCTAssertEqual(core.cancelled, 1, "only the first connection's search was cancelled")
        await Self.waitUntil { first.runningCoreOperationCount == 0 && second.runningCoreOperationCount == 0 }
    }

    /// The app's client end to end: cancelling the search's task ends the client's wait with `CancellationError` and
    /// the service's page with it.
    func testTheClientsCancelReachesTheServicesPage() async throws {
        let core = GatedCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let export = listener.exportedService(for: .app)
        let client = PlainpostServiceClient(connectionFactory: { ExportConnection(service: export) }, capability: .app)
        let payload = try Self.envelope()

        let search = Task { try await client.performCoreRequest(payload, submit: true) }
        await core.waitForStarts(1)
        search.cancel()
        do {
            _ = try await search.value
            XCTFail("cancelled")
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
        await Self.waitUntil { core.cancelled == 1 && export.runningCoreOperationCount == 0 }
        XCTAssertEqual(core.cancelled, 1)
        XCTAssertEqual(export.runningCoreOperationCount, 0)
    }

    /// A connection that goes away cancels what it was running; a duplicate in-flight ID and requests past the bound
    /// are refused before reaching the core; the CLI may tag but not cancel.
    func testBoundsDuplicatesTheCLIAndAConnectionThatGoesAway() async throws {
        let core = GatedCore()
        let listener = PlainpostServiceListener(lifecycleCoordinator: Self.coordinator(), performCoreRequest: core.handler)
        let export = listener.exportedService(for: .app)
        var answers = [Task<(response: Data?, error: PlainpostXPCErrorDTO?), Never>]()
        for id in 1...UInt64(PlainpostCoreOperations.limit) {
            answers.append(Self.perform(export, try Self.envelope(), operationID: id))
        }
        await core.waitForStarts(PlainpostCoreOperations.limit)
        let duplicate = await Self.perform(export, try Self.envelope(), operationID: 1).value
        XCTAssertEqual(duplicate.error?.code, .operationFailed)
        let over = await Self.perform(export, try Self.envelope(), operationID: 1000).value
        XCTAssertEqual(over.error?.code, .operationFailed)
        XCTAssertEqual(core.starts, PlainpostCoreOperations.limit, "refused requests never reach the core")

        export.cancelAllCoreOperations()
        for answer in answers { _ = await answer.value }
        XCTAssertEqual(core.cancelled, PlainpostCoreOperations.limit)
        await Self.waitUntil { export.runningCoreOperationCount == 0 }

        let cli = listener.exportedService(for: .cli)
        // The CLI's one submit (security review S1): an MCP client's signed PerformAction.
        let signed = CoreAPIV1.PerformAction(
            action: .mailArchive(.init(messageIDs: ["m"])), actor: .init(origin: .agent, surface: .mcp),
            context: .init(attended: false, tainted: true), idempotencyKey: "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69",
            grantID: "13d72948-17a8-51a7-bc6d-8898957ba049",
            signature: .init(sequence: 7, issuedAt: "2026-11-21T10:00:00Z", value: String(repeating: "A", count: 86)))
        let tagged = Self.perform(cli, try Self.envelope(.performAction(signed)), operationID: 5)
        await core.waitForStarts(PlainpostCoreOperations.limit + 1)
        cli.cancelCoreRequest(operationID: 5) // refused: the CLI may not cancel
        core.open()
        let reply = await tagged.value
        XCTAssertEqual(reply.response, GatedCore.answer)
        XCTAssertEqual(core.cancelled, PlainpostCoreOperations.limit)
    }

    // MARK: Helpers

    private static func perform(
        _ service: PlainpostServiceExport, _ envelope: Data, operationID: UInt64
    ) -> Task<(response: Data?, error: PlainpostXPCErrorDTO?), Never> {
        Task {
            await withCheckedContinuation { continuation in
                service.performCoreRequest(envelope, submit: true, operationID: operationID) {
                    continuation.resume(returning: ($0, $1))
                }
            }
        }
    }

    private static func waitUntil(_ condition: @escaping () -> Bool) async {
        let deadline = ContinuousClock.now + .seconds(5)
        while !condition(), ContinuousClock.now < deadline { try? await Task.sleep(for: .milliseconds(5)) }
    }

    private static func coordinator() -> PlainpostServiceLifecycleCoordinator {
        PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: CancellationLockedVaultKeyProvider()),
            prepareForegroundUnlock: {}, beginVaultLockdown: {}, confirmVaultLocked: {}, reopenRuntimeConstruction: {}
        )
    }
}

/// The writer core as the listener sees it: each submit waits until the gate opens (then answers) or its task is
/// cancelled (as `PlainpostCore.submitRaw`'s `CancelSubmit` ends it), counting both.
private final class GatedCore: @unchecked Sendable {
    static let answer = Data(#"{"ok":true,"result":{"kind":"Accepted"}}"#.utf8)
    private let lock = NSLock()
    private var isOpen = false
    private var started = 0
    private var cancelledCount = 0

    var starts: Int { lock.withLock { started } }
    var cancelled: Int { lock.withLock { cancelledCount } }

    func open() { lock.withLock { isOpen = true } }

    func waitForStarts(_ count: Int) async {
        let deadline = ContinuousClock.now + .seconds(5)
        while starts < count, ContinuousClock.now < deadline { try? await Task.sleep(for: .milliseconds(5)) }
        XCTAssertGreaterThanOrEqual(starts, count)
    }

    var handler: PlainpostCoreRequestHandler {
        { [self] envelope, submit in
            // The service's own grants read before a signed action (Local API review N4) answers at once.
            if !submit, case .agentGrants? = try? JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request {
                return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .agentGrantsResult(.init(grants: []))))
            }
            lock.withLock { started += 1 }
            do {
                while !lock.withLock({ isOpen }) { try await Task.sleep(for: .milliseconds(5)) }
            } catch {
                lock.withLock { cancelledCount += 1 }
                throw error
            }
            return Self.answer
        }
    }
}

/// A connection whose remote object is a listener's export, in process.
private final class ExportConnection: PlainpostServiceClientConnection, @unchecked Sendable {
    let service: PlainpostServiceXPCProtocol
    var interruptionHandler: (@Sendable () -> Void)?
    var invalidationHandler: (@Sendable () -> Void)?

    init(service: PlainpostServiceXPCProtocol) { self.service = service }
    func activate() {}
    func invalidate() {}
    func remoteService(errorHandler: @escaping @Sendable (Error) -> Void) -> PlainpostServiceXPCProtocol? { service }
}

private struct CancellationLockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { nil }
    func countMatchingItems() async throws -> Int { 1 }
}
