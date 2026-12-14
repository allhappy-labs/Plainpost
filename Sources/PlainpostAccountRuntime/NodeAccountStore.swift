import Foundation
import PlainpostAccountProtocol

/// One of this device's memberships: an account (a tenant) whose trust its Sync Node orders (the Node is the account).
/// There are no tokens: the device's own key signs every request, and the verified trust head decides whether it is
/// admitted. A device holds one membership per tenant it belongs to (team-foundations design §2.2), each under its own
/// account ID, device ID, trust chain and checkpoint; the device identity (its keys) is the device's own and shared.
public struct NodeAccountMembership: Codable, Equatable, Sendable {
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let platform: AccountPlatform
    public let nodeID: AccountDeviceID
    /// SHA-256 of the Node's signing key, pinned from the Server Setup file
    /// or the join code; the Node's record in the verified chain must match.
    public let nodeSigningKeyDigest: Data
    public let trustEpoch: AccountTrustEpoch
    /// This device's label, as the Node serves it with the chain.
    public let label: String
    /// The verified chain removed this device (§4.2). Its session is gone;
    /// the membership stays so the device knows why, until it joins again.
    public let removed: Bool
    /// This device's person in the tenant (person IDs are per tenant, §2.1), as the chain said when the membership
    /// was saved; nil only where a caller had no chain to read it from.
    public let personID: AccountPersonID?
    /// That person's role when the membership was saved (`admin` or `member`). The verified head decides; a role
    /// change there is never written back here.
    public let role: String?

    public init(accountID: PlainpostAccountID, deviceID: AccountDeviceID, platform: AccountPlatform, nodeID: AccountDeviceID, nodeSigningKeyDigest: Data, trustEpoch: AccountTrustEpoch, label: String, removed: Bool = false, personID: AccountPersonID? = nil, role: String? = nil) throws {
        guard platform.isDevice, deviceID != nodeID, nodeSigningKeyDigest.count == 32, NodeAccountLimits.validLabel(label),
              personID?.isZero != true, role.map({ !$0.isEmpty && $0.utf8.count <= 32 }) ?? true
        else { throw AccountRuntimeError.corruptSecret }
        self.accountID = accountID; self.deviceID = deviceID; self.platform = platform; self.nodeID = nodeID
        self.nodeSigningKeyDigest = nodeSigningKeyDigest; self.trustEpoch = trustEpoch; self.label = label; self.removed = removed
        self.personID = personID; self.role = role
    }

    private enum CodingKeys: String, CodingKey { case accountID, deviceID, platform, nodeID, nodeSigningKeyDigest, trustEpoch, label, removed, personID, role }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(accountID, forKey: .accountID)
        try container.encode(deviceID, forKey: .deviceID)
        try container.encode(platform, forKey: .platform)
        try container.encode(nodeID, forKey: .nodeID)
        try container.encode(nodeSigningKeyDigest, forKey: .nodeSigningKeyDigest)
        try container.encode(trustEpoch, forKey: .trustEpoch)
        try container.encode(label, forKey: .label)
        try container.encode(removed, forKey: .removed)
        try container.encodeIfPresent(personID?.rawValue, forKey: .personID)
        try container.encodeIfPresent(role, forKey: .role)
    }

    /// Whether `session` may serve this membership: a Node account's own
    /// session (genesis or join).
    public func accepts(_ session: SyncNodeStoredSession) -> Bool {
        session.origin == .joined
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        try self.init(
            accountID: container.decode(PlainpostAccountID.self, forKey: .accountID),
            deviceID: container.decode(AccountDeviceID.self, forKey: .deviceID),
            platform: container.decode(AccountPlatform.self, forKey: .platform),
            nodeID: container.decode(AccountDeviceID.self, forKey: .nodeID),
            nodeSigningKeyDigest: container.decode(Data.self, forKey: .nodeSigningKeyDigest),
            trustEpoch: container.decode(AccountTrustEpoch.self, forKey: .trustEpoch),
            label: container.decode(String.self, forKey: .label),
            removed: container.decode(Bool.self, forKey: .removed),
            personID: container.decodeIfPresent(String.self, forKey: .personID).map(AccountPersonID.init),
            role: container.decodeIfPresent(String.self, forKey: .role)
        )
    }

    func markingRemoved() throws -> NodeAccountMembership {
        try NodeAccountMembership(accountID: accountID, deviceID: deviceID, platform: platform, nodeID: nodeID, nodeSigningKeyDigest: nodeSigningKeyDigest, trustEpoch: trustEpoch, label: label, removed: true, personID: personID, role: role)
    }
}

/// A join this device asked for and the approver hasn't settled yet. Kept so
/// a restarted app finishes it, and so another code for the same account
/// reuses the same device ID: the Node never takes a member's keys under a
/// second ID.
public struct NodeAccountPendingJoin: Codable, Equatable, Sendable {
    public let code: String
    public let deviceID: AccountDeviceID
    public let platform: AccountPlatform
    public let label: String
    public let receipt: Data
}

/// The genesis this device sent, kept until it is installed: the same body
/// again converges on the Node, so a crash after the Node took it resumes.
public struct NodeAccountGenesisJournal: Codable, Equatable, Sendable {
    public let membership: NodeAccountMembership
    public let origin: String
    public let capabilityID: Data
    public let body: Data
}

/// Keychain-backed state of this device's Node memberships, in the same access group as the account credentials so
/// the Mac service reads it too (layout `memberships.v2`, team-foundations design §4.4):
///
/// - `memberships.v2`: the list of account IDs, oldest first. Written at first use, so its presence also says the
///   fixed-name v1 layout was dropped (clean break, §4.6: no v1 reader).
/// - per membership, suffixed with its account ID: `membership.v2.<id>`, `pending-commits.v2.<id>`, `notices.v2.<id>`,
///   `labels.v2.<id>`, `ended.v2.<id>`.
/// - per device, one at a time: the setup journal, a pending join or recovery, a leave and a missing membership, the
///   last live membership (`*.v2`).
///
/// The trust chain and its checkpoint (`AccountTrustStore`) and the stored session (`SyncNodeEndpointStore`) are keyed
/// by account already. The device's own keys are one identity for every membership (§4.5, the zero `AccountScope`).
public final class NodeAccountStore: @unchecked Sendable {
    private let secretStore: any AccountSecretStoring
    private let service: String
    private let accessGroup: String?
    private let lock = NSLock()
    /// At most this many of this device's own commits wait to be seen in
    /// the Node's chain, and at most this many notices wait to be shown, per membership.
    static let maximumPendingCommits = 32
    static let maximumNotices = 32
    /// At most this many memberships, live or ended: a personal one and some teams' (§2.2).
    public static let maximumMemberships = 16

    private let dropsTrustV1: (@Sendable ([PlainpostAccountID]) throws -> Void)?
    private let layoutLock = NSLock()
    private var checkedLayout = false

    /// `dropsTrustV1` deletes the trust v1 chain items beside this store's (the credential store's trust store).
    public init(secretStore: any AccountSecretStoring = KeychainAccountSecretStore(), service: String = "com.marynavdovenko.Plainpost.NodeAccount", accessGroup: String? = nil, dropsTrustV1: (@Sendable ([PlainpostAccountID]) throws -> Void)? = nil) {
        self.secretStore = secretStore
        self.service = service
        self.accessGroup = accessGroup
        self.dropsTrustV1 = dropsTrustV1
    }

    private func key(_ account: String) -> AccountSecretKey { AccountSecretKey(service: service, account: account, accessGroup: accessGroup) }
    private var indexKey: AccountSecretKey { key("memberships.v2") }
    private func membershipKey(_ accountID: PlainpostAccountID) -> AccountSecretKey { key("membership.v2.\(accountID.rawValue)") }
    private func pendingKey(_ accountID: PlainpostAccountID) -> AccountSecretKey { key("pending-commits.v2.\(accountID.rawValue)") }
    private func noticesKey(_ accountID: PlainpostAccountID) -> AccountSecretKey { key("notices.v2.\(accountID.rawValue)") }
    private func labelsKey(_ accountID: PlainpostAccountID) -> AccountSecretKey { key("labels.v2.\(accountID.rawValue)") }
    private func endedKey(_ accountID: PlainpostAccountID) -> AccountSecretKey { key("ended.v2.\(accountID.rawValue)") }
    private var genesisKey: AccountSecretKey { key("genesis-journal.v2") }
    private var joinKey: AccountSecretKey { key("pending-join.v2") }
    private var recoveryKey: AccountSecretKey { key("pending-recovery.v2") }
    private var leftKey: AccountSecretKey { key("left.v2") }
    private var missingKey: AccountSecretKey { key("missing.v2") }
    private var lastMembershipKey: AccountSecretKey { key("last-membership.v2") }
    private var stoppedKey: AccountSecretKey { key("stopped.v2") }
    /// At most this many device labels are kept per membership (the chain's members and a few gone ones).
    static let maximumLabels = 256

    // MARK: Memberships

    /// Every membership this device holds, live or ended, oldest first.
    public func loadMemberships() throws -> [NodeAccountMembership] {
        try lock.withLock { try memberships() }
    }

    /// The membership of `accountID` (the core's Node account ID), removed or not; nil when this device holds none.
    public func loadMembership(accountID: PlainpostAccountID) throws -> NodeAccountMembership? {
        try lock.withLock { try membership(accountID) }
    }

    /// The membership of the Node account the core names (`NodeClientConfig.nodeAccountID`); nil for an ID that is
    /// no account ID or none this device holds.
    public func loadMembership(nodeAccountID: String) throws -> NodeAccountMembership? {
        guard let accountID = try? PlainpostAccountID(nodeAccountID) else { return nil }
        return try loadMembership(accountID: accountID)
    }

    /// The membership this device's one Node client serves and its Sync Node page shows (the UI shows one membership
    /// until team features ship, §4.4): the oldest live one; with none live, the newest ended one, so the page says
    /// why it ended. Nil without any.
    public func loadActiveMembership() throws -> NodeAccountMembership? {
        try Self.active(in: loadMemberships())
    }

    /// `loadActiveMembership`'s choice over a list in store order.
    public static func active(in memberships: [NodeAccountMembership]) -> NodeAccountMembership? {
        memberships.first { !$0.removed } ?? memberships.last
    }

    /// Saves one of this device's memberships. Another account's membership is another entry; the same account under
    /// another device ID is refused while it is live (a removed device may join it again). A live membership replaces
    /// the ended ones of its Node: this device joined that Node again.
    public func saveMembership(_ membership: NodeAccountMembership) throws {
        try lock.withLock {
            var list = try memberships()
            if let existing = list.first(where: { $0.accountID == membership.accountID }) {
                guard existing.removed || existing.deviceID == membership.deviceID else { throw AccountRuntimeError.corruptSecret }
                if existing == membership { return }
            } else if list.count >= Self.maximumMemberships {
                throw AccountRuntimeError.secretUnavailable
            }
            try write(try encode(membership), membershipKey(membership.accountID))
            if !membership.removed {
                for superseded in list where superseded.removed && superseded.nodeID == membership.nodeID && superseded.accountID != membership.accountID {
                    try deleteItems(of: superseded.accountID)
                    list.removeAll { $0.accountID == superseded.accountID }
                }
            }
            if !list.contains(where: { $0.accountID == membership.accountID }) { list.append(membership) }
            try writeIndex(list.map(\.accountID))
            if !membership.removed {
                try secretStore.delete(endedKey(membership.accountID))
                // A live membership again: nothing is missing, and no earlier leave may release its accounts.
                // Best effort: the membership is saved either way, and the release reads it first.
                try? secretStore.delete(leftKey)
                try? secretStore.delete(missingKey)
                try? secretStore.delete(stoppedKey)
                // Which account and Node this device last belonged to, so a Reconnect after a loss picks that
                // chain, never an older one this Keychain still holds. `removeMembership` keeps it.
                try? write(try encode(LastMembership(accountID: membership.accountID, nodeID: membership.nodeID, deviceID: membership.deviceID)), lastMembershipKey)
            }
        }
    }

    // MARK: Leaving, and a membership that went missing

    /// The account, Node and device of the last live membership saved here.
    public struct LastMembership: Codable, Equatable, Sendable {
        public let accountID: PlainpostAccountID
        public let nodeID: AccountDeviceID
        public let deviceID: AccountDeviceID
    }

    public func loadLastMembership() throws -> LastMembership? { try load(LastMembership.self, lastMembershipKey) }

    /// Why this device has Node-backed accounts but no membership at all, as the release of a former Node's accounts
    /// reads it. Only a leave this device chose releases them.
    public struct MissingMembership: Codable, Equatable, Sendable {
        /// When this device first found the membership missing.
        public let since: Date
        /// How many Node-backed accounts it kept then.
        public let nodeBackedAccounts: Int
    }

    /// Records that this device chose to stop using its Node (Stop Using, or a setup over a
    /// Node that refused it), before the membership goes: the release that follows is the
    /// person's choice, and a crash between the two still finishes it. `removeMembership`
    /// keeps it; the release clears it.
    /// It also records the choice itself (`stoppedByChoice`), which outlives the release.
    public func recordLeave(now: Date = Date()) throws {
        try write(try encode(Leave(at: now)), leftKey)
        try write(try encode(Leave(at: now)), stoppedKey)
    }

    private struct Leave: Codable { let at: Date }

    /// Whether this device chose to stop using its Node and its accounts aren't all released yet.
    public func hasLeft() throws -> Bool { try load(Leave.self, leftKey) != nil }

    /// Whether the person chose Stop Using here since this device's last live membership, its accounts released or
    /// not: the setup page then offers no Reconnect, though the chain that would allow one is kept. Only Stop Using
    /// records it (`recordLeave`). A live membership clears it.
    public func stoppedByChoice() throws -> Bool { try load(Leave.self, stoppedKey) != nil }

    /// No membership is here while Node-backed accounts are, and nobody chose to leave:
    /// the accounts are kept, and the page says so. The first sighting's date stays.
    public func recordMissingMembership(nodeBackedAccounts: Int, now: Date = Date()) throws {
        try lock.withLock {
            guard try load(MissingMembership.self, missingKey) == nil else { return }
            try write(try encode(MissingMembership(since: now, nodeBackedAccounts: nodeBackedAccounts)), missingKey)
        }
    }

    /// The missing membership this device found, nil when nothing is missing.
    public func loadMissingMembership() throws -> MissingMembership? { try load(MissingMembership.self, missingKey) }

    /// The Node's accounts were released (or there are none): neither a leave nor a missing
    /// membership is waiting any more.
    public func clearLeaveAndMissing() throws {
        try lock.withLock {
            try secretStore.delete(leftKey)
            try secretStore.delete(missingKey)
        }
    }

    /// Why a membership ended, once it has.
    public enum EndReason: String, Codable, Sendable {
        /// The verified chain removed this device.
        case removed
        /// This device erased the Sync Node.
        case erased
        /// This device stopped using this membership's Node while another stayed live (#76): it goes once its Node's
        /// accounts are released (`removeLeftMemberships`).
        case left
    }

    /// Why `accountID`'s membership ended: `.erased` when this device erased the Node, `.removed` for any other ended
    /// membership, nil while it is current or absent.
    public func loadEndReason(accountID: PlainpostAccountID) throws -> EndReason? {
        guard let membership = try loadMembership(accountID: accountID), membership.removed else { return nil }
        return try load(EndReason.self, endedKey(accountID)) ?? .removed
    }

    /// This device erased its Sync Node: the membership ends like a removal
    /// (so the Node's accounts are released), remembering why.
    public func markErased(accountID: PlainpostAccountID, deviceID: AccountDeviceID) throws {
        try markRemoved(accountID: accountID, deviceID: deviceID)
        try lock.withLock {
            guard let existing = try membership(accountID), existing.removed else { return }
            try write(try encode(EndReason.erased), endedKey(accountID))
        }
    }

    /// This device stopped using `accountID`'s Node while another membership stays live (#76): the membership ends
    /// like a removal, so its Node's accounts are released, and then goes (`removeLeftMemberships`).
    public func markLeft(accountID: PlainpostAccountID, deviceID: AccountDeviceID) throws {
        try markRemoved(accountID: accountID, deviceID: deviceID)
        try lock.withLock {
            guard let existing = try membership(accountID), existing.removed else { return }
            try write(try encode(EndReason.left), endedKey(accountID))
        }
    }

    /// The memberships this device left whose Node is one of `nodeIDs` (lower-case) go, now that their Node's accounts
    /// are released.
    public func removeLeftMemberships(nodeIDs: Set<String>) throws {
        for membership in try loadMemberships() where membership.removed && nodeIDs.contains(membership.nodeID.rawValue.lowercased()) {
            guard try loadEndReason(accountID: membership.accountID) == .left else { continue }
            try removeMembership(accountID: membership.accountID)
        }
    }

    /// Records that the verified chain removed this device from `accountID`.
    public func markRemoved(accountID: PlainpostAccountID, deviceID: AccountDeviceID) throws {
        try lock.withLock {
            guard let existing = try membership(accountID), existing.deviceID == deviceID else { return }
            try write(try encode(existing.markingRemoved()), membershipKey(accountID))
            try secretStore.delete(pendingKey(accountID))
        }
    }

    // MARK: Labels

    /// The device labels `accountID`'s Node served with its chain, by device ID. They are local display names only;
    /// nothing trusts them.
    public func loadLabels(accountID: PlainpostAccountID) throws -> [AccountDeviceID: String] {
        let stored = try load([String: String].self, labelsKey(accountID)) ?? [:]
        var labels: [AccountDeviceID: String] = [:]
        for (id, label) in stored {
            guard let deviceID = try? AccountDeviceID(id), NodeAccountLimits.validLabel(label) else { continue }
            labels[deviceID] = label
        }
        return labels
    }

    /// Adds or updates `accountID`'s labels; invalid ones are skipped.
    public func mergeLabels(_ labels: [AccountDeviceID: String], accountID: PlainpostAccountID) throws {
        let valid = labels.filter { NodeAccountLimits.validLabel($0.value) }
        guard !valid.isEmpty else { return }
        try lock.withLock {
            var stored = try load([String: String].self, labelsKey(accountID)) ?? [:]
            let before = stored
            for (id, label) in valid { stored[id.rawValue] = label }
            guard stored != before, stored.count <= Self.maximumLabels else { return }
            try write(try encode(stored), labelsKey(accountID))
        }
    }

    // MARK: Pending join

    public func loadPendingJoin() throws -> NodeAccountPendingJoin? { try load(NodeAccountPendingJoin.self, joinKey) }
    public func savePendingJoin(_ join: NodeAccountPendingJoin) throws { try write(try encode(join), joinKey) }
    public func clearPendingJoin() throws { try secretStore.delete(joinKey) }

    // MARK: Pending recovery

    public func loadPendingRecovery() throws -> NodeAccountPendingRecovery? { try load(NodeAccountPendingRecovery.self, recoveryKey) }
    public func savePendingRecovery(_ pending: NodeAccountPendingRecovery) throws { try write(try encode(pending), recoveryKey) }
    public func clearPendingRecovery() throws { try secretStore.delete(recoveryKey) }

    /// Forgets `accountID`'s membership on this device: the membership, its pending commits, notices, labels and end
    /// reason. The trust history and the Node session are removed by their own stores. When it was the last one, the
    /// device's setup journal, pending join and recovery and a missing membership go too. A leave recorded first
    /// (`recordLeave`) stays, so the Node's accounts are released after it.
    public func removeMembership(accountID: PlainpostAccountID) throws {
        try lock.withLock {
            var list = try memberships()
            try deleteItems(of: accountID)
            list.removeAll { $0.accountID == accountID }
            try writeIndex(list.map(\.accountID))
            if list.isEmpty { try deleteDeviceItems() }
        }
    }

    /// Forgets every membership and the device's setup journal, pending join and recovery and missing membership. A
    /// recorded leave stays.
    public func removeAllMemberships() throws {
        try lock.withLock {
            for membership in try memberships() { try deleteItems(of: membership.accountID) }
            try writeIndex([])
            try deleteDeviceItems()
        }
    }

    private func deleteItems(of accountID: PlainpostAccountID) throws {
        for item in [membershipKey(accountID), pendingKey(accountID), noticesKey(accountID), labelsKey(accountID), endedKey(accountID)] {
            try secretStore.delete(item)
        }
    }

    private func deleteDeviceItems() throws {
        for item in [genesisKey, joinKey, recoveryKey, missingKey] { try secretStore.delete(item) }
    }

    // MARK: Genesis journal

    public func loadGenesisJournal() throws -> NodeAccountGenesisJournal? { try load(NodeAccountGenesisJournal.self, genesisKey) }
    public func saveGenesisJournal(_ journal: NodeAccountGenesisJournal) throws { try write(try encode(journal), genesisKey) }
    public func clearGenesisJournal() throws { try secretStore.delete(genesisKey) }

    // MARK: Pending commits (§4.5)

    /// The commits this device made in `accountID` that its Node's chain doesn't show yet, oldest first, as exact
    /// history entry wires.
    public func loadPendingCommits(accountID: PlainpostAccountID) throws -> [Data] { try load([Data].self, pendingKey(accountID)) ?? [] }

    public func addPendingCommit(_ entry: NodeTrustHistoryEntryV2, accountID: PlainpostAccountID) throws {
        let wire = entry.wire
        try lock.withLock {
            var pending = try load([Data].self, pendingKey(accountID)) ?? []
            guard !pending.contains(wire) else { return }
            pending.append(wire)
            guard pending.count <= Self.maximumPendingCommits else { throw AccountRuntimeError.secretUnavailable }
            try write(try encode(pending), pendingKey(accountID))
        }
    }

    /// Drops `accountID`'s pending commits its Node's chain now shows.
    public func removePendingCommits(seenIn digests: Set<Data>, accountID: PlainpostAccountID) throws {
        try lock.withLock {
            let pending = try load([Data].self, pendingKey(accountID)) ?? []
            let remaining = pending.filter { wire in
                guard let entry = try? NodeTrustHistoryEntryV2.decode(wire) else { return false }
                return !digests.contains(entry.commitDigest)
            }
            guard remaining != pending else { return }
            if remaining.isEmpty { try secretStore.delete(pendingKey(accountID)) } else { try write(try encode(remaining), pendingKey(accountID)) }
        }
    }

    // MARK: Notices

    /// A membership's notices waiting to be shown, with how far through its chain they were derived, in one Keychain
    /// item: a notice and its high-water mark are written together or not at all.
    private struct NoticeRecord: Codable {
        var notices: [NodeAccountTrustNotice] = []
        var highWater: UInt64 = 0
        /// When this device first saw a recovery key. A key's own date is its signer's to choose.
        var recoveryKeySeen: [String: Date] = [:]
    }

    public func loadNotices(accountID: PlainpostAccountID) throws -> [NodeAccountTrustNotice] { try load(NoticeRecord.self, noticesKey(accountID))?.notices ?? [] }

    /// When this device first saw `key`, the head's recovery key in `accountID`.
    public func recoveryKeySeen(_ key: AccountDeviceID, accountID: PlainpostAccountID) throws -> Date? { try load(NoticeRecord.self, noticesKey(accountID))?.recoveryKeySeen[key.rawValue] }

    /// The revision `accountID`'s notices were derived through.
    public func noticeHighWater(accountID: PlainpostAccountID) throws -> UInt64 { try load(NoticeRecord.self, noticesKey(accountID))?.highWater ?? 0 }

    /// Adds `notices` and moves the high-water mark to `revision`, in one write.
    /// `seenRecoveryKey` is the head's recovery key, dated `now` if this device hasn't seen it.
    public func recordNotices(_ notices: [NodeAccountTrustNotice], through revision: UInt64, accountID: PlainpostAccountID, seenRecoveryKey: AccountDeviceID? = nil, now: Date = Date()) throws {
        try lock.withLock {
            var record = try load(NoticeRecord.self, noticesKey(accountID)) ?? NoticeRecord()
            for notice in notices where !record.notices.contains(notice) { record.notices.append(notice) }
            record.notices = Array(record.notices.suffix(Self.maximumNotices))
            record.highWater = max(record.highWater, revision)
            if let seenRecoveryKey {
                record.recoveryKeySeen = [seenRecoveryKey.rawValue: record.recoveryKeySeen[seenRecoveryKey.rawValue] ?? now]
            } else {
                record.recoveryKeySeen = [:]
            }
            try write(try encode(record), noticesKey(accountID))
        }
    }

    /// The user saw these notices of `accountID`.
    public func acknowledgeNotices(_ notices: [NodeAccountTrustNotice], accountID: PlainpostAccountID) throws {
        try lock.withLock {
            // The high-water mark stays: an acknowledged notice is never derived again.
            guard var record = try load(NoticeRecord.self, noticesKey(accountID)) else { return }
            record.notices.removeAll { notices.contains($0) }
            try write(try encode(record), noticesKey(accountID))
        }
    }

    // MARK: Index

    /// The listed memberships, in list order. A listed ID whose item is gone (a crash between the two writes) is
    /// skipped; an item that doesn't read throws.
    private func memberships() throws -> [NodeAccountMembership] {
        try index().compactMap { try load(NodeAccountMembership.self, membershipKey($0)) }
    }

    private func membership(_ accountID: PlainpostAccountID) throws -> NodeAccountMembership? {
        guard try index().contains(accountID) else { return nil }
        return try load(NodeAccountMembership.self, membershipKey(accountID))
    }

    private func index() throws -> [PlainpostAccountID] {
        let ids = try load([String].self, indexKey) ?? []
        return try ids.map { try PlainpostAccountID($0) }
    }

    private func writeIndex(_ ids: [PlainpostAccountID]) throws {
        try write(try encode(ids.map(\.rawValue)), indexKey)
    }

    // MARK: The v1 layout (clean break)

    /// The fixed-name items of the one-membership layout and of trust v1, which no reader understands any more.
    private static let v1Items = [
        "membership.v1", "genesis-journal.v1", "pending-commits.v1", "notices.v2", "notices.v3", "pending-join.v1",
        "pending-recovery.v1", "labels.v1", "ended.v1", "left.v1", "missing.v1", "last-membership.v1", "stopped.v1",
        "trust-v2.v1",
    ]

    /// The first time this Keychain group is used by a `memberships.v2` build, every item of the one-membership layout
    /// goes, and with it the trust v1 chain and group keys in the trust store. The device starts unlinked and sets up
    /// or joins again (team-foundations design §4.6); no v1 reader exists. The empty list written last marks it done.
    private func dropV1LayoutIfNeeded() throws {
        // Its own lock: every caller may hold `lock`.
        layoutLock.lock(); defer { layoutLock.unlock() }
        if checkedLayout { return }
        if try secretStore.load(indexKey) == nil {
            let knownAccount = (try? secretStore.load(key("membership.v1"))).flatMap { $0 }
                .flatMap { try? JSONDecoder().decode(LegacyAccount.self, from: $0.value) }
                .flatMap { try? PlainpostAccountID($0.accountID) }
            for item in Self.v1Items { try secretStore.delete(key(item)) }
            try dropsTrustV1?(knownAccount.map { [$0] } ?? [])
            try secretStore.replace(Data("[]".utf8), key: indexKey, attributes: .deviceOnly)
        }
        checkedLayout = true
    }

    private struct LegacyAccount: Decodable { let accountID: String }

    private func write(_ data: Data, _ key: AccountSecretKey) throws {
        try dropV1LayoutIfNeeded()
        try secretStore.replace(data, key: key, attributes: .deviceOnly)
    }

    // MARK: Encoding

    private func load<T: Decodable>(_ type: T.Type, _ key: AccountSecretKey) throws -> T? {
        try dropV1LayoutIfNeeded()
        guard let record = try secretStore.load(key) else { return nil }
        guard record.attributes == .deviceOnly, let value = try? JSONDecoder().decode(type, from: record.value) else { throw AccountRuntimeError.corruptSecret }
        return value
    }

    private func encode<T: Encodable>(_ value: T) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        return try encoder.encode(value)
    }
}

extension AccountCredentialStore {
    /// The Node-account store in this credential store's Keychain group, so
    /// the app and the Mac service read the same memberships.
    public func makeNodeAccountStore() -> NodeAccountStore {
        NodeAccountStore(secretStore: secretStoreForNodeAccount, accessGroup: accessGroupForNodeAccount, dropsTrustV1: { [self] known in try self.dropTrustV1(knownAccountIDs: known) })
    }
}
