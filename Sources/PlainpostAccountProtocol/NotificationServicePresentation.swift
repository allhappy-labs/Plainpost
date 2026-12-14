import CryptoKit
import Foundation

/// The local privacy choice applied after an envelope has been authenticated.
/// The extension never attempts to infer this from untrusted notification data.
public enum NotificationPreviewPolicy: String, Codable, Equatable, Sendable {
    case rich
    case senderAndSubject
    case generic
    case off
}

public struct NotificationPresentation: Equatable, Sendable {
    public let title: String?
    public let subtitle: String?
    public let body: String
    public let badge: NSNumber?
    public let threadIdentifier: String?
    public let categoryIdentifier: String?
    public let deepLinkToken: String?
    public let mailboxToken: String?
    public let threadToken: String?
    public let messageToken: String?
    /// Mail this device's filter (Important / None, or a kind turned off) keeps quiet: the
    /// extension shows it with its real text, silently. iOS can't hide a push without Apple's
    /// filtering entitlement; a blanked one shows the generic "New mail is available." instead.
    public let isQuiet: Bool
    /// New mail's sender, for the notification's photo (a communication notification): the
    /// name its title shows and the From address the photo is found by. Nil unless the
    /// preview names the sender (Rich, Sender and Subject) and the mail has an address, and nil
    /// for quiet (filtered) mail: a communication notification may break through Focus.
    public let senderName: String?
    public let senderAddress: String?

    public static let fallback = NotificationPresentation(
        title: nil,
        subtitle: nil,
        body: "New mail is available.",
        badge: nil,
        threadIdentifier: nil,
        categoryIdentifier: nil,
        deepLinkToken: nil
    )

    public init(title: String?, subtitle: String? = nil, body: String, badge: NSNumber? = nil, threadIdentifier: String? = nil, categoryIdentifier: String? = nil, deepLinkToken: String? = nil, mailboxToken: String? = nil, threadToken: String? = nil, messageToken: String? = nil, isQuiet: Bool = false, senderName: String? = nil, senderAddress: String? = nil) {
        self.title = title
        self.subtitle = subtitle
        self.body = body
        self.badge = badge
        self.threadIdentifier = threadIdentifier
        self.categoryIdentifier = categoryIdentifier
        self.deepLinkToken = deepLinkToken
        self.mailboxToken = mailboxToken
        self.threadToken = threadToken
        self.messageToken = messageToken
        self.isQuiet = isQuiet
        self.senderName = senderName
        self.senderAddress = senderAddress
    }
}

/// Durable recipient-side authority for one logical mailbox. The extension
/// stores a bounded array of these records in the shared device-only
/// keychain; no local provider account or mailbox path is part of the key.
public struct NotificationMailboxContextRecord: Codable, Equatable, Sendable {
    /// The mailbox coordinate of a Node-account iPhone's one context (`nodeAccountContext`):
    /// any mailbox of its Sync Node. Never a real logical mailbox ID (those are digests).
    public static let anyMailbox = Data(repeating: 0xff, count: 32)

    public let logicalMailboxID: Data
    public let recipientAgreementPrivateKey: Data
    public let recipientDeviceID: String
    public let producerDeviceID: String
    public let producerSigningPublicKey: Data
    public let assignmentGeneration: UInt64
    public let trustEpoch: UInt64
    public let trustRevision: UInt64
    public let trustHead: Data
    public let policy: NotificationPreviewPolicy
    /// The membership (its account ID) whose Node this context is for (#76: one per membership); nil in one an earlier
    /// build saved.
    public let accountID: PlainpostAccountID?

    public init(logicalMailboxID: Data, recipientAgreementPrivateKey: Data, recipientDeviceID: String, producerDeviceID: String, producerSigningPublicKey: Data, assignmentGeneration: UInt64, trustEpoch: UInt64, trustRevision: UInt64, trustHead: Data, policy: NotificationPreviewPolicy, accountID: PlainpostAccountID? = nil) throws {
        guard logicalMailboxID.count == 32, logicalMailboxID.contains(where: { $0 != 0 }),
              recipientAgreementPrivateKey.count == 32,
              (try? AccountDeviceID(recipientDeviceID)) != nil,
              (try? AccountDeviceID(producerDeviceID)) != nil,
              AccountP256SEC1Validator.isValidUncompressedPoint(producerSigningPublicKey),
              assignmentGeneration > 0, trustEpoch > 0, trustRevision > 0,
              trustHead.count == 32, trustHead.contains(where: { $0 != 0 }) else {
            throw RichNotificationEnvelopeError.invalidEnvelope
        }
        self.logicalMailboxID = logicalMailboxID
        self.recipientAgreementPrivateKey = recipientAgreementPrivateKey
        self.recipientDeviceID = recipientDeviceID
        self.producerDeviceID = producerDeviceID
        self.producerSigningPublicKey = producerSigningPublicKey
        self.assignmentGeneration = assignmentGeneration
        self.trustEpoch = trustEpoch
        self.trustRevision = trustRevision
        self.trustHead = trustHead
        self.policy = policy
        self.accountID = accountID
    }
}

public extension NotificationMailboxContextRecord {
    /// At most this many Node contexts are saved (one per membership whose Node pushes here, #76).
    static let maximumNodeContexts = 16

    /// The saved Node contexts: the list the app saves (#76), or the one record an earlier build saved.
    static func decodeNodeContexts(_ data: Data) throws -> [NotificationMailboxContextRecord] {
        if let list = try? JSONDecoder().decode([NotificationMailboxContextRecord].self, from: data) {
            guard list.count <= maximumNodeContexts else { throw RichNotificationEnvelopeError.invalidEnvelope }
            return list
        }
        return [try JSONDecoder().decode(NotificationMailboxContextRecord.self, from: data)]
    }

    /// The list as the app saves it.
    static func encodeNodeContexts(_ list: [NotificationMailboxContextRecord]) throws -> Data {
        guard list.count <= maximumNodeContexts else { throw RichNotificationEnvelopeError.invalidEnvelope }
        return try JSONEncoder().encode(list)
    }
}

public protocol NotificationReplayProtecting: Sendable {
    /// Claims an opaque replay identifier. `false` means it was already seen.
    func claim(_ replayID: Data) -> Bool
}

public final class InMemoryNotificationReplayStore: NotificationReplayProtecting, @unchecked Sendable {
    public static let lifetime: TimeInterval = 24 * 60 * 60
    private let lock = NSLock()
    private var values: [Data: Date] = [:]
    private let capacity: Int
    private let clock: @Sendable () -> Date

    public init(capacity: Int = 128, clock: @escaping @Sendable () -> Date = { Date() }) {
        self.capacity = max(1, capacity)
        self.clock = clock
    }

    public func claim(_ replayID: Data) -> Bool {
        guard replayID.count == 32 else { return false }
        lock.lock(); defer { lock.unlock() }
        let now = clock()
        values = values.filter { now.timeIntervalSince($0.value) < Self.lifetime }
        guard values[replayID] == nil else { return false }
        if values.count >= capacity,
           let oldest = values.min(by: { left, right in
               if left.value != right.value { return left.value < right.value }
               return left.key.lexicographicallyPrecedes(right.key)
           }) {
            values.removeValue(forKey: oldest.key)
        }
        values[replayID] = now
        return true
    }
}

#if canImport(Security)
import Security

/// Shared device-only state used by the app and the notification extension.
/// The access group is supplied by the extension target; no App Group or
/// synchronizable Keychain item is required for the encrypted envelope path.
public final class NotificationSharedKeychainStore: @unchecked Sendable {
    static let managedAccounts = [
        "agreementPrivateKey", "agreementPublicKey", "attestKeyID", "pendingAttestation",
        "routingHandle", "recipientDeviceID", "nodeDeviceID", "nodeSigningPublicKey",
        "trustEpoch", "trustRevision", "trustHead", "previewPolicy", "deepLinkMapping",
        "registrationState", "mailboxContexts", "kindPreferences", "nodeAccountContext", "mailFilter",
        NotificationBadgeLedger.account,
    ]
    private let service: String
    private let accessGroup: String?

    public init(service: String = "com.marynavdovenko.Plainpost.notifications", accessGroup: String? = nil) {
        self.service = service
        self.accessGroup = accessGroup
    }

    public func load(account: String) throws -> Data? {
        var query = baseQuery(account: account)
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data else { throw NotificationSharedStateError.unavailable }
        return data
    }

    public func save(_ value: Data, account: String) throws {
        guard !value.isEmpty else { throw NotificationSharedStateError.invalid }
        let query = baseQuery(account: account)
        let attributes: [String: Any] = [
            kSecValueData as String: value,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
            kSecAttrSynchronizable as String: false,
        ]
        let update = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        if update == errSecSuccess { return }
        guard update == errSecItemNotFound else { throw NotificationSharedStateError.unavailable }
        var add = query
        add.merge(attributes) { _, replacement in replacement }
        guard SecItemAdd(add as CFDictionary, nil) == errSecSuccess else { throw NotificationSharedStateError.unavailable }
    }

    /// Atomically claims a replay account. Keychain's duplicate-item result
    /// is the cross-process compare-and-set; no process-local lock is used.
    func addIfAbsent(_ value: Data, account: String) throws -> Bool {
        guard !value.isEmpty else { throw NotificationSharedStateError.invalid }
        var query = baseQuery(account: account)
        query[kSecValueData as String] = value
        query[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let status = SecItemAdd(query as CFDictionary, nil)
        if status == errSecDuplicateItem { return false }
        guard status == errSecSuccess else { throw NotificationSharedStateError.unavailable }
        return true
    }

    fileprivate struct ReplayRecord {
        let account: String
        let creationDate: Date?
    }

    fileprivate func replayRecords() throws -> [ReplayRecord] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecMatchLimit as String: kSecMatchLimitAll,
            kSecReturnAttributes as String: true,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
        if let accessGroup { query[kSecAttrAccessGroup as String] = accessGroup }
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess, let records = result as? [[String: Any]] else { throw NotificationSharedStateError.unavailable }
        return records.compactMap { record in
            guard let account = record[kSecAttrAccount as String] as? String, account.hasPrefix("replay.") else { return nil }
            return ReplayRecord(account: account, creationDate: record[kSecAttrCreationDate as String] as? Date)
        }
    }

    func delete(account: String) throws {
        let status = SecItemDelete(baseQuery(account: account) as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw NotificationSharedStateError.unavailable }
    }

    /// Removes all app/notification-extension registration material and every
    /// replay marker from this device-only shared group. Account deletion is a
    /// terminal boundary, so retaining any one of these values could let a
    /// deleted account survive a later process launch.
    public func purgeAll() throws {
        for account in Self.managedAccounts { try delete(account: account) }
        for record in try replayRecords() { try delete(account: record.account) }
    }

    private func baseQuery(account: String) -> [String: Any] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
        if let accessGroup { query[kSecAttrAccessGroup as String] = accessGroup }
        return query
    }
}

public extension NotificationSharedKeychainStore {
    func loadKindPreferences() -> NotificationKindPreferences {
        guard let data = try? load(account: "kindPreferences"),
              let value = try? JSONDecoder().decode(NotificationKindPreferences.self, from: data) else { return NotificationKindPreferences() }
        return value
    }

    func saveKindPreferences(_ value: NotificationKindPreferences) throws {
        try save(try JSONEncoder().encode(value), account: "kindPreferences")
    }

    /// The saved filter, or none, or that it can't be read (`NotificationMailFilterLoad`).
    func loadMailFilterState() -> NotificationMailFilterLoad {
        .read { try load(account: "mailFilter") }
    }

    /// Throws when the keychain can't be read (say, before the first unlock); a record that
    /// can't be decoded reads as none, so the next save replaces it.
    func loadMailFilterThrowing() throws -> NotificationMailFilterRecord? {
        guard let data = try load(account: "mailFilter") else { return nil }
        return try? JSONDecoder().decode(NotificationMailFilterRecord.self, from: data)
    }

    func saveMailFilter(_ value: NotificationMailFilterRecord) throws {
        try save(try JSONEncoder().encode(value), account: "mailFilter")
    }
}

public enum NotificationSharedStateError: Error, Equatable, Sendable { case unavailable, invalid }

protocol NotificationReplayAtomicStoring: Sendable {
    func addIfAbsent(_ replayID: Data) throws -> Bool
    func prune(maximum: Int, preserving replayID: Data) throws
    func purgeExpired(before: Date) throws
}

private final class KeychainNotificationReplayBacking: NotificationReplayAtomicStoring, @unchecked Sendable {
    private let store: NotificationSharedKeychainStore
    init(store: NotificationSharedKeychainStore) { self.store = store }

    func addIfAbsent(_ replayID: Data) throws -> Bool {
        try store.addIfAbsent(Data([1]), account: NotificationReplayKeychainStore.accountName(for: replayID))
    }

    func prune(maximum: Int, preserving replayID: Data) throws {
        let records = try store.replayRecords()
        guard records.count > maximum else { return }
        let preserved = NotificationReplayKeychainStore.accountName(for: replayID)
        let removable = records
            .filter { $0.account != preserved }
            .sorted {
                switch ($0.creationDate, $1.creationDate) {
                case let (left?, right?) where left != right:
                    return left < right
                case (nil, .some):
                    return false
                case (.some, nil):
                    return true
                default:
                    return $0.account < $1.account
                }
            }
        let removeCount = min(records.count - maximum, removable.count)
        for record in removable.prefix(removeCount) { try store.delete(account: record.account) }
    }

    func purgeExpired(before date: Date) throws {
        let cutoff = date.addingTimeInterval(-InMemoryNotificationReplayStore.lifetime)
        for record in try store.replayRecords() {
            if let created = record.creationDate, created <= cutoff { try store.delete(account: record.account) }
        }
    }
}

public final class NotificationReplayKeychainStore: NotificationReplayProtecting, @unchecked Sendable {
    private let backing: any NotificationReplayAtomicStoring
    private let clock: @Sendable () -> Date

    public init(store: NotificationSharedKeychainStore = NotificationSharedKeychainStore()) {
        backing = KeychainNotificationReplayBacking(store: store)
        clock = { Date() }
    }
    init(backing: any NotificationReplayAtomicStoring, clock: @escaping @Sendable () -> Date = { Date() }) { self.backing = backing; self.clock = clock }

    static func accountName(for replayID: Data) -> String {
        "replay.\(AccountWireCodec.encodeBase64URL(replayID))"
    }

    public func claim(_ replayID: Data) -> Bool {
        guard replayID.count == 32 else { return false }
        try? backing.purgeExpired(before: clock())
        guard (try? backing.addIfAbsent(replayID)) == true else { return false }
        try? backing.prune(maximum: 128, preserving: replayID)
        return true
    }
}
#endif

/// Why a push keeps the producer's generic "New mail is available." alert. Each value is a
/// fixed, content-free label the extension logs publicly: never mail, keys, or tokens.
public enum NotificationFallbackReason: String, Error, CaseIterable, Equatable, Sendable {
    /// The app saved no Node account context for the extension (not in Sync Node mode).
    case noContextSaved = "no-context-saved"
    /// The keychain wouldn't return the saved context (say, before the first unlock).
    case contextUnreadable = "context-unreadable"
    /// The saved context didn't decode.
    case contextUndecodable = "context-undecodable"
    /// The saved context is not the Node account's one any-mailbox context.
    case contextNotNodeAccount = "context-not-node-account"
    /// No saved context is for the Node and device the push names (#76: one per membership).
    case noContextForNode = "no-context-for-node"
    /// The saved context's IDs or keys are invalid.
    case contextInvalid = "context-invalid"
    /// The authenticated local preview policy is Off.
    case policyOff = "policy-off"
    /// The push carries no envelope field.
    case noEnvelopeField = "no-envelope-field"
    /// The envelope field is not base64url.
    case envelopeUndecodable = "envelope-undecodable"
    /// The envelope is larger than the protocol allows.
    case envelopeTooLarge = "envelope-too-large"
    /// The envelope bytes don't parse as a PPN2 envelope.
    case envelopeMalformed = "envelope-malformed"
    /// The envelope names another recipient device: this iPhone's registration changed.
    case envelopeForAnotherDevice = "envelope-for-another-device"
    /// The envelope names another producer than the Node this iPhone trusts.
    case envelopeFromAnotherProducer = "envelope-from-another-producer"
    /// The envelope is expired or not yet valid on this device's clock.
    case envelopeExpired = "envelope-expired"
    /// The signature or decryption failed (keys rotated, or a forged envelope).
    case openOrSignatureFailed = "open-or-signature-failed"
    /// Sealed at another trust epoch than this device registered.
    case trustEpochMismatch = "trust-epoch-mismatch"
    /// Sealed at another trust revision than this device registered.
    case trustRevisionMismatch = "trust-revision-mismatch"
    /// Sealed at another trust head than this device registered.
    case trustHeadMismatch = "trust-head-mismatch"
    /// The envelope's replay ID was already claimed.
    case replayAlreadyClaimed = "replay-already-claimed"
    /// Rendering threw.
    case threw = "threw"
}

/// What the extension shows for one push, and why when it is the fallback.
public enum NotificationRenderOutcome: Equatable, Sendable {
    case presented(NotificationPresentation)
    case fallback(NotificationFallbackReason)

    public var presentation: NotificationPresentation {
        switch self {
        case let .presented(presentation): return presentation
        case .fallback: return .fallback
        }
    }

    public var fallbackReason: NotificationFallbackReason? {
        if case let .fallback(reason) = self { return reason }
        return nil
    }
}

public enum NotificationServicePresentation {
    /// The sender as the app's own new-mail alert shows it: the display name
    /// of a `Name <address>` sender, else the address.
    public static func newMailSender(_ sender: String) -> String {
        let trimmed = sender.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let open = trimmed.lastIndex(of: "<"), trimmed.hasSuffix(">") else { return trimmed }
        let name = trimmed[..<open].trimmingCharacters(in: .whitespacesAndNewlines)
            .trimmingCharacters(in: CharacterSet(charactersIn: "\""))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if !name.isEmpty { return name }
        return String(trimmed[trimmed.index(after: open)..<trimmed.index(before: trimmed.endIndex)])
    }

    /// The address new mail's photo is found by: the sealed From hint, else the address in a
    /// `Name <address>` sender. Nil without one.
    public static func newMailSenderAddress(sender: String, fromHint: String?) -> String? {
        if let hint = fromHint?.trimmingCharacters(in: .whitespacesAndNewlines), hint.contains("@") { return hint }
        let trimmed = sender.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let open = trimmed.lastIndex(of: "<"), trimmed.hasSuffix(">") else {
            return trimmed.contains("@") && !trimmed.contains(where: \.isWhitespace) ? trimmed : nil
        }
        let address = trimmed[trimmed.index(after: open)..<trimmed.index(before: trimmed.endIndex)]
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return address.contains("@") ? address : nil
    }

    /// "Subject — preview", as the app's own new-mail alert.
    public static func newMailBody(subject: String, preview: String) -> String {
        let subject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        let preview = preview.trimmingCharacters(in: .whitespacesAndNewlines)
        return [subject.isEmpty ? "(No subject)" : subject, preview].filter { !$0.isEmpty }.joined(separator: " — ")
    }

    public static let fallback = NotificationPresentation.fallback

    /// The extension may blank an APNs alert only when the authenticated local
    /// policy is Off. Authentication, expiry, replay, and trust failures must
    /// retain the provider's fixed generic fallback.
    public static func shouldSuppressFallback(policy: NotificationPreviewPolicy) -> Bool {
        policy == .off
    }

    public static func groupIdentifier(mailboxToken: String, threadToken: String) -> String? {
        guard !mailboxToken.isEmpty, !threadToken.isEmpty,
              mailboxToken.utf8.count <= 256, threadToken.utf8.count <= 256,
              !mailboxToken.contains(where: { $0 == "\0" || $0.isNewline }),
              !threadToken.contains(where: { $0 == "\0" || $0.isNewline }) else { return nil }
        let input = Data((mailboxToken + "\u{0}" + threadToken).utf8)
        let digest = Data(SHA256.hash(data: input))
        return "plainpost-mail-" + AccountWireCodec.encodeBase64URL(digest)
    }

    public struct Context: Sendable {
        public let recipientAgreementPrivateKey: Data
        public let authority: RichNotificationEnvelope.Authority
        public let trustEpoch: UInt64
        public let trustRevision: UInt64
        public let trustHead: Data
        public let policy: NotificationPreviewPolicy
        public let replay: any NotificationReplayProtecting
        /// Kinds the user turned off on this device; not an init parameter.
        public var disabledKinds: Set<PlainpostNotificationKind> = []
        /// Which new mail alerts (Settings › Inbox › Notifications); nil alerts all of it. Not an
        /// init parameter.
        public var mailFilter: NotificationMailFilterRecord?
        /// A filter is saved but didn't read: every new mail alerts, and the extension logs it.
        public var mailFilterUnreadable = false
        /// The Sync Node whose push badge can stand for its part of the app's count
        /// (`NotificationBadgeLedger`), lowercase: the context's Node when no other saved context
        /// is for it (two memberships of one Node badge only one membership's mail each). Not an
        /// init parameter.
        public var badgeNodeID: String?

        public init(recipientAgreementPrivateKey: Data, authority: RichNotificationEnvelope.Authority, trustEpoch: UInt64, trustRevision: UInt64, trustHead: Data, policy: NotificationPreviewPolicy, replay: any NotificationReplayProtecting) {
            self.recipientAgreementPrivateKey = recipientAgreementPrivateKey
            self.authority = authority
            self.trustEpoch = trustEpoch
            self.trustRevision = trustRevision
            self.trustHead = trustHead
            self.policy = policy
            self.replay = replay
        }

        #if DEBUG
        static func testFixture(policy: NotificationPreviewPolicy, replay: NotificationReplayProtecting = InMemoryNotificationReplayStore()) -> Context {
            let nodeKey = try! P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3]))
            let authority = try! RichNotificationEnvelope.Authority(
                recipientDeviceID: try! AccountDeviceID("20000000-0000-4000-8000-000000000002"),
                nodeID: try! AccountDeviceID("30000000-0000-4000-8000-000000000003"),
                nodeSigningPublicKey: nodeKey.publicKey.x963Representation
            )
            return Context(
                recipientAgreementPrivateKey: Data(repeating: 0, count: 31) + Data([2]),
                authority: authority,
                trustEpoch: 1, trustRevision: 1, trustHead: Data(repeating: 1, count: 32), policy: policy, replay: replay
            )
        }
        #endif
    }

    /// Reads only the opaque envelope field. Plaintext sender/subject/body
    /// fields in an APNs payload are intentionally ignored.
    ///
    /// A Node-account iPhone has one context (Batch 7): its Sync Node produces for every
    /// mailbox it holds, so it applies to any mailbox. It opens only envelopes that Node
    /// signed for this device (the envelope's producer must be the context's), at the trust
    /// head this device registered; anything else keeps the generic fallback.
    public static func render(userInfo: [AnyHashable: Any], context: Context, now: Date = Date()) throws -> NotificationPresentation {
        evaluate(userInfo: userInfo, context: context, now: now).presentation
    }

    /// `render`, with the reason a push keeps the generic fallback (for the extension's log).
    public static func evaluate(userInfo: [AnyHashable: Any], context: Context, now: Date = Date()) -> NotificationRenderOutcome {
        switch evaluateIfMatching(userInfo: userInfo, context: context, now: now) {
        case let .success(presentation): return .presented(presentation)
        case let .failure(reason): return .fallback(reason)
        }
    }

    /// The presentation when `context` opens the envelope at its own trust coordinates; nil
    /// when it doesn't (another context may). The replay ID is claimed only on a match.
    static func renderIfMatching(userInfo: [AnyHashable: Any], context: Context, now: Date) throws -> NotificationPresentation? {
        try? evaluateIfMatching(userInfo: userInfo, context: context, now: now).get()
    }

    /// Every check `render` makes, in its order, each refusal named. The replay ID is claimed
    /// last, only when everything else matched.
    static func evaluateIfMatching(userInfo: [AnyHashable: Any], context: Context, now: Date) -> Result<NotificationPresentation, NotificationFallbackReason> {
        guard context.policy != .off else { return .failure(.policyOff) }
        guard let encoded = envelopeString(in: userInfo) else { return .failure(.noEnvelopeField) }
        guard let wire = try? AccountWireCodec.decodeBase64URL(encoded, exactBytes: nil) else { return .failure(.envelopeUndecodable) }
        guard wire.count <= 4096 else { return .failure(.envelopeTooLarge) }
        guard let opened = try? RichNotificationEnvelope.open(wire, recipientAgreementPrivateKey: context.recipientAgreementPrivateKey, authority: context.authority, now: now) else {
            switch RichNotificationEnvelope.diagnoseOpenFailure(wire, authority: context.authority, now: now) {
            case .malformed: return .failure(.envelopeMalformed)
            case .wrongRecipient: return .failure(.envelopeForAnotherDevice)
            case .wrongProducer: return .failure(.envelopeFromAnotherProducer)
            case .notValidNow: return .failure(.envelopeExpired)
            case .unauthenticated: return .failure(.openOrSignatureFailed)
            }
        }
        guard opened.header.trustEpoch == context.trustEpoch else { return .failure(.trustEpochMismatch) }
        guard opened.header.trustRevision == context.trustRevision else { return .failure(.trustRevisionMismatch) }
        guard opened.header.trustHead == context.trustHead else { return .failure(.trustHeadMismatch) }
        guard context.replay.claim(opened.header.replayID) else { return .failure(.replayAlreadyClaimed) }

        let content = opened.content
        // Only new mail is sorted: a reminder coming back or a send's outcome always alerts.
        let quiet = (context.disabledKinds.contains(content.kind) && !content.kind.alwaysDelivered)
            || (content.kind == .newMail
                && !NotificationMailFilter.shouldAlert(NotificationMailFilter.Facts(content), record: context.mailFilter))
        let title: String?
        let subtitle: String?
        let body: String
        let newMail = content.kind == .newMail
        switch context.policy {
        case .rich:
            title = newMail ? newMailSender(content.sender) : content.sender
            subtitle = newMail ? nil : content.subject
            body = newMail ? newMailBody(subject: content.subject, preview: content.preview) : content.preview
        case .senderAndSubject:
            title = newMail ? newMailSender(content.sender) : content.sender
            subtitle = newMail ? nil : content.subject
            body = newMail ? newMailBody(subject: content.subject, preview: "") : ""
        case .generic:
            title = nil
            subtitle = nil
            body = content.kind.genericText
        case .off:
            return .failure(.policyOff)
        }
        // The photo shows who sent it, so only where the preview names the sender; quiet mail
        // stays an ordinary, silent notification (no message intent, no donation).
        let namesSender = newMail && !quiet && (context.policy == .rich || context.policy == .senderAndSubject)
        let senderAddress = namesSender ? newMailSenderAddress(sender: content.sender, fromHint: content.hints.fromAddress) : nil
        return .success(NotificationPresentation(title: title, subtitle: subtitle, body: body, badge: NSNumber(value: Int(content.badge)), threadIdentifier: groupIdentifier(mailboxToken: content.mailboxToken, threadToken: content.threadToken), categoryIdentifier: content.kind.categoryIdentifier, deepLinkToken: content.messageToken, mailboxToken: content.mailboxToken, threadToken: content.threadToken, messageToken: content.messageToken, isQuiet: quiet, senderName: senderAddress == nil ? nil : title, senderAddress: senderAddress))
    }

    private static func envelopeString(in userInfo: [AnyHashable: Any]) -> String? {
        if let value = userInfo["plainpost.envelope"] as? String { return value }
        if let value = userInfo["envelope"] as? String { return value }
        if let nested = userInfo["plainpost"] as? [AnyHashable: Any] { return nested["envelope"] as? String }
        if let nested = userInfo["plainpost"] as? [String: Any] { return nested["envelope"] as? String }
        return nil
    }
}

public extension NotificationServicePresentation {
    /// The keychain account holding a Node-account iPhone's extension contexts: one per membership whose Node pushes
    /// to it (#76).
    static let nodeAccountContextAccount = "nodeAccountContext"

    /// The recipient device and Node a push's envelope names (its unauthenticated header), nil when it carries none
    /// that parses. Only picks which context to try.
    static func envelopeRoute(in userInfo: [AnyHashable: Any]) -> (recipientDeviceID: AccountDeviceID, producerDeviceID: AccountDeviceID)? {
        guard let encoded = envelopeString(in: userInfo),
              let wire = try? AccountWireCodec.decodeBase64URL(encoded, exactBytes: nil), wire.count <= 4096 else { return nil }
        return try? RichNotificationEnvelope.route(in: wire)
    }

    /// Builds the extension's context from what the app saved (`encoded`, nil when none), or
    /// names why it can't. With several (one per membership, #76) it takes the one for the Node and device the push's
    /// envelope names (`userInfo`); without a readable envelope, the first, so the envelope's own refusal is logged.
    static func context(
        fromStored encoded: Data?, userInfo: [AnyHashable: Any]? = nil, replay: any NotificationReplayProtecting,
        disabled: Set<PlainpostNotificationKind>, mailFilter: NotificationMailFilterLoad
    ) -> Result<Context, NotificationFallbackReason> {
        guard let encoded else { return .failure(.noContextSaved) }
        guard let records = try? NotificationMailboxContextRecord.decodeNodeContexts(encoded), !records.isEmpty else {
            return .failure(.contextUndecodable)
        }
        var record = records[0]
        if records.count > 1, let route = userInfo.flatMap(envelopeRoute(in:)) {
            guard let match = records.first(where: {
                $0.producerDeviceID.lowercased() == route.producerDeviceID.rawValue.lowercased()
                    && $0.recipientDeviceID.lowercased() == route.recipientDeviceID.rawValue.lowercased()
            }) else { return .failure(.noContextForNode) }
            record = match
        }
        guard record.logicalMailboxID == NotificationMailboxContextRecord.anyMailbox else { return .failure(.contextNotNodeAccount) }
        guard let recipient = try? AccountDeviceID(record.recipientDeviceID),
              let producer = try? AccountDeviceID(record.producerDeviceID),
              let authority = try? RichNotificationEnvelope.Authority(
                  recipientDeviceID: recipient, producerDeviceID: producer,
                  producerSigningPublicKey: record.producerSigningPublicKey
              ) else { return .failure(.contextInvalid) }
        var context = Context(
            recipientAgreementPrivateKey: record.recipientAgreementPrivateKey,
            authority: authority, trustEpoch: record.trustEpoch,
            trustRevision: record.trustRevision, trustHead: record.trustHead,
            policy: record.policy, replay: replay
        )
        context.disabledKinds = disabled
        context.mailFilter = mailFilter.record
        context.mailFilterUnreadable = mailFilter == .unreadable
        let node = record.producerDeviceID.lowercased()
        if records.filter({ $0.producerDeviceID.lowercased() == node }).count == 1 {
            context.badgeNodeID = node
        }
        return .success(context)
    }
}

#if canImport(Security)
public extension NotificationServicePresentation {
    /// The context the app saved in the shared keychain for the extension, the one for the Node that sent `userInfo`
    /// (#76), or why there is none.
    static func loadSharedContext(store: NotificationSharedKeychainStore, userInfo: [AnyHashable: Any]? = nil) -> Result<Context, NotificationFallbackReason> {
        let encoded: Data?
        do { encoded = try store.load(account: nodeAccountContextAccount) } catch { return .failure(.contextUnreadable) }
        return context(
            fromStored: encoded, userInfo: userInfo, replay: NotificationReplayKeychainStore(store: store),
            disabled: encoded == nil ? [] : store.loadKindPreferences().disabled,
            mailFilter: encoded == nil ? .none : store.loadMailFilterState()
        )
    }
}
#endif
