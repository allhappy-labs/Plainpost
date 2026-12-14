import Foundation
import PlainpostAccountProtocol
import PlainpostProtocolTypes

/// Strict canonical codec for the node-sync-v1 mail-mode families. Decoding
/// parses, rejects unknown, duplicate, missing and non-canonical members by
/// re-encoding and comparing bytes, then applies the value validation.
///
/// The Node's read-only answers a newer Node grows (`mail-capabilities`,
/// `google-provider-capabilities`, `mail-accounts-result` and
/// `provider-import-result`) are read forward-compatibly instead: members this
/// app doesn't know are set aside (`NodeSyncReaderDecoding`), and an account
/// state it doesn't know reads as `.unknown`. Requests stay strict.
public enum NodeSyncMailModeCodec {
    public static func decodeMailCapabilities(_ data: Data) throws -> NodeSyncMailCapabilities {
        let wire: MailCapabilitiesWire = try decodeReadable(data, "node-sync.mail-capabilities.v1")
        guard wire.version == "1", validMailboxLimit(wire.mailboxLimit) else { throw NodeSyncError.invalidValue }
        return NodeSyncMailCapabilities(googleImport: wire.googleImport, imapImport: wire.imapImport, mirrorCoordinates: wire.mirrorCoordinates, multiAccount: wire.multiAccount, mailboxLimit: wire.mailboxLimit)
    }

    public static func encodeMailCapabilities(_ value: NodeSyncMailCapabilities) throws -> Data {
        guard validMailboxLimit(value.mailboxLimit) else { throw NodeSyncError.invalidValue }
        return try canonical(MailCapabilitiesWire(googleImport: value.googleImport, imapImport: value.imapImport, kind: "node-sync.mail-capabilities.v1", mailboxLimit: value.mailboxLimit, mirrorCoordinates: value.mirrorCoordinates, multiAccount: value.multiAccount, version: "1"))
    }

    /// No cap is omitted; a cap is 1 to the account listing bound.
    private static func validMailboxLimit(_ limit: Int?) -> Bool {
        limit.map { (1...NodeSyncMailCapabilities.maximumMailboxLimit).contains($0) } ?? true
    }

    public static func decodeMailAccountsResult(_ data: Data) throws -> NodeSyncMailAccountsResult {
        let wire: MailAccountsResultWire = try decodeReadable(data, "node-sync.mail-accounts-result.v1")
        guard let primaryState = NodeSyncMailPrimaryState(rawValue: wire.primaryState) else { throw NodeSyncError.invalidValue }
        return try NodeSyncMailAccountsResult(accounts: try wire.accounts.map { account in
            // One account in a state this app doesn't know never hides the others.
            let state = NodeSyncMailAccountState(wireState: account.state)
            return try NodeSyncMailAccount(assignments: try account.assignments.map(discoveredMailbox), logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(account.logicalMailboxID), primary: account.primary, providerIdentity: account.providerIdentity, providerKind: account.providerKind, state: state, reason: account.reason.map(NodeSyncProblemReason.init(wireReason:)))
        }, primaryState: primaryState, removed: try namedAccounts(wire.removed), unavailable: try namedAccounts(wire.unavailable))
    }

    /// The catalog's `removed` or `unavailable` member: left out, or a list that is not empty.
    private static func namedAccounts(_ wire: [String]?) throws -> [LogicalMailboxID] {
        guard let wire else { return [] }
        guard !wire.isEmpty else { throw NodeSyncError.invalidValue }
        return try wire.map(NodeSyncCodec.decodeLogicalMailboxID)
    }

    private static func namedAccountsWire(_ value: [LogicalMailboxID]) throws -> [String]? {
        value.isEmpty ? nil : try value.map(NodeSyncCodec.encodeLogicalMailboxID)
    }

    public static func encodeMailAccountsResult(_ value: NodeSyncMailAccountsResult) throws -> Data {
        guard !value.accounts.contains(where: { $0.state == .unknown || $0.reason == .unknown }) else { throw NodeSyncError.invalidValue }
        return try canonical(MailAccountsResultWire(accounts: try value.accounts.map { account in
            MailAccountWire(assignments: try account.assignments.map(discoveredMailboxWire), logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(account.logicalMailboxID), primary: account.primary, providerIdentity: account.providerIdentity, providerKind: account.providerKind, reason: account.reason?.rawValue, state: account.state.rawValue)
        }, kind: "node-sync.mail-accounts-result.v1", primaryState: value.primaryState.rawValue,
           removed: try namedAccountsWire(value.removed), unavailable: try namedAccountsWire(value.unavailable)))
    }

    /// The delta change kinds this reader knows; a change of any other kind is left out of the page.
    static let mailDeltaChangeKinds: Set<String> = ["upsert", "membership_removed", "tombstoned", "epoch_reset", "baseline_complete"]

    public static func decodeMailDeltaPage(_ data: Data) throws -> NodeSyncMailDeltaPage {
        let wire: MailDeltaPageWire
        do {
            wire = try decodeFamily(data, "node-sync.mail-delta-page.v1")
        } catch {
            // Strict, except that a change of a kind this reader does not know is left out.
            guard let known = NodeSyncReaderDecoding.leavingOutUnknownKinds(
                data, in: "changes", knownKinds: mailDeltaChangeKinds,
                validText: { NodeSyncValidation.text($0, maximum: NodeSyncLimits.maximumRequestBodyBytes) }
            ) else { throw error }
            wire = try decodeFamily(known, "node-sync.mail-delta-page.v1")
        }
        return try NodeSyncMailDeltaPage(
            changes: try wire.changes.map { change in
                // hasCalendarPart and flagsOnly are present only as true.
                guard change.hasCalendarPart != false, change.flagsOnly != false else { throw NodeSyncError.invalidValue }
                return try NodeSyncChange(kind: change.kind, logicalMailboxID: NodeSyncCodec.decodeLogicalMailboxID(change.logicalMailboxID), messageID: change.messageID, threadID: change.threadID, hasCalendarPart: change.hasCalendarPart ?? false, flagsOnly: change.flagsOnly ?? false)
            },
            nextCursor: wire.nextCursor, revision: wire.revision,
            waitingAccounts: try wire.waitingAccounts.map(NodeSyncCodec.decodeLogicalMailboxID),
            resetAccounts: try (wire.resetAccounts ?? []).map(NodeSyncCodec.decodeLogicalMailboxID),
            trustHeadChanged: wire.trustHeadChanged ?? false)
    }

    public static func encodeMailDeltaPage(_ value: NodeSyncMailDeltaPage) throws -> Data {
        try canonical(MailDeltaPageWire(
            changes: try value.changes.map { MailModeChangeWire(flagsOnly: $0.flagsOnly ? true : nil, hasCalendarPart: $0.hasCalendarPart ? true : nil, kind: $0.kind, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID($0.logicalMailboxID), messageID: $0.messageID, threadID: $0.threadID) },
            kind: "node-sync.mail-delta-page.v1", nextCursor: value.nextCursor,
            resetAccounts: value.resetAccounts.isEmpty ? nil : try value.resetAccounts.map(NodeSyncCodec.encodeLogicalMailboxID),
            revision: value.revision,
            trustHeadChanged: value.trustHeadChanged ? true : nil,
            waitingAccounts: try value.waitingAccounts.map(NodeSyncCodec.encodeLogicalMailboxID)))
    }

    /// The longest a Node holds `POST /v1/mail/deltas` for (`waitMilliseconds`, C2).
    public static let maximumDeltaWaitMilliseconds = NodeSyncV1Schema.deltaRequestWaitMillisecondsMaximum

    /// `POST /v1/mail/deltas`: the delta request, plus `waitMilliseconds` only when
    /// there is one, so a request without a wait is byte-identical to the legacy body.
    public static func encodeMailDeltaRequest(_ request: NodeSyncDeltaRequest, waitMilliseconds: Int?) throws -> Data {
        if let waitMilliseconds {
            // The Node refuses an explicit 0: no wait omits the field.
            guard (1...maximumDeltaWaitMilliseconds).contains(waitMilliseconds) else { throw NodeSyncError.invalidValue }
        }
        return try canonical(MailDeltaRequestWire(after: request.after, kind: "node-sync.delta-request.v1",
                                                  limit: request.limit, waitMilliseconds: waitMilliseconds))
    }

    public static func decodeMailDeltaRequest(_ data: Data) throws -> (request: NodeSyncDeltaRequest, waitMilliseconds: Int?) {
        let wire: MailDeltaRequestWire = try decodeFamily(data, "node-sync.delta-request.v1")
        if let wait = wire.waitMilliseconds, !(1...maximumDeltaWaitMilliseconds).contains(wait) { throw NodeSyncError.invalidValue }
        return (try NodeSyncDeltaRequest(after: wire.after, limit: wire.limit), wire.waitMilliseconds)
    }

    public static func decodeGoogleTokenImportRequest(_ data: Data) throws -> NodeSyncGoogleTokenImportRequest {
        let wire: GoogleTokenImportRequestWire = try decodeFamily(data, "node-sync.google-token-import-request.v1")
        return try NodeSyncGoogleTokenImportRequest(expectedProviderIdentity: wire.expectedProviderIdentity, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), refreshToken: wire.refreshToken)
    }

    public static func encodeGoogleTokenImportRequest(_ value: NodeSyncGoogleTokenImportRequest) throws -> Data {
        try canonical(GoogleTokenImportRequestWire(expectedProviderIdentity: value.expectedProviderIdentity, kind: "node-sync.google-token-import-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), refreshToken: value.refreshToken))
    }

    public static func decodeGoogleProviderCapabilities(_ data: Data) throws -> NodeSyncGoogleProviderCapabilities {
        let wire: GoogleProviderCapabilitiesWire = try decodeReadable(data, "node-sync.google-provider-capabilities.v1")
        return NodeSyncGoogleProviderCapabilities(googleAuthorize: wire.googleAuthorize)
    }

    public static func encodeGoogleProviderCapabilities(_ value: NodeSyncGoogleProviderCapabilities) throws -> Data {
        try canonical(GoogleProviderCapabilitiesWire(googleAuthorize: value.googleAuthorize, kind: "node-sync.google-provider-capabilities.v1"))
    }

    public static func decodeGoogleAuthorizeRequest(_ data: Data) throws -> NodeSyncGoogleAuthorizeRequest {
        let wire: GoogleAuthorizeRequestWire = try decodeFamily(data, "node-sync.google-authorize-request.v1")
        return try NodeSyncGoogleAuthorizeRequest(authorizationCode: wire.authorizationCode, codeVerifier: wire.codeVerifier, expectedProviderIdentity: wire.expectedProviderIdentity, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), redirectURI: wire.redirectURI)
    }

    public static func encodeGoogleAuthorizeRequest(_ value: NodeSyncGoogleAuthorizeRequest) throws -> Data {
        try canonical(GoogleAuthorizeRequestWire(authorizationCode: value.authorizationCode, codeVerifier: value.codeVerifier, expectedProviderIdentity: value.expectedProviderIdentity, kind: "node-sync.google-authorize-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), redirectURI: value.redirectURI))
    }

    public static func decodeMicrosoftProviderCapabilities(_ data: Data) throws -> NodeSyncMicrosoftProviderCapabilities {
        let wire: MicrosoftProviderCapabilitiesWire = try decodeFamily(data, "node-sync.microsoft-provider-capabilities.v1")
        return try NodeSyncMicrosoftProviderCapabilities(authorize: wire.authorize, clientID: wire.clientID, scopes: wire.scopes)
    }

    public static func encodeMicrosoftProviderCapabilities(_ value: NodeSyncMicrosoftProviderCapabilities) throws -> Data {
        try canonical(MicrosoftProviderCapabilitiesWire(authorize: value.authorize, clientID: value.clientID, kind: "node-sync.microsoft-provider-capabilities.v1", scopes: value.scopes))
    }

    public static func decodeMicrosoftAuthorizeRequest(_ data: Data) throws -> NodeSyncMicrosoftAuthorizeRequest {
        let wire: MicrosoftAuthorizeRequestWire = try decodeFamily(data, "node-sync.microsoft-authorize-request.v1")
        return try NodeSyncMicrosoftAuthorizeRequest(authorizationCode: wire.authorizationCode, codeVerifier: wire.codeVerifier, expectedProviderIdentity: wire.expectedProviderIdentity, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), redirectURI: wire.redirectURI)
    }

    public static func encodeMicrosoftAuthorizeRequest(_ value: NodeSyncMicrosoftAuthorizeRequest) throws -> Data {
        try canonical(MicrosoftAuthorizeRequestWire(authorizationCode: value.authorizationCode, codeVerifier: value.codeVerifier, expectedProviderIdentity: value.expectedProviderIdentity, kind: "node-sync.microsoft-authorize-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), redirectURI: value.redirectURI))
    }

    public static func decodeIMAPProviderImportRequest(_ data: Data) throws -> NodeSyncIMAPProviderImportRequest {
        let wire: IMAPProviderImportRequestWire = try decodeFamily(data, "node-sync.imap-provider-import-request.v1")
        let roles = try NodeSyncMailboxRolePaths(archive: wire.roles.archive, drafts: wire.roles.drafts, inbox: wire.roles.inbox, sent: wire.roles.sent, trash: wire.roles.trash)
        return try NodeSyncIMAPProviderImportRequest(expectedProviderIdentity: wire.expectedProviderIdentity, imap: try endpoint(wire.imap), logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), password: wire.password, roles: roles, smtp: try endpoint(wire.smtp), username: wire.username)
    }

    public static func encodeIMAPProviderImportRequest(_ value: NodeSyncIMAPProviderImportRequest) throws -> Data {
        let roles = MailboxRolePathsWire(archive: value.roles.archive, drafts: value.roles.drafts, inbox: value.roles.inbox, sent: value.roles.sent, trash: value.roles.trash)
        return try canonical(IMAPProviderImportRequestWire(expectedProviderIdentity: value.expectedProviderIdentity, imap: endpointWire(value.imap), kind: "node-sync.imap-provider-import-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), password: value.password, roles: roles, smtp: endpointWire(value.smtp), username: value.username))
    }

    public static func decodeGmailPasswordImportRequest(_ data: Data) throws -> NodeSyncGmailPasswordImportRequest {
        let wire: GmailPasswordImportRequestWire = try decodeFamily(data, "node-sync.gmail-password-import-request.v1")
        let roles = try NodeSyncMailboxRolePaths(archive: wire.roles.archive, drafts: wire.roles.drafts, inbox: wire.roles.inbox, sent: wire.roles.sent, trash: wire.roles.trash)
        return try NodeSyncGmailPasswordImportRequest(expectedProviderIdentity: wire.expectedProviderIdentity, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), password: wire.password, roles: roles)
    }

    public static func encodeGmailPasswordImportRequest(_ value: NodeSyncGmailPasswordImportRequest) throws -> Data {
        let roles = MailboxRolePathsWire(archive: value.roles.archive, drafts: value.roles.drafts, inbox: value.roles.inbox, sent: value.roles.sent, trash: value.roles.trash)
        return try canonical(GmailPasswordImportRequestWire(expectedProviderIdentity: value.expectedProviderIdentity, kind: "node-sync.gmail-password-import-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), password: value.password, roles: roles))
    }

    public static func decodeProviderImportResult(_ data: Data) throws -> NodeSyncProviderImportResult {
        let wire: ProviderImportResultWire = try decodeReadable(data, "node-sync.provider-import-result.v1")
        guard let state = NodeSyncProviderImportState(rawValue: wire.state) else { throw NodeSyncError.invalidValue }
        return try NodeSyncProviderImportResult(assignments: try wire.assignments.map(discoveredMailbox), logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), providerIdentity: wire.providerIdentity, state: state)
    }

    public static func encodeProviderImportResult(_ value: NodeSyncProviderImportResult) throws -> Data {
        try canonical(ProviderImportResultWire(assignments: try value.assignments.map(discoveredMailboxWire), kind: "node-sync.provider-import-result.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), providerIdentity: value.providerIdentity, state: value.state.rawValue))
    }

    public static func decodeProviderRemoveRequest(_ data: Data) throws -> NodeSyncProviderRemoveRequest {
        let wire: ProviderRemoveRequestWire = try decodeFamily(data, "node-sync.provider-remove-request.v1")
        return try NodeSyncProviderRemoveRequest(expectedProviderIdentity: wire.expectedProviderIdentity, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID))
    }

    public static func encodeProviderRemoveRequest(_ value: NodeSyncProviderRemoveRequest) throws -> Data {
        try canonical(ProviderRemoveRequestWire(expectedProviderIdentity: value.expectedProviderIdentity, kind: "node-sync.provider-remove-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID)))
    }

    public static func decodeProviderRemoveResult(_ data: Data) throws -> NodeSyncProviderRemoveResult {
        let wire: ProviderRemoveResultWire = try decodeFamily(data, "node-sync.provider-remove-result.v1")
        return try NodeSyncProviderRemoveResult(logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), state: wire.state)
    }

    public static func encodeProviderRemoveResult(_ value: NodeSyncProviderRemoveResult) throws -> Data {
        try canonical(ProviderRemoveResultWire(kind: "node-sync.provider-remove-result.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), state: value.state))
    }

    public static func decodeAccountSnapshotRequest(_ data: Data) throws -> NodeSyncAccountSnapshotRequest {
        let wire: AccountSnapshotRequestWire = try decodeFamily(data, "node-sync.account-snapshot-request.v1")
        return try NodeSyncAccountSnapshotRequest(after: wire.after, limit: wire.limit, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID))
    }

    public static func encodeAccountSnapshotRequest(_ value: NodeSyncAccountSnapshotRequest) throws -> Data {
        try canonical(AccountSnapshotRequestWire(after: value.after, kind: "node-sync.account-snapshot-request.v1", limit: value.limit, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID)))
    }

    public static func decodeMirrorCoordinatesRequest(_ data: Data) throws -> NodeSyncMirrorCoordinatesRequest {
        let wire: MirrorCoordinatesRequestWire = try decodeFamily(data, "node-sync.mirror-coordinates-request.v1")
        return try NodeSyncMirrorCoordinatesRequest(messageIDs: wire.messageIDs)
    }

    public static func encodeMirrorCoordinatesRequest(_ value: NodeSyncMirrorCoordinatesRequest) throws -> Data {
        try canonical(MirrorCoordinatesRequestWire(kind: "node-sync.mirror-coordinates-request.v1", messageIDs: value.messageIDs))
    }

    public static func decodeMirrorCoordinatesResult(_ data: Data) throws -> NodeSyncMirrorCoordinatesResult {
        let wire: MirrorCoordinatesResultWire = try decodeFamily(data, "node-sync.mirror-coordinates-result.v1")
        return try NodeSyncMirrorCoordinatesResult(records: try wire.records.map { record in
            try NodeSyncMirrorCoordinate(memberships: try record.memberships.map { membership in
                guard let uid = NodeSyncMailModeValidation.decimal(membership.uid).flatMap(UInt32.init(exactly:)),
                      let uidValidity = NodeSyncMailModeValidation.decimal(membership.uidValidity).flatMap(UInt32.init(exactly:)) else { throw NodeSyncError.invalidValue }
                return try NodeSyncMirrorMembership(flags: membership.flags, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(membership.logicalMailboxID), mailboxPath: membership.mailboxPath, uid: uid, uidValidity: uidValidity)
            }, messageID: record.messageID, rfcMessageID: record.rfcMessageID)
        })
    }

    public static func encodeMirrorCoordinatesResult(_ value: NodeSyncMirrorCoordinatesResult) throws -> Data {
        try canonical(MirrorCoordinatesResultWire(kind: "node-sync.mirror-coordinates-result.v1", records: try value.records.map { record in
            MirrorCoordinateWire(memberships: try record.memberships.map { membership in
                MirrorMembershipWire(flags: membership.flags, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(membership.logicalMailboxID), mailboxPath: membership.mailboxPath, uid: String(membership.uid), uidValidity: String(membership.uidValidity))
            }, messageID: record.messageID, rfcMessageID: record.rfcMessageID)
        }))
    }

    private static func endpoint(_ wire: MailEndpointWire) throws -> NodeSyncMailEndpoint {
        guard let port = NodeSyncMailModeValidation.decimal(wire.port).flatMap(UInt16.init(exactly:)) else { throw NodeSyncError.invalidValue }
        return try NodeSyncMailEndpoint(host: wire.host, port: port, security: wire.security)
    }

    private static func endpointWire(_ value: NodeSyncMailEndpoint) -> MailEndpointWire {
        MailEndpointWire(host: value.host, port: String(value.port), security: value.security)
    }

    private static func discoveredMailbox(_ value: MailModeDiscoveredMailboxWire) throws -> NodeSyncDiscoveredMailbox {
        try NodeSyncDiscoveredMailbox(displayName: value.displayName, logicalMailboxID: try value.logicalMailboxID.map(NodeSyncCodec.decodeLogicalMailboxID), mailboxHandle: value.mailboxHandle, role: value.role, authorityEpoch: value.authorityEpoch)
    }

    private static func discoveredMailboxWire(_ value: NodeSyncDiscoveredMailbox) throws -> MailModeDiscoveredMailboxWire {
        MailModeDiscoveredMailboxWire(authorityEpoch: value.authorityEpoch, displayName: value.displayName, logicalMailboxID: try value.logicalMailboxID.map(NodeSyncCodec.encodeLogicalMailboxID), mailboxHandle: value.mailboxHandle, role: value.role)
    }

    // The helpers below mirror NodeSyncCodec's private canonical helpers.
    private static func decodeFamily<Value: Codable & MailModeKindWire>(_ data: Data, _ kind: String) throws -> Value {
        guard data.count <= NodeSyncLimits.maximumCanonicalFamilyBytes,
              String(data: data, encoding: .utf8) != nil,
              let object = try? JSONSerialization.jsonObject(with: data),
              validJSON(object),
              let value = try? JSONDecoder().decode(Value.self, from: data),
              try canonical(value) == data,
              value.kind == kind else {
            throw NodeSyncError.invalidValue
        }
        return value
    }

    /// A relaxed read-only family: members a newer Node adds are set aside.
    private static func decodeReadable<Value: Codable & MailModeKindWire & NodeSyncReadableWire>(_ data: Data, _ kind: String) throws -> Value {
        let value: Value = try NodeSyncReaderDecoding.decode(
            data, knownNames: Value.knownNames,
            validText: { NodeSyncMailModeValidation.text($0, maximum: NodeSyncLimits.maximumRequestBodyBytes) },
            canonical: { try canonical($0) }
        )
        guard value.kind == kind else { throw NodeSyncError.invalidValue }
        return value
    }

    private static func canonical<Value: Encodable>(_ value: Value) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        let encoded = try encoder.encode(value)
        let text = String(decoding: encoded, as: UTF8.self)
            .replacingOccurrences(of: "\u{2028}", with: "\\u2028")
            .replacingOccurrences(of: "\u{2029}", with: "\\u2029")
        let result = Data(text.utf8)
        guard result.count <= NodeSyncLimits.maximumCanonicalFamilyBytes else { throw NodeSyncError.invalidValue }
        return result
    }

    private static func validJSON(_ value: Any) -> Bool {
        if let text = value as? String {
            return NodeSyncMailModeValidation.text(text, maximum: NodeSyncLimits.maximumRequestBodyBytes)
        }
        if let values = value as? [Any] {
            return values.allSatisfy(validJSON)
        }
        if let values = value as? [String: Any] {
            return values.allSatisfy { NodeSyncMailModeValidation.text($0.key, maximum: NodeSyncLimits.maximumRequestBodyBytes) && validJSON($0.value) }
        }
        return value is NSNumber || value is NSNull
    }
}

private protocol MailModeKindWire { var kind: String { get } }

private struct MailCapabilitiesWire: Codable, MailModeKindWire, NodeSyncReadableWire {
    let googleImport: Bool; let imapImport: Bool; let kind: String; let mailboxLimit: Int?; let mirrorCoordinates: Bool; let multiAccount: Bool; let version: String
    static let knownNames: Set<String> = ["googleImport", "imapImport", "kind", "mailboxLimit", "mirrorCoordinates", "multiAccount", "version"]
}
private struct MailAccountsResultWire: Codable, MailModeKindWire, NodeSyncReadableWire {
    let accounts: [MailAccountWire]; let kind: String; let primaryState: String
    /// Omitted, never null or empty, when no account is named.
    let removed: [String]?; let unavailable: [String]?
    static let knownNames = Set(["accounts", "kind", "primaryState", "removed", "unavailable", "assignments", "logicalMailboxID", "primary", "providerIdentity", "providerKind", "reason", "state"])
        .union(MailModeDiscoveredMailboxWire.knownNames)
}
/// `waitMilliseconds` is omitted, never null, when absent.
private struct MailDeltaRequestWire: Codable, MailModeKindWire { let after: String; let kind: String; let limit: UInt16; let waitMilliseconds: Int? }
// `trustHeadChanged` is present only as true; `resetAccounts` only when non-empty (Protocol/node-sync-v1/mail-mode.md).
private struct MailDeltaPageWire: Codable, MailModeKindWire {
    let changes: [MailModeChangeWire]; let kind: String; let nextCursor: String; let resetAccounts: [String]?; let revision: String; let trustHeadChanged: Bool?; let waitingAccounts: [String]
    init(changes: [MailModeChangeWire], kind: String, nextCursor: String, resetAccounts: [String]?, revision: String, trustHeadChanged: Bool?, waitingAccounts: [String]) throws {
        guard trustHeadChanged != false, resetAccounts?.isEmpty != true else { throw NodeSyncError.invalidValue }
        self.changes = changes; self.kind = kind; self.nextCursor = nextCursor; self.resetAccounts = resetAccounts; self.revision = revision; self.trustHeadChanged = trustHeadChanged; self.waitingAccounts = waitingAccounts
    }
    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        try self.init(changes: container.decode([MailModeChangeWire].self, forKey: .changes), kind: container.decode(String.self, forKey: .kind), nextCursor: container.decode(String.self, forKey: .nextCursor), resetAccounts: container.decodeIfPresent([String].self, forKey: .resetAccounts), revision: container.decode(String.self, forKey: .revision), trustHeadChanged: container.decodeIfPresent(Bool.self, forKey: .trustHeadChanged), waitingAccounts: container.decode([String].self, forKey: .waitingAccounts))
    }
}

/// `messageID` and `threadID` are always present and explicitly null when absent;
/// `hasCalendarPart` is present only as true.
private struct MailModeChangeWire: Codable {
    let flagsOnly: Bool?
    let hasCalendarPart: Bool?
    let kind: String
    let logicalMailboxID: String
    let messageID: String?
    let threadID: String?

    private enum CodingKeys: String, CodingKey { case flagsOnly, hasCalendarPart, kind, logicalMailboxID, messageID, threadID }
    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encodeIfPresent(flagsOnly, forKey: .flagsOnly)
        try container.encodeIfPresent(hasCalendarPart, forKey: .hasCalendarPart)
        try container.encode(kind, forKey: .kind)
        try container.encode(logicalMailboxID, forKey: .logicalMailboxID)
        try container.encode(messageID, forKey: .messageID)
        try container.encode(threadID, forKey: .threadID)
    }
}
private struct MailAccountWire: Codable { let assignments: [MailModeDiscoveredMailboxWire]; let logicalMailboxID: String; let primary: Bool; let providerIdentity: String; let providerKind: String; let reason: String?; let state: String }
private struct GoogleTokenImportRequestWire: Codable, MailModeKindWire { let expectedProviderIdentity: String; let kind: String; let logicalMailboxID: String; let refreshToken: String }
private struct GoogleAuthorizeRequestWire: Codable, MailModeKindWire { let authorizationCode: String; let codeVerifier: String; let expectedProviderIdentity: String; let kind: String; let logicalMailboxID: String; let redirectURI: String }

private struct MicrosoftAuthorizeRequestWire: Codable, MailModeKindWire { let authorizationCode: String; let codeVerifier: String; let expectedProviderIdentity: String; let kind: String; let logicalMailboxID: String; let redirectURI: String }

private struct MicrosoftProviderCapabilitiesWire: Codable, MailModeKindWire {
    let authorize: Bool; let clientID: String?; let kind: String; let scopes: [String]
}

private struct GoogleProviderCapabilitiesWire: Codable, MailModeKindWire, NodeSyncReadableWire {
    let googleAuthorize: Bool; let kind: String
    static let knownNames: Set<String> = ["googleAuthorize", "kind"]
}
private struct MailEndpointWire: Codable { let host: String; let port: String; let security: String }
private struct IMAPProviderImportRequestWire: Codable, MailModeKindWire { let expectedProviderIdentity: String; let imap: MailEndpointWire; let kind: String; let logicalMailboxID: String; let password: String; let roles: MailboxRolePathsWire; let smtp: MailEndpointWire; let username: String }
private struct GmailPasswordImportRequestWire: Codable, MailModeKindWire { let expectedProviderIdentity: String; let kind: String; let logicalMailboxID: String; let password: String; let roles: MailboxRolePathsWire }
private struct ProviderImportResultWire: Codable, MailModeKindWire, NodeSyncReadableWire {
    let assignments: [MailModeDiscoveredMailboxWire]; let kind: String; let logicalMailboxID: String; let providerIdentity: String; let state: String
    static let knownNames = Set(["assignments", "kind", "logicalMailboxID", "providerIdentity", "state"]).union(MailModeDiscoveredMailboxWire.knownNames)
}
private struct ProviderRemoveRequestWire: Codable, MailModeKindWire { let expectedProviderIdentity: String; let kind: String; let logicalMailboxID: String }
private struct ProviderRemoveResultWire: Codable, MailModeKindWire { let kind: String; let logicalMailboxID: String; let state: String }
private struct AccountSnapshotRequestWire: Codable, MailModeKindWire { let after: String; let kind: String; let limit: UInt16; let logicalMailboxID: String }
private struct MirrorCoordinatesRequestWire: Codable, MailModeKindWire { let kind: String; let messageIDs: [String] }
private struct MirrorCoordinatesResultWire: Codable, MailModeKindWire { let kind: String; let records: [MirrorCoordinateWire] }
private struct MirrorMembershipWire: Codable { let flags: [String]; let logicalMailboxID: String; let mailboxPath: String; let uid: String; let uidValidity: String }

/// `archive` is omitted, never null, when absent.
private struct MailboxRolePathsWire: Codable {
    let archive: String?
    let drafts: String
    let inbox: String
    let sent: String
    let trash: String

    private enum CodingKeys: String, CodingKey { case archive, drafts, inbox, sent, trash }
    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encodeIfPresent(archive, forKey: .archive)
        try container.encode(drafts, forKey: .drafts)
        try container.encode(inbox, forKey: .inbox)
        try container.encode(sent, forKey: .sent)
        try container.encode(trash, forKey: .trash)
    }
}

/// `rfcMessageID` is always present and explicitly null when absent.
private struct MirrorCoordinateWire: Codable {
    let memberships: [MirrorMembershipWire]
    let messageID: String
    let rfcMessageID: String?

    private enum CodingKeys: String, CodingKey { case memberships, messageID, rfcMessageID }
    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(memberships, forKey: .memberships)
        try container.encode(messageID, forKey: .messageID)
        try container.encode(rfcMessageID, forKey: .rfcMessageID)
    }
}

/// Same shape as the legacy discovered-mailbox wire: `logicalMailboxID` is
/// always present (null when unassigned) and `authorityEpoch` is omitted when
/// absent.
private struct MailModeDiscoveredMailboxWire: Codable {
    static let knownNames: Set<String> = ["authorityEpoch", "displayName", "logicalMailboxID", "mailboxHandle", "role"]
    let authorityEpoch: String?
    let displayName: String
    let logicalMailboxID: String?
    let mailboxHandle: String
    let role: String

    private enum CodingKeys: String, CodingKey { case authorityEpoch, displayName, logicalMailboxID, mailboxHandle, role }
    func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encodeIfPresent(authorityEpoch, forKey: .authorityEpoch)
        try container.encode(displayName, forKey: .displayName)
        try container.encode(logicalMailboxID, forKey: .logicalMailboxID)
        try container.encode(mailboxHandle, forKey: .mailboxHandle)
        try container.encode(role, forKey: .role)
    }
}
