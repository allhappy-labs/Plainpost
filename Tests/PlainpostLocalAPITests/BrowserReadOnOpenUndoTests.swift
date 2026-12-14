import Foundation
@testable import PlainpostBrowserIntegration
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest

/// Opening a message in the browser extension is the person's open (Local API review S2): its read state, the native
/// host's signed `mail.mark_read` on `local_api`, makes no undo entry in the core, so Cmd-Z on the Mac still undoes the
/// person's last change rather than "Browser extension: Mark Read". Against a real writer core: the Mac's undo stack
/// (`UndoStack`, what `UndoLedger` reads) is as it was after the extension's open.
final class BrowserReadOnOpenUndoTests: XCTestCase {
    private var directory: URL?
    private var core: PlainpostCore?

    override func tearDown() {
        core?.close()
        core = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    func testAnExtensionOpenLeavesTheMacsUndoStackAsItWas() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("browser-open-undo-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        self.core = core
        let messages = ["m1", "m2"].map { id in
            CoreAPIV1.MailboxListMessage(
                id: id, from: "a@example.test", subject: "Hi", preview: "Hi", smartCategory: "personal", smartPriority: "normal",
                smartRequiresAction: false, labels: [], isSeen: false, isFlagged: false, mailboxPath: "INBOX", isDeleted: false,
                sentAt: 1_763_600_000, accountID: "acct")
        }
        _ = try core.coreCall(.debugSeedMailbox(.init(messages: messages)))

        // The person's last change on the Mac: an archive under one undo entry.
        let actions = CoreMailActions(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) })
        let archived = try await actions.perform(CoreMailActions.Request(
            .mailArchive(.init(messageIDs: ["m2"])), actor: .person(.shortcut), undoWindow: .seconds(600), undoTitle: "Archived"))
        let personsEntry = try XCTUnwrap(archived.undo?.undoEntryID)
        XCTAssertEqual(try stack(core), [personsEntry])

        // The extension, approved to read and change.
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let key = try keys.makeKey(for: BrowserHostGrant.clientName)
        let issue = CoreAPIV1.IssueAgentGrant(
            idempotencyKey: AgentGrantIdentity.idempotencyKey(agentKey: key.agentKey, kind: .browser),
            label: BrowserHostGrant.clientName, clientName: BrowserHostGrant.clientName, agentKey: key.agentKey,
            capabilities: [.read, .change], allMailboxes: true,
            expiresAt: Date().timeIntervalSince1970.rounded(.down) + 30 * 86_400, issuedBy: .init(origin: .human, surface: .ui))
        let issued = try await core.submitRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .issueAgentGrant(issue))))
        guard issued.ok, case .agentGrantResult(let grant)? = issued.result else { return XCTFail("\(String(describing: issued.error))") }
        XCTAssertEqual(grant.grant.grantID, key.grantID)

        // The extension opens m1: the host signs its read state and the core takes it.
        let channel = CoreChannel(core: core)
        let forwarder = BrowserHostForwarder(grant: BrowserHostGrant(keys: keys), send: { _ in Data() }, channel: channel)
        _ = forwarder.markRead("m1")
        let result = try XCTUnwrap(channel.results.first, "the core answered the host's mark read")
        XCTAssertNotEqual(result.status, .denied, "\(result)")
        XCTAssertNotEqual(result.status, .failed, "\(result)")
        XCTAssertNil(result.undo?.undoEntryID, "the open makes no undo entry")
        XCTAssertEqual(try stack(core), [personsEntry], "Cmd-Z still undoes the person's archive")
    }

    private func stack(_ core: PlainpostCore) throws -> [String] {
        guard case .undoStackResult(let stack) = try core.coreCall(.undoStack(.init())) else { throw CocoaError(.fileReadUnknown) }
        return stack.entries.map(\.id)
    }
}

/// The service's core channel as the native host sees it, straight onto a writer core; records each ActionResult.
private final class CoreChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    private let core: PlainpostCore
    private let lock = NSLock()
    private var recorded: [CoreAPIV1.ActionResult] = []

    var results: [CoreAPIV1.ActionResult] { lock.withLock { recorded } }

    init(core: PlainpostCore) { self.core = core }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        let response = try await core.submitRaw(envelope)
        if case .actionResult(let result)? = response.result { lock.withLock { recorded.append(result) } }
        return try JSONEncoder().encode(response)
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.invalidRequest
    }
}
