import Foundation
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// What the MCP server checks before a read, a draft or a send request runs (security review B1; agent-actions
/// design, section 13): the client named by `--client` has a key here, the person approved that key in Plainpost's
/// Settings, the grant is in force, and it holds the class the tool needs. Mail changes are the action contract's,
/// which the core checks under the same grant; everything else stops here, fail-closed: no key, no grant, a grant that
/// ended, one without the class, or grants that can't be read, and nothing is read or written.
///
/// The grants are the core's (`AgentGrants`, a read, so the CLI's own reader core answers it), read for every call so
/// a revoke in Settings stops the next read. The gate bounds MCP clients, not other programs the same person runs
/// (design section 13, "Threat model").
struct MCPGrantGate {
    typealias Grants = () throws -> [CoreAPIV1.AgentGrant]
    /// Tests: the grants a core would list.
    typealias Source = @Sendable () throws -> [CoreAPIV1.AgentGrant]

    let keys: any MCPClientKeyStore
    let clientName: String
    let grants: Grants
    let now: @Sendable () -> Date

    /// Why a call was refused: the JSON-RPC error's `data.code` and message.
    struct Refusal: Error, Equatable {
        let code: String
        let message: String
    }

    /// The class each MCP tool needs that isn't an action-contract tool (those the core checks). Nil: not a tool this
    /// server runs, so it is answered as unknown before anything is read.
    static func capability(forTool name: String) -> CoreAPIV1.ActionCapability? {
        switch name {
        case "email.list_accounts", "email.list_mailboxes", "email.list_labels", "email.read", "email.read_thread",
             "email.smart_inbox", "email.search", "email.send_status":
            .read
        case "email.create_draft", "email.update_draft", "email.delete_draft", "email.sync_draft":
            .draft
        // A send request only asks: the person approves each one in Plainpost.
        case "email.request_send", "email.cancel_send_request":
            .send
        // Reading the answer to a change this client asked for (it reads only its own: `email.approval_status`).
        case "email.recategorize", "email.approval_status":
            .change
        default:
            nil
        }
    }

    /// Nil when the client may use `capability` now; else why not.
    func check(_ capability: CoreAPIV1.ActionCapability) -> Refusal? {
        let key: MCPClientKey
        do {
            guard let found = try keys.key(for: clientName) else {
                return Refusal(code: "NOT_PAIRED", message: "\(Self.notApproved) Run `plainpost mcp pair --client \(quotedName)` "
                    + "and approve its pairing code in Settings › Privacy › Connected clients. \(Self.nothingDone)")
            }
            key = found
        } catch {
            return Refusal(code: "KEY_UNAVAILABLE", message: "This MCP client's key couldn't be read. Pair it again with "
                + "`plainpost mcp pair --client \(quotedName) --new-key` and approve it in Plainpost Settings. \(Self.nothingDone)")
        }
        let all: [CoreAPIV1.AgentGrant]
        do {
            all = try grants()
        } catch {
            return Refusal(code: "APPROVAL_UNAVAILABLE",
                           message: "Plainpost couldn't check this MCP client's approval. Open Plainpost and try again. \(Self.nothingDone)")
        }
        guard let grant = all.first(where: { $0.grantID == key.grantID && $0.agentKey == key.agentKey }) else {
            let fingerprint = AgentGrantIdentity.fingerprint(agentKey: key.agentKey) ?? "unknown"
            return Refusal(code: "NOT_APPROVED", message: "\(Self.notApproved) Paste the code `plainpost mcp pair --client "
                + "\(quotedName)` printed into Settings › Privacy › Connected clients (key fingerprint \(fingerprint)). \(Self.nothingDone)")
        }
        let seconds = now().timeIntervalSince1970
        switch grant.state {
        case .active where grant.revokedAt == nil && grant.notBefore <= seconds && seconds < grant.expiresAt:
            break
        case .notYetValid:
            return Refusal(code: "NOT_APPROVED", message: "Not approved yet: this MCP client's approval in Plainpost doesn't "
                + "start until \(AgentRequestSigning.issuedAtString(Date(timeIntervalSince1970: grant.notBefore))). \(Self.nothingDone)")
        default:
            let ended = grant.state == .revoked || grant.revokedAt != nil ? "revoked" : "expired"
            return Refusal(code: "NOT_APPROVED", message: "Not approved: this MCP client's approval in Plainpost has ended "
                + "(\(ended)). Pair it again with `plainpost mcp pair --client \(quotedName) --new-key` and approve it in "
                + "Plainpost Settings. \(Self.nothingDone)")
        }
        guard grant.capabilities.contains(capability) else {
            return Refusal(code: "PERMISSION_DENIED", message: "This MCP client isn't approved to \(Self.words(capability)) in "
                + "Plainpost. To allow it, pair it again with `plainpost mcp pair --client \(quotedName) --new-key` and "
                + "approve that in Settings › Privacy › Connected clients. \(Self.nothingDone)")
        }
        // Reads, drafts and send requests can't yet be held to some accounts (they aren't on the action contract), so
        // a grant limited to some is refused them rather than read past its limit.
        guard grant.logicalMailboxIDs == nil else {
            return Refusal(code: "PERMISSION_DENIED", message: "This MCP client is approved for some accounts only, and "
                + "Plainpost can't yet hold its reads, drafts and send requests to them: approve it for all accounts to use "
                + "this tool. \(Self.nothingDone)")
        }
        return nil
    }

    static let notApproved = "Not approved: pair this client in Plainpost Settings."
    static let nothingDone = "Nothing was read or changed."

    private var quotedName: String { MCPActionCaller.quoted(clientName) }

    static func words(_ capability: CoreAPIV1.ActionCapability) -> String {
        switch capability {
        case .read: "read mail"
        case .draft: "write drafts"
        case .change: "change mail"
        case .send: "ask Plainpost to send"
        case .erase: "erase mail"
        }
    }
}

/// Tests: an MCP client paired (a software key) and approved for `capabilities` on every account from now for 30 days,
/// with the grant the core would list for it.
struct MCPTestApproval: Sendable {
    let keys: InMemoryMCPClientKeyStore
    let grants: MCPGrantGate.Source

    init(client: String = "default", capabilities: [CoreAPIV1.ActionCapability] = [.read, .draft, .change, .send],
         state: CoreAPIV1.AgentGrantState = .active, now: Date = Date()) {
        let keys = InMemoryMCPClientKeyStore()
        let key = (try? keys.makeKey(for: client))!
        let seconds = now.timeIntervalSince1970.rounded(.down)
        let grant = CoreAPIV1.AgentGrant(
            grantID: key.grantID, label: client, clientName: client, agentKey: key.agentKey, capabilities: capabilities,
            notBefore: seconds - 60, expiresAt: seconds + 30 * 86_400, issuedAt: seconds - 60,
            issuedBy: .init(origin: .human, surface: .ui), revokedAt: state == .revoked ? seconds - 1 : nil, state: state)
        self.keys = keys
        grants = { [grant] }
    }
}
