import CryptoKit
import Foundation
@testable import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest

/// Settings › Privacy › Connected clients (agent-actions slice 7) against a real writer core: the person approves a client's
/// pairing code, the grant is listed with its state, a request the CLI's signer signs with the client's key runs under
/// it, and a revoke ends it. The Mac shows the section; the model is shared code, so this runs on both platforms.
@MainActor
final class MCPClientsSettingsTests: XCTestCase {
    private var directory: URL?
    private var core: PlainpostCore?

    override func tearDown() async throws {
        core?.close()
        core = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    private func seededCore(_ ids: [String]) throws -> PlainpostCore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mcp-clients-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        self.core = core
        let messages = ids.map { id in
            CoreAPIV1.MailboxListMessage(
                id: id, from: "a@example.test", subject: "Hi", preview: "Hi", smartCategory: "personal", smartPriority: "normal",
                smartRequiresAction: false, labels: [], isSeen: false, isFlagged: false, mailboxPath: "INBOX", isDeleted: false,
                sentAt: 1_763_600_000, accountID: "acct")
        }
        _ = try core.coreCall(.debugSeedMailbox(.init(messages: messages)))
        return core
    }

    private static func pairingCode(_ key: P256.Signing.PrivateKey, client: String = "claude") throws -> AgentClientPairingCode {
        try XCTUnwrap(AgentClientPairingCode(clientName: client, agentKey: Base64URL.encode(key.publicKey.x963Representation)))
    }

    private func signedArchive(_ key: P256.Signing.PrivateKey, sequence: Int) throws -> CoreAPIV1.Request {
        let request = CoreAPIV1.PerformAction(
            action: .mailMarkRead(.init(messageIDs: ["m1"])), actor: .init(origin: .agent, surface: .mcp),
            context: .init(attended: false, tainted: true), idempotencyKey: UUID().uuidString.lowercased())
        let code = try Self.pairingCode(key)
        return .performAction(try AgentRequestSigning.signed(request, grantID: code.grantID, sequence: sequence, issuedAt: Date(), key: key))
    }

    func testApprovingAClientIssuesItsGrantAndItsSignedRequestsRunUntilRevoked() async throws {
        let core = try seededCore(["m1"])
        let model = MCPClientsModel(
            client: CoreAgentGrants(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) }),
            accounts: { [MCPClientAccount(id: "acct", name: "me@example.test")] })
        model.refresh()
        XCTAssertTrue(model.rows.isEmpty)

        let key = P256.Signing.PrivateKey()
        // Before the approval the core knows no grant for the key: the request is refused before the policy.
        let unknown = try await core.submitRaw(
            JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: try signedArchive(key, sequence: 1))))
        XCTAssertEqual(unknown.error?.code, .forbidden)

        var approval = MCPClientApproval()
        approval.pairingCodeText = try Self.pairingCode(key).text
        XCTAssertEqual(approval.label, "claude")
        approval.label = "Claude Desktop"
        approval.allAccounts = false
        approval.accountIDs = ["acct"]
        let approved = await model.approve(approval)
        XCTAssertTrue(approved)
        let row = try XCTUnwrap(model.rows.first)
        XCTAssertEqual(row.id, try Self.pairingCode(key).grantID, "the grant ID derives from the key, as the CLI derives it")
        XCTAssertEqual(row.kind, "MCP client")
        XCTAssertEqual(row.label, "Claude Desktop")
        XCTAssertEqual(row.state, "Active")
        XCTAssertEqual(row.capabilities, "Can read mail and change mail")
        XCTAssertEqual(row.mailboxes, "me@example.test")
        XCTAssertEqual(row.lastUsed, "Never used")
        XCTAssertEqual(row.fingerprint, try Self.pairingCode(key).fingerprint)
        XCTAssertTrue(row.canRevoke)
        XCTAssertEqual(approval.problem(grants: model.grants), .alreadyApproved)

        // The CLI's signature verifies in the core: the change runs as the outside agent under the grant.
        guard case .actionResult(let allowed) = try await core.coreSubmit(try signedArchive(key, sequence: 2)) else {
            return XCTFail("no action result")
        }
        XCTAssertEqual(allowed.verdict, .allow, "\(allowed)")
        XCTAssertEqual(allowed.changedMessageIDs, ["m1"])
        // A replayed sequence is refused.
        let replay = try await core.submitRaw(
            JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: try signedArchive(key, sequence: 2))))
        XCTAssertEqual(replay.error?.code, .forbidden)
        model.refresh()
        XCTAssertNotEqual(model.rows.first?.lastUsed, "Never used")

        await model.revoke(row.id)
        XCTAssertEqual(model.rows.first?.state, "Revoked")
        XCTAssertEqual(model.rows.first?.canRevoke, false)
        guard case .actionResult(let denied) = try await core.coreSubmit(try signedArchive(key, sequence: 3)) else {
            return XCTFail("no action result")
        }
        XCTAssertEqual(denied.status, .denied)
        XCTAssertEqual(denied.reason, "grant_revoked")
        XCTAssertEqual(approval.problem(grants: model.grants), .keyEnded(clientName: "claude"))
    }

    func testTheApprovalFormSaysWhatIsMissingAndIssuesAnExplicitScope() throws {
        var approval = MCPClientApproval()
        XCTAssertEqual(approval.problem(grants: []), .noCode)
        approval.pairingCodeText = "hello"
        XCTAssertEqual(approval.problem(grants: []), .invalidCode)
        let key = P256.Signing.PrivateKey()
        let code = try Self.pairingCode(key, client: "cursor")
        approval.pairingCodeText = code.text
        XCTAssertNil(approval.problem(grants: []))
        approval.capabilities = []
        XCTAssertEqual(approval.problem(grants: []), .noCapability)
        approval.capabilities = [.change, .read, .draft]
        approval.allAccounts = false
        XCTAssertEqual(approval.problem(grants: []), .noAccount)
        approval.accountIDs = ["b", "a"]
        approval.label = "  "
        XCTAssertEqual(approval.problem(grants: []), .noLabel)
        approval.label = " Cursor "
        approval.expiryDays = 400

        let now = Date(timeIntervalSince1970: 1_795_255_200.7)
        let request = try XCTUnwrap(approval.request(now: now))
        XCTAssertEqual(request.idempotencyKey, AgentGrantIdentity.idempotencyKey(agentKey: code.agentKey))
        XCTAssertEqual(request.label, "Cursor")
        XCTAssertEqual(request.clientName, "cursor")
        XCTAssertEqual(request.capabilities, [.read, .draft, .change])
        XCTAssertFalse(request.allMailboxes)
        XCTAssertEqual(request.logicalMailboxIDs, ["a", "b"])
        XCTAssertEqual(request.expiresAt, 1_795_255_200 + 90 * 86_400, "never more than 90 days")
        XCTAssertNil(request.notBefore)
        XCTAssertEqual(request.issuedBy, .init(origin: .human, surface: .ui))

        approval.allAccounts = true
        let all = try XCTUnwrap(approval.request(now: now))
        XCTAssertTrue(all.allMailboxes)
        XCTAssertNil(all.logicalMailboxIDs, "every mailbox is said, never implied by a missing list")
    }

    func testTheRowsWordEachState() {
        func grant(_ state: CoreAPIV1.AgentGrantState, mailboxes: [String]? = nil) -> CoreAPIV1.AgentGrant {
            CoreAPIV1.AgentGrant(
                grantID: "g-\(state.rawValue)", label: "L", clientName: "c", agentKey: "x", capabilities: [.change],
                logicalMailboxIDs: mailboxes, notBefore: 0, expiresAt: 100, issuedAt: 0, issuedBy: .init(origin: .human, surface: .ui),
                revokedAt: state == .revoked ? 50 : nil, state: state)
        }
        let rows = MCPClientsPresentation.rows(
            [grant(.active), grant(.notYetValid, mailboxes: ["acct", "gone"]), grant(.expired), grant(.revoked)],
            accounts: [MCPClientAccount(id: "acct", name: "Work")])
        XCTAssertEqual(rows.map(\.state), ["Active", "Not yet valid", "Expired", "Revoked"])
        XCTAssertEqual(rows.map(\.canRevoke), [true, true, false, false])
        XCTAssertEqual(rows.map(\.mailboxes), ["All accounts", "Work, gone", "All accounts", "All accounts"])
        XCTAssertEqual(rows[0].capabilities, "Can change mail")
        XCTAssertTrue(rows[2].lifetime.hasPrefix("Expired "))
        XCTAssertTrue(rows[3].lifetime.hasPrefix("Revoked "))
        XCTAssertEqual(MCPClientsPresentation.capabilities([.erase, .read, .send]), "Can read mail, ask to send and erase")
    }

    /// A client's name is the terminal's to choose, so Settings shows it as plain text and any command it prints quotes
    /// it as one shell word (security review N2).
    func testAClientsNameIsShownAsPlainTextAndQuotedInACommand() {
        let message = MCPClientApproval.Problem.keyEnded(clientName: "x`[link](https://example.test)`; rm").message
        XCTAssertTrue(message.contains("plainpost mcp pair --client 'x`[link](https://example.test)`; rm' --new-key"), message)
        XCTAssertEqual(AgentClientPairingCode.shellQuoted("it's"), #"'it'\''s'"#)
        for problem: MCPClientApproval.Problem in [.noCode, .invalidCode, .alreadyApproved, .keyEnded(clientName: "c"), .noLabel, .noCapability, .noAccount] {
            XCTAssertFalse(problem.message.contains("`plainpost"), "plain text, not Markdown: \(problem.message)")
        }
    }

    /// What Settings offers and says is what the CLI's MCP server enforces (security review B1): reading and drafts are
    /// classes of their own, a send is only asked for, a revoke ends reads too, and a client limited to some accounts is
    /// told it can't read or draft.
    func testTheWordsSayWhatTheGrantGates() {
        XCTAssertEqual(MCPClientsPresentation.offeredCapabilities, [.read, .draft, .change, .send])
        XCTAssertEqual(MCPClientsPresentation.capabilityTitle(.read), "Read mail (search, messages and their text)")
        XCTAssertEqual(MCPClientsPresentation.capabilityTitle(.draft), "Write drafts (never sends them)")
        XCTAssertEqual(MCPClientsPresentation.capabilityTitle(.send), "Ask to send (you approve each one in Plainpost)")
        XCTAssertEqual(MCPClientsPresentation.capabilities([.read, .draft, .send]), "Can read mail, write drafts and ask to send")
        XCTAssertTrue(MCPClientsPresentation.revokeConfirmationMessage.hasPrefix("It can no longer read, draft or change your mail"))
        XCTAssertTrue(MCPClientsPresentation.footer.hasPrefix("An MCP client or the Plainpost browser extension reads, drafts and changes your mail only as you approve it here"))
        XCTAssertEqual(MCPClientsPresentation.title, "Connected clients")
        XCTAssertTrue(MCPClientsPresentation.limitedAccountsNote.contains("can't read mail, write drafts or ask to send"))
    }

    /// The browser extension (agent-actions design, section 16): its native host's pairing code is approved in the same
    /// section, listed as a browser extension, under the grant ID the host derives from its key in the browser's name
    /// space, offered every class the extension uses; the host's signed read state on open (`agent` on `local_api`)
    /// runs in the core under a grant with `change`, and a read-only grant is denied it (the extension still reads).
    func testApprovingTheBrowserExtensionIssuesItsGrantAndItsReadStateNeedsTheChangeClass() async throws {
        let core = try seededCore(["m1"])
        let model = MCPClientsModel(
            client: CoreAgentGrants(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) }),
            accounts: { [MCPClientAccount(id: "acct", name: "me@example.test")] })
        func markRead(_ key: P256.Signing.PrivateKey, _ code: AgentClientPairingCode, sequence: Int) throws -> CoreAPIV1.Request {
            let request = CoreAPIV1.PerformAction(
                action: .mailMarkRead(.init(messageIDs: ["m1"])), actor: PlainpostCoreRequestPolicy.browserExtensionActor,
                context: .init(attended: true, tainted: true), idempotencyKey: UUID().uuidString.lowercased(), undoTitle: "Mark Read")
            return .performAction(try AgentRequestSigning.signed(request, grantID: code.grantID, sequence: sequence, issuedAt: Date(), key: key))
        }

        // Read only: the extension may read; the core denies its change.
        let readOnlyKey = P256.Signing.PrivateKey()
        let readOnly = try XCTUnwrap(AgentClientPairingCode(
            clientName: "Browser extension", agentKey: Base64URL.encode(readOnlyKey.publicKey.x963Representation), kind: .browser))
        var approval = MCPClientApproval()
        approval.pairingCodeText = readOnly.text
        XCTAssertEqual(approval.code?.kind, .browser)
        // Send is opt-in: read, draft and change offered checked, send offered unchecked.
        XCTAssertEqual(approval.capabilities, [.read, .draft, .change], "the extension's classes offered checked")
        XCTAssertEqual(MCPClientsPresentation.defaultCapabilities(.browser), [.read, .draft, .change])
        XCTAssertTrue(MCPClientsPresentation.offeredCapabilities.contains(.send), "send is still offered")
        approval.capabilities = [.read]
        let request = try XCTUnwrap(approval.request(now: Date()))
        XCTAssertEqual(request.idempotencyKey, AgentGrantIdentity.idempotencyKey(agentKey: readOnly.agentKey, kind: .browser))
        XCTAssertNotEqual(request.idempotencyKey, AgentGrantIdentity.idempotencyKey(agentKey: readOnly.agentKey, kind: .mcp))
        let approvedReadOnly = await model.approve(approval)
        XCTAssertTrue(approvedReadOnly)
        let row = try XCTUnwrap(model.rows.first)
        XCTAssertEqual(row.id, readOnly.grantID, "the grant ID the native host derives from its key")
        XCTAssertEqual(row.kind, "Browser extension")
        XCTAssertEqual(AgentGrantIdentity.kind(of: try XCTUnwrap(model.grants.first)), .browser)
        guard case .actionResult(let denied) = try await core.coreSubmit(try markRead(readOnlyKey, readOnly, sequence: 1)) else {
            return XCTFail("no action result")
        }
        XCTAssertEqual(denied.status, .denied)
        XCTAssertEqual(denied.reason, "capability_not_granted")
        XCTAssertTrue(denied.changedMessageIDs.isEmpty)

        // With `change`: the open marks it read, as the browser extension under its grant.
        let key = P256.Signing.PrivateKey()
        let code = try XCTUnwrap(AgentClientPairingCode(
            clientName: "Browser extension", agentKey: Base64URL.encode(key.publicKey.x963Representation), kind: .browser))
        var full = MCPClientApproval()
        full.pairingCodeText = code.text
        let approvedFull = await model.approve(full)
        XCTAssertTrue(approvedFull)
        guard case .actionResult(let allowed) = try await core.coreSubmit(try markRead(key, code, sequence: 1)) else {
            return XCTFail("no action result")
        }
        XCTAssertEqual(allowed.verdict, .allow, "\(allowed)")
        XCTAssertEqual(allowed.changedMessageIDs, ["m1"])
        // A forged signature (another key under the approved grant) is refused before the policy.
        let forged = try await core.submitRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope(
            request: try markRead(P256.Signing.PrivateKey(), code, sequence: 2))))
        XCTAssertEqual(forged.error?.code, .forbidden)
        XCTAssertEqual(forged.error?.agentRefusal, .badSignature)

        // An ended approval says to use the extension again, which shows a new code.
        await model.revoke(code.grantID)
        XCTAssertEqual(full.problem(grants: model.grants), .keyEnded(clientName: "Browser extension", kind: .browser))
        XCTAssertTrue(MCPClientApproval.Problem.keyEnded(clientName: "x", kind: .browser).message.contains("Plainpost extension"))
        XCTAssertEqual(MCPClientsPresentation.capabilityTitle(.send, kind: .browser), "Send the replies you send from the extension")
    }

}
