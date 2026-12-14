import Dispatch
import Foundation
import PlainpostLocalAPI
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The browser extension's native host as an outside client under a grant (agent-actions design, section 16; owner
/// decision 2026-11-21, option A). It holds a P-256 key in this Mac's Secure Enclave (`AgentClientKeys`, kind
/// `browser`, in `BrowserClients/` beside Plainpost's database), shows its pairing code for the person to approve in
/// Settings › Privacy › Connected clients, and signs every frame it forwards to the app's Local API
/// (`LocalAPIRequestSigning`), whose gate checks it against the grant (`LocalAPIGrantGate`). `mail.open`'s read state
/// is a change: the host sends it as a signed `PerformAction` (`mail.mark_read`, actor `agent` on `local_api`) on its
/// own service connection, and the core decides it under the same grant (a read-only grant reads the message and leaves
/// it unread).
public struct BrowserHostGrant: Sendable {
    /// The one client the native host speaks for: the grant's client name and Settings' default label.
    public static let clientName = "Browser extension"

    public let keys: any AgentClientKeyStore
    public let now: @Sendable () -> Date

    public init(keys: any AgentClientKeyStore, now: @escaping @Sendable () -> Date = { Date() }) {
        self.keys = keys
        self.now = now
    }

    /// The installed host's keys: `BrowserClients/` in Plainpost's data directory (beside its database and the Local
    /// API's socket).
    public static func installed(homeDirectory: URL) -> BrowserHostGrant {
        BrowserHostGrant(keys: SecureEnclaveAgentClientKeyStore(
            directory: homeDirectory.appendingPathComponent(
                "Library/Application Support/Plainpost/BrowserClients", isDirectory: true),
            kind: .browser))
    }

    /// The host's key, made when it has none or its record is damaged, or remade when it is still the key of
    /// `replacing`, a grant whose approval ended. Checked and made under the record's `flock` (`currentKey`), so the
    /// host's concurrent first requests, and two host processes the browser started, make one key (Local API review
    /// N3), and a rotation two of them saw the need for makes one new key.
    public func key(replacing grantID: String? = nil) throws -> AgentClientKey {
        try keys.currentKey(for: Self.clientName, replacing: grantID)
    }

    /// What `PlainpostBrowserBridge --pair` prints and an unapproved request's refusal says: the pairing code and the
    /// key's fingerprint. It never rotates the key: any process of the person's can run the host (Local API review N6).
    public func pairingCode() throws -> AgentClientPairingCode {
        guard let code = try key().pairingCode else { throw AgentClientKeyStoreError.unreadable }
        return code
    }

    /// `frame` signed under the host's grant at the next sequence; nil when the host has no key and can't make one.
    func signed(_ frame: Data) throws -> Data? {
        guard let key = try? key() else { return nil }
        let issuedAt = now()
        return try LocalAPIRequestSigning.signed(
            frame, grantID: key.grantID, sequence: keys.nextSequence(for: Self.clientName, now: issuedAt),
            issuedAt: issuedAt, sign: key.sign)
    }

    /// A signed `PerformAction` for `action` as the browser extension, at the next sequence.
    func signed(_ request: CoreAPIV1.PerformAction) throws -> CoreAPIV1.PerformAction {
        let key = try key()
        let issuedAt = now()
        return try AgentRequestSigning.signed(
            request, grantID: key.grantID, sequence: keys.nextSequence(for: Self.clientName, now: issuedAt),
            issuedAt: issuedAt, sign: key.sign)
    }

    /// The words an unapproved request answers with: where to approve the extension, and its pairing code.
    func approvalMessage(lead: String) -> String {
        guard let code = try? pairingCode() else {
            return "\(lead) This Mac can't keep the Plainpost extension's key, so it can't be approved here. Nothing was read or changed."
        }
        return "\(lead) In Plainpost, open Settings › Privacy › Connected clients, choose Approve Client… and paste this "
            + "pairing code: \(code.text) (key fingerprint \(code.fingerprint)). Nothing was read or changed."
    }

    /// The pairing code on its own, which an unapproved request's refusal carries beside its words (`error.pairing`) so
    /// the extension shows it with a copy button (#81); nil when the host has no key to pair.
    func approvalPairing() -> [String: String]? {
        guard let code = try? pairingCode() else { return nil }
        return ["code": code.text, "fingerprint": code.fingerprint]
    }
}

/// What the native host does with each frame the extension sends (`BrowserBridgeRuntime`'s `forward`): sign it, send it
/// to the app's Local API, and answer with the app's response, put in the extension's words where the app refused the
/// grant. A request refused as a repeat or for a stale clock is signed again once; one refused because the approval
/// ended makes a new key, whose pairing code the answer shows. After a `mail.open` that read an unread message, its
/// read state is the signed `PerformAction` the core decides.
public struct BrowserHostForwarder: Sendable {
    public typealias Send = @Sendable (Data) throws -> Data

    let grant: BrowserHostGrant
    let send: Send
    let channel: (any PlainpostCoreRequestChannel)?
    /// How long the read state may take before the open answers without it.
    let readStateTimeout: DispatchTimeInterval

    public init(grant: BrowserHostGrant, send: @escaping Send, channel: (any PlainpostCoreRequestChannel)?,
                readStateTimeout: DispatchTimeInterval = .seconds(10)) {
        self.grant = grant
        self.send = send
        self.channel = channel
        self.readStateTimeout = readStateTimeout
    }

    /// The app's answer to `request`, as the extension reads it. Throws only when the app can't be reached.
    public func forward(_ request: Data) throws -> Data {
        guard let header = try? JSONDecoder().decode(LocalAPIRequestHeader.self, from: request),
              let unsigned = try? LocalAPIRequestSigning.unsigned(request) else {
            return BrowserBridgeResponse.invalidRequest()
        }
        // Only what touches mail needs the grant; the rest goes unsigned (never with an authorization of the
        // extension's own).
        guard header.method != .sessionStatus else { return try send(unsigned) }
        // Unsigned when the host has no key and can't make one (or can't keep its sequence): the app refuses it.
        let sign = { (try? grant.signed(request)).flatMap { $0 } ?? unsigned }
        var frame = sign()
        var response = try send(frame)
        switch Self.refusal(in: response) {
        case .replayed?, .clockSkew?:
            frame = sign()
            response = try send(frame)
        default:
            break
        }
        if Self.refusal(in: response) == .approvalEnded,
           let ended = (try? LocalAPIRequestSigning.parts(of: frame))?.authorization?.grantID {
            // A key is one grant: an approval that ended needs a new key, and the person approves that one (once: a
            // request signed before another made the new key leaves it, checked under the record's lock). The app's
            // answer is the only thing that rotates the key.
            _ = try? grant.key(replacing: ended)
        }
        switch Self.refusal(in: response) {
        case .unsigned?, .notApproved?, .badSignature?:
            return Self.replacingMessage(in: response, with: grant.approvalMessage(
                lead: "Not approved: the Plainpost extension isn't approved in Plainpost yet."), pairing: grant.approvalPairing())
        case .approvalEnded?:
            return Self.replacingMessage(in: response, with: grant.approvalMessage(
                lead: "Not approved: the Plainpost extension's approval in Plainpost has ended."), pairing: grant.approvalPairing())
        default:
            break
        }
        if header.method == .mailOpen { return markingRead(response) }
        return response
    }

    /// The refusal reason of a failed response from the app; nil for anything else.
    static func refusal(in response: Data) -> LocalAPIRefusalReason? {
        guard let failure = try? JSONDecoder().decode(LocalAPIFailure.self, from: response), !failure.ok else { return nil }
        return failure.error.reason
    }

    static func replacingMessage(in response: Data, with message: String, pairing: [String: String]? = nil) -> Data {
        guard var object = (try? JSONSerialization.jsonObject(with: response)) as? [String: Any],
              var error = object["error"] as? [String: Any] else { return response }
        error["message"] = message
        if let pairing { error["pairing"] = pairing }
        object["error"] = error
        return (try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])) ?? response
    }

    /// An open's answer with the message marked read when the core made the change; as it was otherwise (the grant
    /// holds no `change`, the service isn't there, the change failed or is only queued: the message is unread).
    func markingRead(_ response: Data) -> Data {
        guard let object = (try? JSONSerialization.jsonObject(with: response)) as? [String: Any],
              object["ok"] as? Bool == true, var result = object["result"] as? [String: Any],
              result["isSeen"] as? Bool == false, let messageID = result["id"] as? String,
              markRead(messageID) else { return response }
        result["isSeen"] = true
        var marked = object
        marked["result"] = result
        return (try? JSONSerialization.data(withJSONObject: marked, options: [.sortedKeys])) ?? response
    }

    /// `mail.mark_read` on `messageID` as the browser extension, signed under its grant; true when the core marked it
    /// (its target done, not queued).
    func markRead(_ messageID: String) -> Bool {
        guard let channel else { return false }
        let request = CoreAPIV1.PerformAction(
            action: .mailMarkRead(.init(messageIDs: [messageID])),
            actor: PlainpostCoreRequestPolicy.browserExtensionActor,
            // The person opened it in the extension; the core taints every outside agent's run itself.
            context: .init(attended: true, tainted: true),
            // No undo title: the open is the person's, which makes no undo entry (the core makes none for this
            // either, Local API review S2), so Cmd-Z keeps undoing the person's last change.
            idempotencyKey: UUID().uuidString.lowercased())
        let grant = grant
        let outcome = BlockingResult<Bool>()
        let finished = DispatchSemaphore(value: 0)
        Task.detached {
            defer { finished.signal() }
            // A used sequence or a stale clock is signed again once, under the same idempotency key.
            for attempt in 0..<2 {
                guard let signed = try? grant.signed(request),
                      let envelope = try? JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .performAction(signed))),
                      let raw = try? await channel.performCoreRequest(envelope, submit: true),
                      let response = try? JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw) else { return }
                if attempt == 0, !response.ok, response.error?.code == .forbidden,
                   let refusal = response.error?.agentRefusal, refusal == .sequenceReplayed || refusal == .issuedAtSkew {
                    continue
                }
                guard response.ok, case .actionResult(let result)? = response.result else { return }
                // Only a done target is read: a queued one waits for the Node or its outcome isn't known yet, so the
                // open answers it as it is, unread (Local API review N5).
                outcome.set(result.targets.contains { $0.id == messageID && $0.outcome == .done })
                return
            }
        }
        guard finished.wait(timeout: .now() + readStateTimeout) == .success else { return false }
        return outcome.value ?? false
    }
}

private final class BlockingResult<Value: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Value?

    var value: Value? { lock.withLock { stored } }

    func set(_ value: Value) {
        lock.withLock { stored = value }
    }
}
