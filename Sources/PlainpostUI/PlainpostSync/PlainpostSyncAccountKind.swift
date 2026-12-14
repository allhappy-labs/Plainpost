import PlainpostDB

/// What an account needs to join Plainpost Sync: a Gmail account takes a Google app password,
/// an Outlook account signs in to Microsoft, and any other account moves with its saved password.
public enum PlainpostSyncAccountKind: String, Equatable, Sendable {
    case gmail, outlook, password

    public static func classify(imapHost: String, method: AccountAuthenticationMethod) -> PlainpostSyncAccountKind {
        switch method {
        case .microsoftOAuth: return .outlook
        case .googleOAuth: return .gmail
        case .password:
            return ["imap.gmail.com", "imap.googlemail.com"].contains(imapHost.lowercased()) ? .gmail : .password
        }
    }
}
