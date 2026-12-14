import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport

/// Validates an account-bound Node source proposal. This does not persist a
/// source or establish a trusted session: the caller must obtain the Node ID
/// and trust epoch from a verified broker, then recheck the source with CAS.
/// `propose` throws a `Refusal` naming the first check that failed.
public enum NodeAttachAdmission {
    /// Which check refused a proposal. Every refusal is a refusal; the case only says which
    /// one, so a failed switch can be reported and diagnosed.
    public enum Refusal: Error, Equatable, Sendable {
        /// The local account or its source isn't the Direct one at the expected generation.
        case sourceChanged
        /// The Node's copy of the account isn't ready.
        case nodeAccountNotReady
        /// The Node's copy is of a provider kind this app can't switch to.
        case providerKind
        /// The Node's copy is of another address.
        case identityMismatch
        /// The Node's folder list fails a check; the reason names which.
        case invalidMailboxes(MailboxProblem)

        /// A short, stable code a user can report; never an address or a secret.
        public var code: String {
            switch self {
            case .sourceChanged: "source_changed"
            case .nodeAccountNotReady: "node_account_not_ready"
            case .providerKind: "provider_kind"
            case .identityMismatch: "identity_mismatch"
            case .invalidMailboxes(let problem): "invalid_mailboxes.\(problem.rawValue)"
            }
        }
    }

    /// What's wrong with the Node's folder list for an account.
    public enum MailboxProblem: String, Equatable, Sendable, CaseIterable {
        /// No folders, or more than a page of them.
        case count
        /// A folder belongs to another logical mailbox.
        case owner
        /// A folder role this app doesn't know.
        case role
        /// An empty, padded, oversized or NUL-containing folder handle.
        case handle
        /// Two folders with the same handle.
        case duplicateHandle = "duplicate_handle"
        /// No inbox, or more than one.
        case inbox
        /// Two folders with the same special role.
        case duplicateRole = "duplicate_role"
    }

    public static func propose(
        account: Account,
        source: AccountMailSource,
        expectedGeneration: Int64,
        nodeID: AccountDeviceID,
        nodeAccount: NodeMailAccount
    ) throws -> AccountMailSource {
        guard source.accountID == account.id,
              source.kind == .direct,
              source.generation == expectedGeneration,
              expectedGeneration >= 0,
              expectedGeneration < Int64.max
        else { throw Refusal.sourceChanged }
        guard nodeAccount.state == .ready else { throw Refusal.nodeAccountNotReady }
        guard ["gmail", "generic"].contains(nodeAccount.providerKind) else { throw Refusal.providerKind }
        guard !nodeAccount.providerIdentity.isEmpty,
              nodeAccount.providerIdentity.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                == account.email.rawValue.lowercased()
        else { throw Refusal.identityMismatch }
        if let problem = mailboxProblem(nodeAccount.mailboxes, owner: nodeAccount.logicalMailboxID) {
            throw Refusal.invalidMailboxes(problem)
        }

        let proposal = source.nodeBacked(
            nodeID: nodeID.rawValue,
            logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(nodeAccount.logicalMailboxID),
            providerIdentity: nodeAccount.providerIdentity
        )
        try proposal.validate()
        return proposal
    }

    /// The first problem with the Node's folder list, or nil when it can be switched to.
    static func mailboxProblem(
        _ mailboxes: [SyncNodeProviderMailbox], owner: LogicalMailboxID
    ) -> MailboxProblem? {
        let allowedRoles: Set<String> = ["inbox", "sent", "drafts", "trash", "junk", "archive", "all", "other"]
        guard !mailboxes.isEmpty, mailboxes.count <= Int(NodeSyncLimits.maximumPageSize) else { return .count }
        guard mailboxes.allSatisfy({ $0.logicalMailboxID == owner }) else { return .owner }
        guard mailboxes.allSatisfy({ allowedRoles.contains($0.role) }) else { return .role }
        guard mailboxes.allSatisfy({ mailbox in
            !mailbox.mailboxHandle.isEmpty &&
            mailbox.mailboxHandle == mailbox.mailboxHandle.trimmingCharacters(in: .whitespacesAndNewlines) &&
            mailbox.mailboxHandle.utf8.count <= NodeSyncLimits.maximumIdentifierBytes &&
            !mailbox.mailboxHandle.unicodeScalars.contains(where: { $0.value == 0 })
        }) else { return .handle }
        let handles = mailboxes.map(\.mailboxHandle)
        guard Set(handles).count == handles.count else { return .duplicateHandle }
        let specialRoles = mailboxes.map(\.role).filter { $0 != "other" }
        guard specialRoles.filter({ $0 == "inbox" }).count == 1 else { return .inbox }
        guard Set(specialRoles).count == specialRoles.count else { return .duplicateRole }
        return nil
    }
}
