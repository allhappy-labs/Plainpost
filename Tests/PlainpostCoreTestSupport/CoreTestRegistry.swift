#if DEBUG
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostProtocolTypes

/// Tests that run real mail against a fixture server register its account with the writer core as `AddAccount`
/// would leave it (core-account-registry CR-6: the apps no longer register accounts; the core keeps its registry),
/// with the fixture's own server protection, checking nothing. `RegisterAccount` stays a core request for this.
public enum CoreTestRegistry {
    public static func register(
        _ account: Account, on core: PlainpostCore,
        imap: CoreAPIV1.SocketSecurity, smtp: CoreAPIV1.SubmitSecurity,
        authKind: CoreAPIV1.AccountAuthKind = .password, oauthClient: CoreAPIV1.OAuthClient? = nil
    ) throws {
        let id = account.id
        let refs: CoreAPIV1.AccountSecretRefs = switch authKind {
        case .password: .init(imapPassword: PlainpostCore.secretRef(id, .imapPassword), smtpPassword: PlainpostCore.secretRef(id, .smtpPassword))
        case .oauthGoogle: .init(refreshToken: PlainpostCore.secretRef(id, .googleRefreshToken))
        case .oauthMicrosoft: .init(refreshToken: PlainpostCore.secretRef(id, .microsoftRefreshToken))
        }
        try core.registerAccount(.init(
            accountID: id.rawValue, email: account.email.rawValue,
            username: account.username.isEmpty ? account.email.rawValue : account.username,
            servers: .init(imap: .init(host: account.imapHost, port: Int(account.imapPort), security: imap),
                           smtp: .init(host: account.smtpHost, port: account.smtpPort, security: smtp)),
            authKind: authKind, secretRefs: refs, oauthClient: oauthClient))
    }
}
#endif
