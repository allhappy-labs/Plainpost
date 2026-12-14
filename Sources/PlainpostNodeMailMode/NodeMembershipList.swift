import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The Sync Node page's list of this device's memberships (both apps, `PlainpostNodeAccountState.memberships`), and the
/// one warning it carries: the same mail address under two memberships. A provider mailbox in two tenants can't be seen
/// across tenants without leaking it; only the device that holds both can tell (team-foundations design §8).
public enum NodeMembershipList {
    /// The mail addresses this device has through each Node, by lowercased Node ID: the emails of the accounts whose
    /// source names that Node (a Direct source names none), lowercased and sorted.
    public static func addressesByNode(sources: [AccountMailSource], accounts: [CoreAPIV1.RegistryAccount]) -> [String: [String]] {
        let emails = Dictionary(accounts.map { ($0.accountID, $0.email) }, uniquingKeysWith: { first, _ in first })
        var byNode: [String: Set<String>] = [:]
        for source in sources {
            guard let node = source.nodeID?.lowercased(), let email = emails[source.accountID.rawValue] else { continue }
            let address = email.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            guard !address.isEmpty else { continue }
            byNode[node, default: []].insert(address)
        }
        return byNode.mapValues { $0.sorted() }
    }

    /// `addressesByNode` from this device's app DB and the core's registry; nil when either doesn't read now.
    public static func local(store: SQLiteMailStore) -> [String: [String]]? {
        guard let sources = try? store.mailSources(), let accounts = try? store.registryAccounts() else { return nil }
        return addressesByNode(sources: sources, accounts: accounts)
    }

    /// Each Node's client status by lowercased Node ID, from the core's persisted rows (`NodeClientStatus`: one
    /// supervisor per membership's Node, #76); nil when it doesn't read now.
    public static func statusByNode(store: SQLiteMailStore) -> [String: String]? {
        guard let status = try? store.nodeClientStatus() else { return nil }
        return statusByNode(status.nodes ?? [])
    }

    /// `statusByNode` over the rows.
    public static func statusByNode(_ rows: [CoreAPIV1.NodeClientStatusRow]) -> [String: String] {
        Dictionary(rows.map { ($0.nodeID.lowercased(), $0.state.rawValue) }, uniquingKeysWith: { first, _ in first })
    }

    /// The addresses that live memberships on two or more different Nodes both hold, sorted. Memberships of one Node
    /// share its accounts, so they never count twice; an ended membership's leftovers don't count.
    public static func sharedAddresses(_ memberships: [PlainpostNodeAccountState.MembershipSummary]) -> [String] {
        var nodesByAddress: [String: Set<String>] = [:]
        for membership in memberships where !membership.ended {
            for address in membership.addresses { nodesByAddress[address, default: []].insert(membership.nodeID.lowercased()) }
        }
        return nodesByAddress.filter { $0.value.count > 1 }.keys.sorted()
    }
}
