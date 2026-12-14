#if DEBUG
import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostSecrets

/// Tests only (core-account-registry CR-6): the core's registry calls on a seeding store, for setup and settings tests
/// that run without a writer core. `AddAccount` runs `check` (the stand-in for the core's IMAP and SMTP login), puts
/// the credentials into `credentials` and seeds the registry row, its Direct source and INBOX as the core's
/// transaction would; `UpdateAccount` checks new credentials the same way and seeds the change. Install it for a
/// store's core file (`install(on:)`): `SQLiteMailStore.accountRegistry` then reaches it.
public final class SeedingAccountRegistry: AccountRegistryWriting, @unchecked Sendable {
    /// The check of a login: the servers, the username and the credentials. Throw to refuse it.
    public typealias Check = @Sendable (CoreAPIV1.AccountProfileServers, String, CoreAPIV1.AccountCredentials) async throws -> Void

    private let store: SQLiteMailStore
    private let credentials: any CredentialVault
    private let check: Check
    private let lock = NSLock()
    private var recorded: [String] = []

    public init(store: SQLiteMailStore, credentials: any CredentialVault, check: @escaping Check = { _, _, _ in }) {
        self.store = store
        self.credentials = credentials
        self.check = check
    }

    /// Makes one and installs it for `store`'s core file; `uninstall()` removes it.
    @discardableResult
    public static func install(
        on store: SQLiteMailStore, credentials: any CredentialVault, check: @escaping Check = { _, _, _ in }
    ) -> SeedingAccountRegistry {
        let registry = SeedingAccountRegistry(store: store, credentials: credentials, check: check)
        if let path = store.coreStorePath { AccountRegistryStandIns.install(registry, forCoreFile: path) }
        return registry
    }

    public func uninstall() {
        if let path = store.coreStorePath { AccountRegistryStandIns.install(nil, forCoreFile: path) }
    }

    /// The calls made, in order: `add <accountID>`, `update <accountID>`, `delete <accountID>`.
    public var calls: [String] { lock.withLock { recorded } }

    private func record(_ call: String) { lock.withLock { recorded.append(call) } }

    public func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded {
        let profile = request.profile
        let id = AccountID.stableAccountID(
            email: EmailAddress(profile.email), scope: profile.scope.flatMap(MailAccountIDScope.init(rawValue:)) ?? .personal)
        record("add \(id.rawValue)")
        if try store.registryAccount(accountID: id) != nil {
            return .init(accountID: id.rawValue, outcome: .alreadyOnDevice)
        }
        try await check(profile.servers, profile.username, request.credentials)
        try await store(request.credentials, for: id)
        let account = Account(
            id: id, displayName: profile.displayName ?? "", email: EmailAddress(profile.email), username: profile.username,
            sentMailbox: profile.sentMailbox, imapHost: profile.servers.imap.host, imapPort: UInt16(profile.servers.imap.port),
            smtpHost: profile.servers.smtp.host, smtpPort: profile.servers.smtp.port)
        let method = Self.method(of: request.credentials)
        let inbox = Mailbox(id: MailboxID("mbx_\(id.rawValue)_inbox"), accountID: id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox")
        let source = try AccountMailSource(accountID: id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                                           providerIdentity: nil, generation: 1)
        if method == .password {
            try store.cacheAccountSetup(account: account, inbox: inbox, source: source)
        } else {
            try store.cacheOAuthAccountSetup(account: account, inbox: inbox, source: source, authentication: method)
        }
        return .init(accountID: id.rawValue, outcome: .added)
    }

    public func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws {
        let id = AccountID(request.accountID)
        record("update \(id.rawValue)")
        guard let row = try store.registryAccount(accountID: id) else {
            throw PlainpostError.notFound("Account not found.")
        }
        let current = Account(registry: row)
        // As the core: an account that came through the Sync Node (no servers here) signs in with servers and
        // credentials together.
        if row.servers == nil, (request.servers == nil) != (request.credentials == nil) {
            throw PlainpostError.validationFailed(
                "UpdateAccount: an account that came through the Sync Node is signed in here with servers and credentials together")
        }
        let servers = request.servers ?? .init(
            imap: .init(host: current.imapHost, port: Int(current.imapPort)),
            smtp: .init(host: current.smtpHost, port: current.smtpPort))
        if let credentials = request.credentials {
            try await check(servers, current.username, credentials)
            try await store(credentials, for: id)
        } else if request.servers != nil {
            // New servers are checked with the stored credentials, as the core does.
            let imap = try await self.credentials.load(MailCredentialKeys.imapPassword(id)).map { String(decoding: $0, as: UTF8.self) }
            try await check(servers, current.username, .password(.init(imapPassword: imap ?? "")))
        }
        let sent: String? = request.sentMailbox.flatMap { $0.isEmpty ? nil : $0 } ?? current.sentMailbox
        let updated = Account(
            id: id, displayName: request.displayName ?? current.displayName, email: current.email, username: current.username,
            sentMailbox: sent, imapHost: servers.imap.host, imapPort: UInt16(servers.imap.port),
            smtpHost: servers.smtp.host, smtpPort: servers.smtp.port)
        try store.cacheAccounts([updated])
        if let credentials = request.credentials {
            try store.setAccountAuthentication(accountID: id, method: Self.method(of: credentials), state: .ready)
        }
    }

    public func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        record("delete \(accountID.rawValue)")
        throw PlainpostError.validationFailed("A seeding store deletes an account itself (SQLiteMailStore.deleteAccountData).")
    }

    private static func method(of credentials: CoreAPIV1.AccountCredentials) -> AccountAuthenticationMethod {
        switch credentials {
        case .password: .password
        case .microsoftOAuth: .microsoftOAuth
        }
    }

    private func store(_ given: CoreAPIV1.AccountCredentials, for id: AccountID) async throws {
        switch given {
        case .password(let password):
            try await credentials.store(Data(password.imapPassword.utf8), for: MailCredentialKeys.imapPassword(id))
            try await credentials.store(Data((password.smtpPassword ?? password.imapPassword).utf8), for: MailCredentialKeys.smtpPassword(id))
        case .microsoftOAuth(let grant):
            try await credentials.store(Data(grant.refreshToken.utf8), for: MailCredentialKeys.microsoftRefreshToken(id))
        }
    }
}
#endif
