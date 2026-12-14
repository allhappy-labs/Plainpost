import PlainpostCore

/// Which accounts the mail shows: every account, or one. A Mac window keeps it in
/// `@SceneStorage(storageKey)` as its raw value, the iPhone in `@AppStorage(storageKey)`.
enum MailAccountScope: Hashable, Sendable, RawRepresentable {
    case all
    case account(AccountID)

    static let storageKey = "Mail.accountScope"
    private static let accountPrefix = "account:"

    /// "all", or "account:" and the account's ID.
    init?(rawValue: String) {
        if rawValue == "all" {
            self = .all
        } else if rawValue.hasPrefix(Self.accountPrefix), rawValue.count > Self.accountPrefix.count {
            self = .account(AccountID(String(rawValue.dropFirst(Self.accountPrefix.count))))
        } else {
            return nil
        }
    }

    var rawValue: String {
        switch self {
        case .all: "all"
        case .account(let id): Self.accountPrefix + id.rawValue
        }
    }

    /// The scope's account; nil for All accounts.
    var accountID: AccountID? {
        if case .account(let id) = self { return id }
        return nil
    }

    /// The stored scope, while its account is still one of `accounts`; else All accounts.
    static func resolve(rawValue: String?, accounts: [AccountID]) -> MailAccountScope {
        guard let rawValue, let scope = MailAccountScope(rawValue: rawValue) else { return .all }
        if let id = scope.accountID, !accounts.contains(id) { return .all }
        return scope
    }

    /// The account a new message sends from by default while `folder` (one account's folder, if one is open) is
    /// shown under this scope: the folder's account, else the scope's; nil for every account's mail. Both shells
    /// report it (`MailSession.reportComposeContext`).
    func composeContextAccount(folder: MailFolderRef?) -> AccountID? {
        folder?.accountID ?? accountID
    }

    /// The scope a ⌃ shortcut picks: ⌃0 All accounts, ⌃1 to ⌃9 the accounts in drawer order.
    /// Nil past the last account, so the shortcut does nothing.
    static func forShortcut(_ index: Int, accounts: [AccountID]) -> MailAccountScope? {
        if index == 0 { return .all }
        guard accounts.indices.contains(index - 1) else { return nil }
        return .account(accounts[index - 1])
    }
}
