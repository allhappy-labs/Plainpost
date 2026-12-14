import CryptoKit
import Foundation
import PlainpostAccountProtocol

/// What this device holds of a Node account's trust chain: the verified head, the device-local checkpoint it resumes
/// from (trust-transcript.md, "Checkpoints"), and a bounded window of the latest verified entries (notices, a lagging
/// Node's re-send). There is no group key (trust v2, D3).
struct AccountTrustStoreState: Sendable {
    let headValue: Data
    let snapshotDigest: Data
    let checkpoint: AccountTrustCheckpointV2
    /// Oldest first; the last is the head.
    let recent: [NodeTrustHistoryEntryV2]
    var cleanupRequired: Bool

    var head: NodeTrustHistoryEntryV2 { recent[recent.count - 1] }
}

/// The device's verified trust heads, one per account. A single CAS-protected head pointer selects one immutable
/// snapshot, so a crash before the pointer moves leaves the prior head usable and a losing fork can only leave an
/// unreachable snapshot, which the index collects.
public final class AccountTrustStore: @unchecked Sendable {
    private let secretStore: any AccountSecretStoring
    private let service: String
    private let accessGroup: String?
    private let operationFence: any AccountOperationFencing
    private let lock = NSLock()

    /// The latest verified entries a device keeps beside its head: at most this many, and at most `recentWindowBytes`
    /// of them (the head always stays).
    static let recentWindowEntries = 64
    static let recentWindowBytes = 2 << 20

    public init(
        secretStore: any AccountSecretStoring = KeychainAccountSecretStore(),
        service: String = "com.marynavdovenko.Plainpost.AccountTrust",
        accessGroup: String? = nil,
        operationFence: any AccountOperationFencing = FileAccountOperationFence.production()
    ) {
        self.secretStore = secretStore
        self.service = service
        self.accessGroup = accessGroup
        self.operationFence = operationFence
    }

    func loadState(for accountID: PlainpostAccountID) throws -> AccountTrustStoreState? {
        try withAccountFence(for: accountID) {
            lock.lock(); defer { lock.unlock() }
            return try loadStateLocked(for: accountID)
        }
    }

    func withAccountFence<T>(for accountID: PlainpostAccountID, _ operation: () throws -> T) throws -> T {
        try operationFence.withLock(accountID: accountID, operation)
    }

    /// Installs `accepted` (verified successors of `expected`'s head, or a chain from genesis or a checkpoint when the
    /// store holds none) as the new head, keeping the latest entries.
    func install(_ accepted: [NodeTrustHistoryEntryV2], checkpoint: AccountTrustCheckpointV2, expected: AccountTrustStoreState?) throws -> AccountTrustStoreState {
        guard let last = accepted.last else { throw AccountProtocolError.invalidTransition }
        return try withAccountFence(for: last.state.accountID) {
            lock.lock(); defer { lock.unlock() }
            guard expected?.cleanupRequired != true else { throw AccountRuntimeError.secretUnavailable }
            guard checkpoint.accountID == last.state.accountID, checkpoint.revision == last.state.revision, checkpoint.commitDigest == last.commitDigest else {
                throw AccountProtocolError.invalidTransition
            }
            // The kept entries stay a contiguous run: the stored ones only when `accepted` follows them.
            let continues = expected.map { accepted[0].state.previousCommitDigest == $0.head.commitDigest } ?? false
            let window = Self.window((continues ? expected!.recent : []) + accepted)
            let snapshot = StoredTrustSnapshot(version: 4, checkpoint: AccountTrustCodecV2.encodeCheckpoint(checkpoint), entries: window.map(\.wire))
            return try installSnapshot(snapshot, accountID: checkpoint.accountID, expected: expected)
        }
    }

    /// Forgets the account's trust on this device (the membership ended or was abandoned).
    func remove(accountID: PlainpostAccountID) throws {
        try withAccountFence(for: accountID) {
            lock.lock(); defer { lock.unlock() }
            try secretStore.delete(headKey(for: accountID))
            _ = try reconcileGCIndex(accountID: accountID, reachable: [])
        }
    }

    /// The newest entries that fit the window, ending at the last.
    static func window(_ entries: [NodeTrustHistoryEntryV2]) -> [NodeTrustHistoryEntryV2] {
        var kept: [NodeTrustHistoryEntryV2] = []
        var bytes = 0
        for entry in entries.reversed() {
            if kept.contains(where: { $0.state.revision == entry.state.revision }) { continue }
            guard kept.isEmpty || (kept.count < recentWindowEntries && bytes + entry.wire.count <= recentWindowBytes) else { break }
            kept.append(entry)
            bytes += entry.wire.count
        }
        return kept.reversed()
    }

    private func installSnapshot(_ snapshot: StoredTrustSnapshot, accountID: PlainpostAccountID, expected: AccountTrustStoreState?) throws -> AccountTrustStoreState {
        let snapshotValue = try Self.encode(snapshot)
        let snapshotDigest = Data(SHA256.hash(data: snapshotValue))
        let key = snapshotKey(for: accountID, digest: snapshotDigest)
        try reserveIndexedKey(key, accountID: accountID)
        try saveImmutable(snapshotValue, key: key)
        let pointer = StoredTrustHead(version: 4, checkpoint: snapshot.checkpoint, snapshotDigest: snapshotDigest)
        let pointerValue = try Self.encode(pointer)
        if try secretStore.compareAndSwap(expected: expected?.headValue, replacement: pointerValue, key: headKey(for: accountID), attributes: .deviceOnly) {
            var state = try decodeState(accountID: accountID, headValue: pointerValue, pointer: pointer, snapshotValue: snapshotValue)
            state.cleanupRequired = !((try? reconcileGCIndex(accountID: accountID, reachable: [key])) ?? false)
            return state
        }
        guard let winner = try loadStateLocked(for: accountID) else { throw AccountRuntimeError.secretUnavailable }
        let installing = try AccountTrustCodecV2.decodeCheckpoint(snapshot.checkpoint)
        if winner.checkpoint.revision > installing.revision { throw AccountProtocolError.rollback }
        if winner.checkpoint.revision == installing.revision {
            guard winner.checkpoint.commitDigest == installing.commitDigest else { throw AccountProtocolError.equivocation }
            return winner
        }
        throw AccountRuntimeError.secretUnavailable
    }

    private func loadStateLocked(for accountID: PlainpostAccountID) throws -> AccountTrustStoreState? {
        guard let headRecord = try secretStore.load(headKey(for: accountID)) else {
            guard try reconcileGCIndex(accountID: accountID, reachable: []) else { throw AccountRuntimeError.secretUnavailable }
            return nil
        }
        guard headRecord.attributes == .deviceOnly,
              let pointer = try? Self.decode(StoredTrustHead.self, from: headRecord.value), pointer.version == 4,
              let snapshotRecord = try secretStore.load(snapshotKey(for: accountID, digest: pointer.snapshotDigest)),
              snapshotRecord.attributes == .deviceOnly
        else { throw AccountRuntimeError.corruptSecret }
        var state = try decodeState(accountID: accountID, headValue: headRecord.value, pointer: pointer, snapshotValue: snapshotRecord.value)
        state.cleanupRequired = !((try? reconcileGCIndex(accountID: accountID, reachable: [snapshotKey(for: accountID, digest: pointer.snapshotDigest)])) ?? false)
        return state
    }

    /// Reads a snapshot back and checks that it is what its pointer names: the checkpoint is the last entry's, and the
    /// window is a contiguous run of successors (each was verified before it was stored; this only catches a store that
    /// changed under the app).
    private func decodeState(accountID: PlainpostAccountID, headValue: Data, pointer: StoredTrustHead, snapshotValue: Data) throws -> AccountTrustStoreState {
        guard Data(SHA256.hash(data: snapshotValue)) == pointer.snapshotDigest,
              let snapshot = try? Self.decode(StoredTrustSnapshot.self, from: snapshotValue), snapshot.version == 4, snapshot.checkpoint == pointer.checkpoint,
              let checkpoint = try? AccountTrustCodecV2.decodeCheckpoint(snapshot.checkpoint), checkpoint.accountID == accountID,
              !snapshot.entries.isEmpty, snapshot.entries.count <= Self.recentWindowEntries,
              let entries = try? snapshot.entries.map(NodeTrustHistoryEntryV2.decode),
              let last = entries.last, last.state.accountID == accountID, last.state.revision == checkpoint.revision, last.commitDigest == checkpoint.commitDigest,
              last.state.epoch == checkpoint.epoch, last.state.policy == checkpoint.policy,
              zip(entries, entries.dropFirst()).allSatisfy({ $1.state.previousCommitDigest == $0.commitDigest })
        else { throw AccountRuntimeError.corruptSecret }
        return AccountTrustStoreState(headValue: headValue, snapshotDigest: pointer.snapshotDigest, checkpoint: checkpoint, recent: entries, cleanupRequired: false)
    }

    // MARK: Snapshot index

    private func reserveIndexedKey(_ key: AccountSecretKey, accountID: PlainpostAccountID) throws {
        let indexKey = gcIndexKey(for: accountID)
        for _ in 0 ..< 8 {
            let existing = try secretStore.load(indexKey)
            var index = try decodeGCIndex(existing, accountID: accountID)
            if index.snapshots.contains(key.account) { return }
            index.snapshots = (index.snapshots + [key.account]).sorted()
            guard index.isValid(accountID: accountID) else { throw AccountRuntimeError.secretUnavailable }
            if try secretStore.compareAndSwap(expected: existing?.value, replacement: Self.encode(index), key: indexKey, attributes: .deviceOnly) { return }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Deletes every indexed snapshot but `reachable`. False when a delete failed (it is retried on the next load).
    private func reconcileGCIndex(accountID: PlainpostAccountID, reachable: Set<AccountSecretKey>) throws -> Bool {
        let indexKey = gcIndexKey(for: accountID)
        for _ in 0 ..< 8 {
            guard let existing = try secretStore.load(indexKey) else { return true }
            var index = try decodeGCIndex(existing, accountID: accountID)
            var failed = false
            for account in index.snapshots where !reachable.contains(secretKey(account: account)) {
                do {
                    try secretStore.delete(secretKey(account: account))
                    index.snapshots.removeAll { $0 == account }
                } catch { failed = true }
            }
            guard !failed else { return false }
            let replacement = try Self.encode(index)
            if replacement == existing.value { return true }
            if try secretStore.compareAndSwap(expected: existing.value, replacement: replacement, key: indexKey, attributes: .deviceOnly) { return true }
        }
        return false
    }

    private func decodeGCIndex(_ record: AccountSecretRecord?, accountID: PlainpostAccountID) throws -> StoredTrustGCIndex {
        guard let record else { return StoredTrustGCIndex() }
        guard record.attributes == .deviceOnly, let index = try? Self.decode(StoredTrustGCIndex.self, from: record.value), index.isValid(accountID: accountID) else {
            throw AccountRuntimeError.corruptSecret
        }
        return index
    }

    private func saveImmutable(_ value: Data, key: AccountSecretKey) throws {
        if try secretStore.compareAndSwap(expected: nil, replacement: value, key: key, attributes: .deviceOnly) { return }
        guard let existing = try secretStore.load(key), existing.attributes == .deviceOnly, existing.value == value else { throw AccountRuntimeError.corruptSecret }
    }

    // MARK: Trust v1 (clean break)

    /// Deletes every trust v1 item this store's Keychain group holds: v1 heads, snapshots, group-key material and their
    /// index. A v1 chain is never read again (team-foundations design §4.6); the device starts unlinked. Where the
    /// secret store can't list, only the named account's items go.
    func dropTrustV1(knownAccountIDs: [PlainpostAccountID] = []) throws {
        let prefixes = ["trust-head.v3.", "trust-snapshot.v3.", "trust-material.v3.", "trust-gc-index.v1."]
        var accounts: [String] = []
        if let listing = secretStore as? any AccountSecretListing {
            accounts = try listing.accounts(service: service, accessGroup: accessGroup).filter { name in prefixes.contains { name.hasPrefix($0) } }
        } else {
            accounts = knownAccountIDs.flatMap { ["trust-head.v3.\($0.rawValue)", "trust-gc-index.v1.\($0.rawValue)"] }
        }
        for account in accounts { try secretStore.delete(secretKey(account: account)) }
    }

    /// The accounts this store keeps a head for, from the item names alone (no state is read). Empty where the secret
    /// store can't list.
    func accountIDs() throws -> [PlainpostAccountID] {
        guard let listing = secretStore as? any AccountSecretListing else { return [] }
        let prefix = "trust-head.v4."
        return try listing.accounts(service: service, accessGroup: accessGroup)
            .filter { $0.hasPrefix(prefix) }
            .compactMap { try? PlainpostAccountID(String($0.dropFirst(prefix.count))) }
    }

    private func secretKey(account: String) -> AccountSecretKey { AccountSecretKey(service: service, account: account, accessGroup: accessGroup) }
    private func headKey(for accountID: PlainpostAccountID) -> AccountSecretKey { secretKey(account: "trust-head.v4.\(accountID.rawValue)") }
    private func snapshotKey(for accountID: PlainpostAccountID, digest: Data) -> AccountSecretKey {
        secretKey(account: "trust-snapshot.v4.\(accountID.rawValue).\(AccountWireCodec.encodeBase64URL(digest))")
    }
    private func gcIndexKey(for accountID: PlainpostAccountID) -> AccountSecretKey { secretKey(account: "trust-gc-index.v2.\(accountID.rawValue)") }

    private static func encode<T: Encodable>(_ value: T) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        return try encoder.encode(value)
    }

    private static func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T { try JSONDecoder().decode(type, from: data) }
}

struct StoredTrustGCIndex: Codable, Equatable, Sendable {
    var version = 2
    var snapshots: [String] = []

    /// A few snapshots at most: the head's, and those a crash or a lost race left.
    static let maximumSnapshots = 32

    func isValid(accountID: PlainpostAccountID) -> Bool {
        let prefix = "trust-snapshot.v4.\(accountID.rawValue)."
        return version == 2 && snapshots.count <= Self.maximumSnapshots && snapshots == Array(Set(snapshots)).sorted()
            && snapshots.allSatisfy { value in
                guard value.hasPrefix(prefix) else { return false }
                let digest = String(value.dropFirst(prefix.count))
                return !digest.contains(".") && (try? AccountWireCodec.decodeBase64URL(digest, exactBytes: 32)) != nil
            }
    }
}

private struct StoredTrustHead: Codable {
    let version: Int
    /// The canonical `account.trust-checkpoint.v2`.
    let checkpoint: Data
    let snapshotDigest: Data
}

private struct StoredTrustSnapshot: Codable {
    let version: Int
    let checkpoint: Data
    /// Exact `account.trust-history-entry.v2` wires, oldest first; the last is the head.
    let entries: [Data]
}
