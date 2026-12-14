import Foundation
import PlainpostLocalAPI
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// What the Mac app's Local API checks before a route runs (agent-actions design, section 16; owner decision
/// 2026-11-21, option A): the request is signed by the browser extension's native host under a grant the person
/// approved in Settings › Privacy › Connected clients, the grant is in force, it is a browser extension's grant (its
/// ID derives from its key under the browser name space), and it holds the class the method needs:
/// - `read`: `mail.unreadList`, `mail.open`, `ai.summarize`, `draft.read`, and `sync.incrementalAll` (it fetches mail);
/// - `draft`: `reply.begin`, `draft.update`, `ai.draftReply`;
/// - `send`: `reply.send`, the extension user's approved send of their reply.
/// `session.status` says only that Plainpost is there and needs none. Mail changes are the action contract's: the
/// native host sends `mail.open`'s read state as a signed `PerformAction` (`mail.mark_read`, actor `agent` on
/// `local_api`) on its own service connection, and the core checks that under the same grant. Fail closed: no
/// signature, no grant, a grant that ended, a forged signature, a repeated sequence, a stale clock, grants that can't
/// be read, and nothing runs. The route reads the canonical frame that was checked, never the bytes as sent.
///
/// Reads, drafts and sends can't be held to some accounts (they aren't on the action contract), so a grant limited to
/// some is refused them, as MCP's are (`MCPGrantGate`). Replay: `issuedAt` within 5 minutes of the app's clock, and
/// each sequence taken once. The native host signs at least the clock in milliseconds (`AgentClientKeyRecord.next`),
/// so a sequence below the gate's start was signed before the app started: refused, so a request kept back from
/// before a restart never runs, with nothing persisted (Local API review N1). The host forwards concurrent requests,
/// which can arrive out of order, so each grant keeps the sequences it took within 5 minutes of milliseconds below its
/// highest (at most `seenLimit`): an unseen one there runs once, a seen one or one below is a repeat (N2). Only the
/// code-signed native host reaches the socket at all (`LocalAPIPeerPolicy`), and the changes it signs are the core's,
/// whose sequence is durable.
public final class LocalAPIGrantGate: LocalAPIRequestAuthorizing, @unchecked Sendable {
    public typealias Grants = @Sendable () throws -> [CoreAPIV1.AgentGrant]

    /// How far `issuedAt` may be from the app's clock, as the core allows a signed PerformAction.
    public static let allowedSkew: TimeInterval = 300

    /// The most sequences a grant keeps as seen; past it the lowest is dropped and nothing at or below it runs.
    static let seenLimit = 1_024

    /// A grant's sequences taken: none at or below `floor` runs, and `taken` holds those above it.
    private struct Seen {
        var floor: Int
        var highest: Int
        var taken: Set<Int> = []
    }

    private let grants: Grants
    private let now: @Sendable () -> Date
    private let lock = NSLock()
    /// The clock in milliseconds when the gate started, less one: a sequence at or below it was signed before.
    private let startFloor: Int
    private var seen: [String: Seen] = [:]

    /// `grants` reads the core's agent grants (`AgentGrants` on the app's reader core) at every request, so a revoke
    /// in Settings stops the next one.
    public init(grants: @escaping Grants, now: @escaping @Sendable () -> Date = { Date() }) {
        self.grants = grants
        self.now = now
        startFloor = Int((now().timeIntervalSince1970 * 1_000).rounded(.down)) - 1
    }

    /// The class `method` needs; nil for one that touches no mail.
    public static func capability(for method: LocalAPIMethod) -> CoreAPIV1.ActionCapability? {
        switch method {
        case .sessionStatus: nil
        case .mailUnreadList, .mailOpen, .aiSummarize, .draftRead, .syncIncrementalAll: .read
        case .replyBegin, .draftUpdate, .aiDraftReply: .draft
        case .replySend: .send
        }
    }

    public func authorize(_ request: Data, method: LocalAPIMethod) async throws -> Data {
        let parts: LocalAPIRequestSigning.Parts
        do {
            parts = try LocalAPIRequestSigning.parts(of: request)
        } catch {
            throw LocalAPIRouteError(code: .invalidRequest, safeMessage: "The request is invalid.")
        }
        guard parts.method == method.rawValue else {
            throw LocalAPIRouteError(code: .invalidRequest, safeMessage: "The request is invalid.")
        }
        guard let capability = Self.capability(for: method) else { return parts.body }
        guard let authorization = parts.authorization else { throw Self.refusal(.unsigned) }
        let all: [CoreAPIV1.AgentGrant]
        do {
            all = try grants()
        } catch {
            throw Self.refusal(.approvalUnavailable)
        }
        guard let grant = all.first(where: { $0.grantID == authorization.grantID }),
              AgentGrantIdentity.kind(of: grant) == .browser else { throw Self.refusal(.notApproved) }
        guard LocalAPIRequestSigning.isValid(parts, authorization: authorization, agentKey: grant.agentKey) else {
            throw Self.refusal(.badSignature)
        }
        let clock = now()
        guard let issuedAt = LocalAPIRequestSigning.date(authorization.issuedAt),
              abs(issuedAt.timeIntervalSince(clock)) <= Self.allowedSkew else { throw Self.refusal(.clockSkew) }
        let seconds = clock.timeIntervalSince1970
        switch grant.state {
        case .active where grant.revokedAt == nil && grant.notBefore <= seconds && seconds < grant.expiresAt:
            break
        case .notYetValid:
            throw Self.refusal(.notYetValid)
        default:
            throw Self.refusal(.approvalEnded)
        }
        guard grant.capabilities.contains(capability) else { throw Self.refusal(.classNotGranted, capability: capability) }
        guard grant.logicalMailboxIDs == nil else { throw Self.refusal(.limitedAccounts) }
        try claim(authorization.sequence, grantID: grant.grantID)
        return parts.body
    }

    /// Takes `sequence` for the grant once; a seen one, one signed before the gate started or one more than the
    /// window below the grant's highest is refused, nothing recorded.
    private func claim(_ sequence: Int, grantID: String) throws {
        let window = Int(Self.allowedSkew * 1_000)
        try lock.withLock {
            var grant = seen[grantID] ?? Seen(floor: startFloor, highest: startFloor)
            guard sequence > max(grant.floor, grant.highest - window), !grant.taken.contains(sequence) else {
                throw Self.refusal(.replayed)
            }
            grant.taken.insert(sequence)
            grant.highest = max(grant.highest, sequence)
            grant.floor = max(grant.floor, grant.highest - window)
            grant.taken = grant.taken.filter { $0 > grant.floor }
            if grant.taken.count > Self.seenLimit, let lowest = grant.taken.min() {
                grant.taken.remove(lowest)
                grant.floor = lowest
            }
            seen[grantID] = grant
        }
    }

    static let nothingDone = "Nothing was read or changed."

    /// The refusal for `reason`, in words the extension shows (the native host puts its pairing code in the first
    /// two's place).
    static func refusal(_ reason: LocalAPIRefusalReason, capability: CoreAPIV1.ActionCapability? = nil) -> LocalAPIRouteError {
        let message: String = switch reason {
        case .unsigned, .notApproved:
            "Not approved: approve the Plainpost extension in Plainpost's Settings › Privacy › Connected clients. \(nothingDone)"
        case .approvalEnded:
            "Not approved: the Plainpost extension's approval in Plainpost has ended. Approve it again in Settings › Privacy › Connected clients. \(nothingDone)"
        case .notYetValid:
            "Not approved yet: the Plainpost extension's approval in Plainpost doesn't start yet. \(nothingDone)"
        case .classNotGranted:
            "The Plainpost extension isn't approved to \(capability.map(words) ?? "do that") in Plainpost. To allow it, approve it again in Settings › Privacy › Connected clients. \(nothingDone)"
        case .limitedAccounts:
            "The Plainpost extension is approved for some accounts only, and Plainpost can't yet hold its reads, drafts and replies to them: approve it for all accounts. \(nothingDone)"
        case .badSignature:
            "Plainpost didn't accept the extension's signature as its approved key's. Approve it again in Settings › Privacy › Connected clients. \(nothingDone)"
        case .replayed:
            "Plainpost refused this request as a repeat of one it already took. Try again. \(nothingDone)"
        case .clockSkew:
            "Plainpost refused this request's time: check this Mac's clock is set automatically, then try again. \(nothingDone)"
        case .approvalUnavailable:
            "Plainpost couldn't check the extension's approval. Try again. \(nothingDone)"
        }
        return LocalAPIRouteError(code: .permissionDenied, safeMessage: message, reason: reason)
    }

    static func words(_ capability: CoreAPIV1.ActionCapability) -> String {
        switch capability {
        case .read: "read mail"
        case .draft: "write replies"
        case .change: "change mail"
        case .send: "send your replies"
        case .erase: "erase mail"
        }
    }
}
