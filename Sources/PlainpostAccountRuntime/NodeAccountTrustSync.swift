import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let nodeAccountTrustLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-trust")

/// Keeps a Node-account device's verified chain in step with its Node and submits the device's own changes. The Node
/// only orders: every entry is verified here, from this device's own checkpoint, before it is believed; a Node that
/// serves an older or another head is reported, never followed, and the device re-sends the commits it made when the
/// Node lags.
public actor NodeAccountTrustSync {
    public enum Outcome: Equatable, Sendable {
        /// The device holds the Node's head.
        case current(head: NodeTrustCheckpointV1)
        /// New entries were verified and installed. `notices` are the changes among them this device shows (also kept
        /// in the store until acknowledged).
        case advanced(head: NodeTrustCheckpointV1, notices: [NodeAccountTrustNotice])
        /// The verified head no longer holds this device: it was removed.
        case removed(head: NodeTrustCheckpointV1)
        /// The Node's head is older than this device's (a restored backup). `resent` of this device's own missing
        /// commits were sent again; `waitingForOtherDevices` when commits by other devices are still missing and only
        /// they can re-send them.
        case rollbackDetected(nodeHead: NodeTrustCheckpointV1, resent: Int, waitingForOtherDevices: Bool)
        /// The Node's chain couldn't be matched to this device's: they diverge, or the Node is behind by more than the
        /// entries this device keeps, which it can't tell from a fork. Fails closed (this device keeps its head).
        case forkDetected(nodeHead: NodeTrustCheckpointV1)
        /// The chain goes on with a change signed under a key suite this build does not know: a newer Plainpost made
        /// it. This device stays at `head` until it is updated; never a security error.
        case updateRequired(head: NodeTrustCheckpointV1)
    }

    public enum Failure: Error, Equatable, Sendable {
        /// This device holds no verified head for the account, or its Node record doesn't match the pinned key.
        case noVerifiedHead
        /// The Node sent entries that don't verify, or a removal that the verified chain doesn't show.
        case untrustedChain
    }

    private let trust: AccountTrustCoordinator
    private let client: NodeTrustClient
    private let membership: NodeAccountMembership
    private let nodeAccounts: NodeAccountStore
    private let now: @Sendable () -> Date

    public init(now: @escaping @Sendable () -> Date = Date.init, trust: AccountTrustCoordinator, client: NodeTrustClient, membership: NodeAccountMembership, nodeAccounts: NodeAccountStore) {
        self.now = now
        self.trust = trust
        self.client = client
        self.membership = membership
        self.nodeAccounts = nodeAccounts
    }

    /// The Node's signing key from the verified head, checked against the pinned digest.
    func nodeSigningKey() async throws -> (head: AccountTrustStateV2, key: Data) {
        guard let head = try await trust.currentState(), head.accountID == membership.accountID,
              let node = head.nodeRecord, node.deviceID == membership.nodeID, node.suite == AccountTrustV2.suiteP256,
              NodeAccountCrypto.sha256(node.signingKey) == membership.nodeSigningKeyDigest
        else { throw Failure.noVerifiedHead }
        return (head, node.signingKey)
    }

    /// Pages the Node's chain after the device's head, verifies and installs it, re-sends this device's unseen
    /// commits, and reports what changed.
    public func synchronize() async throws -> Outcome {
        // What an earlier run installed and died before noticing.
        var notices = try await publishNotices()
        let (start, key) = try await nodeSigningKey()
        var cursor = NodeTrustCheckpointV1(start)
        var accepted: [AccountTrustAcceptedV2] = []
        var labels: [AccountDeviceID: String] = [:]
        var nodeHead = cursor
        var removedByNode = false
        var recoveryHold = false
        while true {
            let page: NodeTrustVerifiedPage
            do {
                page = try await client.chainPage(after: cursor, pin: .key(key)).page
            } catch NodeTrustClientError.notFound {
                // The Node doesn't know this device's head: it lags behind it or holds another chain.
                return try await divergence(key: key, local: cursor)
            }
            removedByNode = removedByNode || page.removed
            recoveryHold = page.recoveryHold
            nodeHead = page.head
            labels.merge(page.labels) { _, new in new }
            if !page.entries.isEmpty {
                do {
                    accepted += try await trust.acceptHistory(page.entries)
                } catch let update as AccountTrustUpdateRequired {
                    nodeAccountTrustLogger.notice("node_trust_update_required revision=\(update.revision, privacy: .public)")
                    guard let head = try await trust.currentState() else { throw Failure.noVerifiedHead }
                    return .updateRequired(head: NodeTrustCheckpointV1(head))
                } catch {
                    nodeAccountTrustLogger.error("node_trust_sync_refused_entries error=\(String(reflecting: error), privacy: .public)")
                    throw Failure.untrustedChain
                }
                cursor = page.entries[page.entries.count - 1].checkpoint
                try? nodeAccounts.mergeLabels(page.labels, accountID: membership.accountID)
                // Noticed page by page: a later failure, or a kill, loses nothing already installed.
                notices += try await publishNotices()
            }
            guard page.more else { break }
        }
        guard cursor == nodeHead else { throw Failure.untrustedChain }
        try nodeAccounts.removePendingCommits(seenIn: Set(accepted.map(\.entry.commitDigest)), accountID: membership.accountID)
        // Display names only; a failure to keep them changes nothing else.
        try? nodeAccounts.mergeLabels(labels, accountID: membership.accountID)
        guard let head = try await trust.currentState() else { throw Failure.noVerifiedHead }
        guard head.member(membership.deviceID) != nil else {
            // Only the verified chain says this device is gone.
            return .removed(head: NodeTrustCheckpointV1(head))
        }
        // A Node that answers device-removed while the verified chain still holds this device is not believed.
        guard !removedByNode else { throw Failure.untrustedChain }
        _ = try await resendPending(nodeHead: nodeHead)
        // A restored Node waits for a member's word that this is its head. This device holds exactly what it serves,
        // and has verified it, so a key used or replaced since can't work unnoticed: a device ahead of the Node
        // re-sends first, through `divergence`, and comes here after.
        if recoveryHold, NodeTrustCheckpointV1(head) == nodeHead {
            do { try await client.confirmRecoveryRoutes(head: nodeHead) } catch {
                nodeAccountTrustLogger.error("node_trust_recovery_confirm_failed error=\(String(reflecting: error), privacy: .public)")
            }
        }
        return accepted.isEmpty ? .current(head: nodeHead) : .advanced(head: NodeTrustCheckpointV1(head), notices: notices)
    }

    /// Derives notices from the kept entries past the persisted high-water mark, in the same fence as an install, and
    /// records them with the mark in one write. A device isn't told of what came before it joined.
    @discardableResult
    public func publishNotices() async throws -> [NodeAccountTrustNotice] {
        let identity = membership.deviceID
        let accountID = membership.accountID
        let store = nodeAccounts
        let now = self.now()
        return try await trust.withInstalledHistory { entries in
            guard let last = entries.last else { return [] }
            let joined = entries.first { $0.state.member(identity) != nil }?.state.revision.value ?? last.state.revision.value
            let from = max(joined, try store.noticeHighWater(accountID: accountID))
            let verified = Self.reverify(entries)
            let fresh = verified.filter { $0.entry.state.revision.value > from }
            let before = entries.last { $0.state.revision.value <= from }?.state
            let labels = (try? store.loadLabels(accountID: accountID)) ?? [:]
            let notices = AccountTrustCoordinator.notices(in: fresh, before: before, labels: labels, viewer: identity, now: now)
            let person = last.state.member(identity)?.personID
            let key = person.flatMap { last.state.recoveryKey(of: $0) }?.deviceID
            try store.recordNotices(notices, through: last.state.revision.value, accountID: accountID, seenRecoveryKey: key, now: now)
            return notices
        }
    }

    /// The acts of a kept run of entries, each verified again from the one before it (the first has no predecessor
    /// here and is skipped).
    static func reverify(_ entries: [NodeTrustHistoryEntryV2]) -> [AccountTrustAcceptedV2] {
        var result: [AccountTrustAcceptedV2] = []
        for (previous, entry) in zip(entries, entries.dropFirst()) {
            let head = previous.state
            guard var chain = try? AccountTrustChainV2(
                checkpoint: AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: head.commitDigest, policy: head.policy), head: head
            ), let verified = try? chain.append(entry.state) else { continue }
            result.append(AccountTrustAcceptedV2(entry: entry, verified: verified))
        }
        return result
    }

    /// Submits one change this device (or, for a recovery use, its key) signed on its current head. The commit is kept
    /// as pending until the device installs it, so a lost answer re-sends the same bytes. A stale parent syncs and
    /// reports it; the caller rebuilds the change on the new head.
    public func submit(_ entry: NodeTrustHistoryEntryV2) async throws -> NodeTrustCheckpointV1 {
        guard entry.state.signerDeviceID == membership.deviceID, let parent = entry.state.previousCommitDigest else { throw NodeTrustClientError.refused(.notSigner) }
        guard let head = try await trust.currentState() else { throw Failure.noVerifiedHead }
        guard head.commitDigest == parent else { throw NodeTrustClientError.staleParent(NodeTrustCheckpointV1(head)) }
        try nodeAccounts.addPendingCommit(entry, accountID: membership.accountID)
        let accepted: NodeTrustCheckpointV1
        do {
            accepted = try await client.submit(entry, parent: NodeTrustCheckpointV1(head))
        } catch NodeTrustClientError.staleParent(let nodeHead) {
            try nodeAccounts.removePendingCommits(seenIn: [entry.commitDigest], accountID: membership.accountID)
            _ = try? await synchronize()
            throw NodeTrustClientError.staleParent(nodeHead)
        } catch NodeTrustClientError.refused(let code) {
            try nodeAccounts.removePendingCommits(seenIn: [entry.commitDigest], accountID: membership.accountID)
            throw NodeTrustClientError.refused(code)
        } catch NodeTrustClientError.updateRequired {
            try nodeAccounts.removePendingCommits(seenIn: [entry.commitDigest], accountID: membership.accountID)
            throw NodeTrustClientError.updateRequired
        }
        guard accepted == entry.checkpoint else { throw NodeTrustClientError.untrustedResponse }
        try await trust.acceptHistory([entry])
        try nodeAccounts.removePendingCommits(seenIn: [entry.commitDigest], accountID: membership.accountID)
        return accepted
    }

    /// The Node doesn't know this device's head. If the Node's head is one this device verified (a restored backup),
    /// it lags and the device re-sends its own commits from there; otherwise the chains fork, or the Node is further
    /// behind than this device remembers, which it can't tell from a fork.
    private func divergence(key: Data, local: NodeTrustCheckpointV1) async throws -> Outcome {
        let nodeHead = try await client.chainPage(after: nil, pin: .key(key), limit: 1).page.head
        let kept = try await trust.recentHistory()
        guard nodeHead.revision < local.revision,
              let position = kept.firstIndex(where: { $0.state.revision == nodeHead.revision }),
              kept[position].commitDigest == nodeHead.commitDigest
        else {
            nodeAccountTrustLogger.error("node_trust_fork node_revision=\(nodeHead.revision.value, privacy: .public)")
            return .forkDetected(nodeHead: nodeHead)
        }
        nodeAccountTrustLogger.error("node_trust_rollback node_revision=\(nodeHead.revision.value, privacy: .public) local_revision=\(local.revision.value, privacy: .public)")
        // Re-send, in order, the missing commits this device signed. A commit by another device can only come from it.
        var resent = 0
        var parent = nodeHead
        for entry in kept[(position + 1)...] {
            guard entry.state.signerDeviceID == membership.deviceID else {
                return .rollbackDetected(nodeHead: parent, resent: resent, waitingForOtherDevices: true)
            }
            do {
                parent = try await client.submit(entry, parent: parent)
                resent += 1
            } catch NodeTrustClientError.staleParent(let head) {
                return .rollbackDetected(nodeHead: head, resent: resent, waitingForOtherDevices: true)
            }
        }
        return .rollbackDetected(nodeHead: parent, resent: resent, waitingForOtherDevices: false)
    }

    /// Re-sends this device's pending commits that build on the Node's head: their answers were lost, and the Node's
    /// chain doesn't show them.
    private func resendPending(nodeHead: NodeTrustCheckpointV1) async throws -> Int {
        var resent = 0
        for wire in try nodeAccounts.loadPendingCommits(accountID: membership.accountID) {
            guard let entry = try? NodeTrustHistoryEntryV2.decode(wire),
                  let head = try await trust.currentState(),
                  entry.state.previousCommitDigest == head.commitDigest,
                  NodeTrustCheckpointV1(head) == nodeHead
            else { continue }
            do {
                _ = try await submit(entry)
                resent += 1
            } catch {
                nodeAccountTrustLogger.error("node_trust_resend_failed error=\(String(reflecting: error), privacy: .public)")
            }
        }
        return resent
    }
}
