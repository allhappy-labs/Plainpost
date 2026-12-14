import PlainpostAgent
import PlainpostCore

/// The account an Ask Mail turn works in, for the usage record of its model requests.
enum MailAgentAccountScope {
    /// How many of a scope's messages are looked at; a list scope can hold hundreds.
    static let sampleLimit = 50

    /// The one account the scope's messages belong to; with no scope, the only account there
    /// is. Nil when the chat spans several accounts, or the account isn't known.
    @MainActor
    static func accountID(for scope: AgentScope?, backend: any MailAgentBackend) -> AccountID? {
        guard let scope, !scope.messageIDs.isEmpty else {
            let accounts = backend.accounts()
            return accounts.count == 1 ? accounts[0].id : nil
        }
        var found: AccountID?
        for id in scope.messageIDs.sorted().prefix(sampleLimit) {
            guard let account = backend.accountID(for: MessageID(id)) else { return nil }
            if let found, found != account { return nil }
            found = account
        }
        return found
    }
}
