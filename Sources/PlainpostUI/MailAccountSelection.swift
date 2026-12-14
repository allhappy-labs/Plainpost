import Foundation
import PlainpostCore

/// Which account a device-wide mail shell names as its selected one (the account the Sync Node
/// move takes, the one just set up), decided again whenever the device's accounts change: an
/// account removed in the session must not stay selected, or the shell routes to an account
/// that is gone (#103). Both apps' shells and the Rules & Labels choices follow it.
public enum MailAccountSelection {
    /// The held choice while that account is still on the device, else the saved one, else the
    /// first Direct account by ID, else the first account. Nil with no accounts: the empty state.
    public static func resolve(
        held: AccountID?, saved: AccountID?, accounts: [AccountID], isDirect: (AccountID) -> Bool
    ) -> AccountID? {
        let present = Set(accounts)
        if let held, present.contains(held) { return held }
        if let saved, present.contains(saved) { return saved }
        let ordered = accounts.sorted { $0.rawValue < $1.rawValue }
        return ordered.first(where: isDirect) ?? ordered.first
    }

    /// A held choice after the accounts changed: kept while its account is still there.
    public static func keeping(_ held: AccountID?, in accounts: [AccountID]) -> AccountID? {
        guard let held, accounts.contains(held) else { return nil }
        return held
    }

    /// An account picker's choice after the accounts changed: All Accounts once its account
    /// is gone.
    public static func keeping(
        _ selection: AccountManagementSelection, in accounts: [Account]
    ) -> AccountManagementSelection {
        guard case .account(let id) = selection, !accounts.contains(where: { $0.id == id }) else { return selection }
        return .allAccounts
    }
}

/// What a list that names accounts (an account picker, a rule's note) calls each one: its name,
/// or its address when it has none. Accounts that share a name show their addresses too,
/// "Reader (reader@example.test)", so two of them never read as the same account (#104).
public enum AccountListNames {
    public static func names(_ accounts: [Account]) -> [AccountID: String] {
        let bases = accounts.map { (account: $0, base: base($0)) }
        var counts: [String: Int] = [:]
        for entry in bases { counts[entry.base.lowercased(), default: 0] += 1 }
        var names: [AccountID: String] = [:]
        for entry in bases {
            let email = entry.account.email.rawValue
            let shared = (counts[entry.base.lowercased()] ?? 0) > 1
            names[entry.account.id] = shared && entry.base.caseInsensitiveCompare(email) != .orderedSame
                ? "\(entry.base) (\(email))" : entry.base
        }
        return names
    }

    /// One account's name in `accounts`; nil when it isn't one of them.
    public static func name(for accountID: AccountID, in accounts: [Account]) -> String? {
        names(accounts)[accountID]
    }

    private static func base(_ account: Account) -> String {
        let name = account.displayName.trimmingCharacters(in: .whitespacesAndNewlines)
        return name.isEmpty ? account.email.rawValue : name
    }
}
