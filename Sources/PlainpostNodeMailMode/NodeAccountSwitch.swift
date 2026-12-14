import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport

/// Matches a local account to the Sync Node's copy of it. The switch itself (the source flip) is the core's
/// switcher (P6-sw, `AttachNodeAccount`); this keeps the address match and its failures for the move flows.
public enum NodeAccountSwitch {
    /// Why an account couldn't be matched to the Node's copy.
    public enum Failure: Error, Equatable, Sendable {
        /// The Sync Node has no mail account with this address yet.
        case accountNotOnNode(email: String)
        /// The Sync Node lists more than one mail account with this address.
        case ambiguousAccount(email: String)
    }

    /// The Node's copy of a local account: the one catalog account with its address.
    public static func nodeAccount(for email: EmailAddress, in accounts: [NodeMailAccount]) throws -> NodeMailAccount {
        let address = email.rawValue.lowercased()
        let matches = accounts.filter { normalized($0.providerIdentity) == address }
        guard let match = matches.first else { throw Failure.accountNotOnNode(email: email.rawValue) }
        guard matches.count == 1 else { throw Failure.ambiguousAccount(email: email.rawValue) }
        return match
    }

    static func normalized(_ identity: String) -> String {
        identity.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }
}
