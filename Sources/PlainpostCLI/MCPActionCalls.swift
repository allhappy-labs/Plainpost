import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// An MCP client's call of an action-contract tool (agent-actions slice 7; design sections 3.4 and 8): the tool's name
/// is the contract ID, its arguments the action's members. It goes to Plainpost Service's writer core as a
/// `PerformAction` signed with the client's key under its grant, as the outside agent the service stamps for the CLI's
/// connection (origin `agent`, surface `mcp`). The core checks the signature, the grant (capabilities, mailboxes,
/// expiry, revocation) and decides the policy; nothing here decides what the client may do.
struct MCPActionCaller: Sendable {
    let channel: (any PlainpostCoreRequestChannel)?
    let keys: any MCPClientKeyStore
    let clientName: String
    let now: @Sendable () -> Date

    /// The answer, as the server writes it: a tool result or a JSON-RPC error.
    enum Outcome {
        case result([String: Any])
        case error(code: Int, message: String, data: [String: Any])
    }

    /// A change Plainpost would hold for a person but couldn't (its approval queue for this client is full).
    static let needsApprovalMessage = "Needs approval in Plainpost, and this client already has as many changes waiting as it may: "
        + "wait for the person to answer them in Plainpost, then try again. Nothing was changed."
    /// A change held in Plainpost's approval queue (#71): nothing changed yet; the person approves or declines it.
    static let queuedForApprovalMessage = "Queued for approval in Plainpost: nothing changes until the person approves it there. "
        + "Poll email.approval_status with approval_id to learn the answer."

    func call(name: String, arguments: [String: Any]) async -> Outcome {
        guard let words = MCPActionToolWords.of(name) else {
            return .error(code: -32601, message: "Unknown MCP tool.", data: [:])
        }
        let action: MailActionsV1.Action
        do {
            action = try Self.action(name: name, arguments: arguments)
        } catch {
            return .error(code: -32602, message: "These arguments don't make a \(name) action: pass messageIDs\(words.members.filter(\.required).map { " and \($0.name)" }.joined()).", data: ["code": "VALIDATION_FAILED"])
        }
        let key: MCPClientKey
        do {
            guard let found = try keys.key(for: clientName) else {
                return .error(code: -32003, message: notPairedMessage, data: ["code": "NOT_PAIRED"])
            }
            key = found
        } catch {
            return .error(code: -32003, message: "This MCP client's key couldn't be read. \(pairAgainHint)",
                          data: ["code": "KEY_UNAVAILABLE"])
        }
        guard let channel else {
            return .error(code: -32003, message: PlainpostCLIRunnerMessages.serviceUnreachable,
                          data: ["code": "SERVICE_UNAVAILABLE"])
        }
        let request = CoreAPIV1.PerformAction(
            action: action, actor: Self.actor,
            // An outside agent is never there to answer a card, and the core can't see what else it read.
            context: .init(attended: false, tainted: true),
            idempotencyKey: UUID().uuidString.lowercased(),
            // The action's own words; the core puts the grant's label (the person's name for the client) before them
            // on the undo stack, so the change never reads as the person's (security review S4).
            undoTitle: words.title)
        // A used sequence (another server for this client signed one above it) or a stale clock (the request waited) is
        // signed again once, the same request under its idempotency key, at a new sequence and the current time.
        for attempt in 0..<2 {
            let envelope: Data
            do {
                let issuedAt = now()
                let signed = try AgentRequestSigning.signed(
                    request, grantID: key.grantID, sequence: try keys.nextSequence(for: clientName, now: issuedAt),
                    issuedAt: issuedAt, sign: key.sign)
                envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .performAction(signed)))
            } catch {
                return .error(code: -32003, message: "The request couldn't be signed. \(pairAgainHint)", data: ["code": "SIGNING_FAILED"])
            }
            let response: CoreAPIV1.ResponseEnvelope
            do {
                response = try JSONDecoder().decode(
                    CoreAPIV1.ResponseEnvelope.self, from: try await channel.performCoreRequest(envelope, submit: true))
            } catch let error as PlainpostServiceClientError {
                return Self.channelError(error)
            } catch {
                return .error(code: -32003, message: PlainpostCLIRunnerMessages.serviceUnreachable,
                              data: ["code": "SERVICE_UNAVAILABLE"])
            }
            if attempt == 0, !response.ok, response.error?.code == .forbidden,
               let refusal = response.error?.agentRefusal, refusal == .sequenceReplayed || refusal == .issuedAtSkew {
                continue
            }
            guard response.ok, case .actionResult(let result)? = response.result else {
                return coreError(response.error)
            }
            return outcome(result, name: name)
        }
        return coreError(nil)
    }

    /// The outside agent the CLI's connection speaks for (`PlainpostCoreRequestPolicy.stampedAgentActor`).
    static let actor = CoreAPIV1.ActionActor(origin: .agent, surface: .mcp)

    /// `arguments` as the action: `kind` is the tool's name, the members the generated decoder checks.
    static func action(name: String, arguments: [String: Any]) throws -> MailActionsV1.Action {
        if let kind = arguments["kind"], (kind as? String) != name { throw MCPActionArgumentError() }
        // The targets as the catalogue bounds them (the core checks them again).
        let maximum = MailActionsV1.catalog.first { $0.id == name }?.targets.max ?? 500
        guard let ids = arguments["messageIDs"] as? [String], !ids.isEmpty, ids.count <= maximum,
              Set(ids).count == ids.count else { throw MCPActionArgumentError() }
        var object = arguments
        object["kind"] = name
        guard JSONSerialization.isValidJSONObject(object) else { throw MCPActionArgumentError() }
        return try JSONDecoder().decode(MailActionsV1.Action.self, from: JSONSerialization.data(withJSONObject: object))
    }

    private var notPairedMessage: String {
        "This MCP client (\(clientName)) isn't paired with Plainpost: run `plainpost mcp pair --client \(Self.quoted(clientName))` "
            + "and approve it in Plainpost's Settings › Privacy › Connected clients. Nothing was changed."
    }

    private var pairAgainHint: String {
        "Pair it again with `plainpost mcp pair --client \(Self.quoted(clientName)) --new-key` and approve it in Plainpost. Nothing was changed."
    }

    /// The client's name as one shell word in a printed command (`AgentClientPairingCode.shellQuoted`).
    static func quoted(_ name: String) -> String {
        AgentClientPairingCode.shellQuoted(name)
    }

    /// The core's answer as the tool's result: what changed and what didn't. A queue verdict (more than the outside
    /// agent's limit, or a change that needs a person) is held in Plainpost's approval queue (#71): the result says so
    /// with the approval's ID, which `email.approval_status` reads. One the queue couldn't take is an error.
    func outcome(_ result: CoreAPIV1.ActionResult, name: String) -> Outcome {
        switch result.status {
        case .waitingForApproval:
            var payload: [String: Any] = [
                "action": name, "status": "queued_for_approval", "message": Self.queuedForApprovalMessage,
                "reason": result.reason ?? "queue", "targets": result.card.map { Int($0.targetCount) } ?? 0,
            ]
            if let id = result.approvalID { payload["approval_id"] = id }
            if let expires = result.approvalExpiresAt {
                payload["expires_at"] = AgentRequestSigning.issuedAtString(Date(timeIntervalSince1970: expires))
            }
            return .result(payload)
        case .denied where result.verdict == .queue && !Self.answeredApprovalReasons.contains(result.reason ?? ""),
             .needsConfirmation:
            return .error(code: -32003, message: Self.needsApprovalMessage,
                          data: ["code": "NEEDS_APPROVAL", "reason": result.reason ?? "queue"])
        case .denied:
            // A retry of a held change a person answered says how it ended: declined, expired, or refused at approval.
            let reason = result.reason ?? "denied"
            var data: [String: Any] = ["code": "PERMISSION_DENIED", "reason": reason]
            if let id = result.approvalID { data["approval_id"] = id }
            return .error(code: -32003, message: deniedMessage(reason), data: data)
        case .failed:
            let failures = Set(result.targets.compactMap(\.failure)).sorted()
            return .error(code: -32003,
                          message: failures.isEmpty ? "The change didn't go through." : failures.joined(separator: " "),
                          data: ["code": "OPERATION_FAILED", "targets": Self.targets(result)])
        case .done, .partial, .queued:
            var payload: [String: Any] = [
                "action": name, "status": result.status.rawValue, "targets": Self.targets(result),
            ]
            if let undo = result.undo {
                payload["undoable_until"] = AgentRequestSigning.issuedAtString(Date(timeIntervalSince1970: undo.expiresAt))
            }
            // A retry of a held change a person approved answers the approved run's result.
            if let id = result.approvalID { payload["approval_id"] = id }
            return .result(payload)
        }
    }

    /// The first of `records` held for the client whose grant is `grantID` (its actor names it); nil for another's.
    static func ownApproval(_ records: [CoreAPIV1.ActionApprovalRecord], grantID: String) -> CoreAPIV1.ActionApprovalRecord? {
        records.first { $0.actor.grantID == grantID }
    }

    static func approvalStatusJSON(_ record: CoreAPIV1.ActionApprovalRecord) -> [String: Any] {
        var payload: [String: Any] = [
            "approval_id": record.approvalID, "action": record.actionID, "state": record.state.rawValue,
            "targets": Int(record.card.targetCount),
            "expires_at": AgentRequestSigning.issuedAtString(Date(timeIntervalSince1970: record.expiresAt)),
        ]
        if let answered = record.answeredAt {
            payload["answered_at"] = AgentRequestSigning.issuedAtString(Date(timeIntervalSince1970: answered))
        }
        if let refusal = record.refusal { payload["refusal"] = refusal }
        if let result = record.result {
            payload["result"] = ["status": result.status.rawValue, "targets": Self.targets(result)] as [String: Any]
        }
        return payload
    }

    static func targets(_ result: CoreAPIV1.ActionResult) -> [[String: Any]] {
        result.targets.map { target in
            var row: [String: Any] = ["id": target.id, "outcome": target.outcome.rawValue]
            if let failure = target.failure { row["failure"] = failure }
            return row
        }
    }

    /// The reasons a retry of a held change answers once a person answered it (the core's approval queue, #71): a
    /// decline, an expiry, or the refusal the decision taken again at approval gave. Never "needs approval" again.
    static let answeredApprovalReasons: Set<String> = [
        "approval_denied", "approval_expired", "source_changed", "no_targets", "grant_revoked", "grant_expired",
        "grant_not_yet_valid", "grant_mailbox", "capability_not_granted", "not_permitted", "grant_required",
    ]

    private func deniedMessage(_ reason: String) -> String {
        switch reason {
        case "approval_denied":
            "The person declined this change in Plainpost's approval queue. Nothing was changed."
        case "approval_expired":
            "This change expired before anyone answered it in Plainpost's approval queue. Nothing was changed."
        case "source_changed":
            "The messages changed after this change was asked for, so Plainpost didn't make it. Nothing was changed."
        case "no_targets":
            "Those messages aren't in Plainpost any more. Nothing was changed."
        case "grant_revoked", "grant_expired":
            "This MCP client's approval in Plainpost has ended (\(reason)). \(pairAgainHint)"
        case "grant_not_yet_valid":
            "This MCP client's approval in Plainpost doesn't start yet. Nothing was changed."
        case "grant_mailbox":
            "This MCP client isn't approved for these messages' account in Plainpost. Nothing was changed."
        case "capability_not_granted":
            "This MCP client isn't approved to change mail in Plainpost. Nothing was changed."
        default:
            "Plainpost didn't allow this change (\(reason)). Nothing was changed."
        }
    }

    /// A refusal before the policy (`forbidden`, its `agentRefusal` saying why): an unknown grant (the client isn't
    /// approved), a signature that isn't the grant's key's, a sequence or clock refused again after the one re-sign;
    /// or the core's other errors.
    private func coreError(_ error: CoreAPIV1.CoreError?) -> Outcome {
        guard let error else {
            return .error(code: -32003, message: "Plainpost Service returned an unexpected result.", data: ["code": "OPERATION_FAILED"])
        }
        guard error.code == .forbidden else {
            return .error(code: -32003, message: error.message, data: ["code": "OPERATION_FAILED"])
        }
        switch error.agentRefusal {
        case .sequenceReplayed?:
            return .error(code: -32003,
                          message: "Plainpost refused this request as a repeat of one it already took: another MCP server for this client (\(clientName)) may be signing too. Try again. Nothing was changed.",
                          data: ["code": "REPLAYED"])
        case .issuedAtSkew?:
            return .error(code: -32003,
                          message: "Plainpost refused this request's time: check this Mac's clock is set automatically, then try again. Nothing was changed.",
                          data: ["code": "CLOCK_SKEW"])
        case .badSignature?:
            return .error(code: -32003,
                          message: "Plainpost didn't accept this MCP client's signature as its approved key's (key fingerprint \(fingerprint)). \(pairAgainHint)",
                          data: ["code": "BAD_SIGNATURE"])
        case .unknownGrant?, .unknown?, nil:
            return .error(code: -32003,
                          message: "Plainpost didn't accept this MCP client's request: approve the client in Plainpost's Settings › Privacy › Connected clients (key fingerprint \(fingerprint)), or pair it again. Nothing was changed.",
                          data: ["code": "NOT_APPROVED"])
        }
    }

    private var fingerprint: String {
        ((try? keys.key(for: clientName)) ?? nil).flatMap { AgentGrantIdentity.fingerprint(agentKey: $0.agentKey) } ?? "unknown"
    }

    static func channelError(_ error: PlainpostServiceClientError) -> Outcome {
        switch error {
        case .invalidRequest:
            .error(code: -32003, message: "Plainpost Service refused the request. Nothing was changed.", data: ["code": "INVALID_REQUEST"])
        case .clientUnauthorized:
            .error(code: -32003, message: "Plainpost Service didn't accept this command-line tool. Nothing was changed.", data: ["code": "PERMISSION_DENIED"])
        default:
            .error(code: -32003, message: PlainpostCLIRunnerMessages.serviceUnreachable, data: ["code": "SERVICE_UNAVAILABLE"])
        }
    }
}

struct MCPActionArgumentError: Error {}

enum PlainpostCLIRunnerMessages {
    static let serviceUnreachable = "Plainpost Service isn't reachable, so nothing was changed. Open Plainpost and try again."
}
