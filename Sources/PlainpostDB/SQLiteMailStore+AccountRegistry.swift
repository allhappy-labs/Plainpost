import Foundation
import GRDB
import os
import PlainpostCore
import PlainpostProtocolTypes

/// The device's accounts are the core's registry (core-account-registry design §2.5, CR-6): every app-side read of
/// the accounts, their sign-in method and their sign-in state goes to the core's `Accounts` through the store's core
/// reader, in both apps (the iPhone's writer core, the Mac app's reader core). The app DB has no account table
/// (CR-10, migration v117): a query that needs the accounts inside an app-DB transaction reads the registry through
/// the connection's core reader (`registryAccounts(in:)`), and the rows other accounts leave behind are
/// `AccountJanitor`'s.
///
/// `Accounts` answers `loaded: false` while the core can't read its store (a reader before its writer made the
/// file, a reset, another schema): that is "unknown", never "no accounts", so `readAccounts()` throws
/// `AccountRegistryNotLoaded` and a caller keeps what it had (onboarding is never shown over mail for it).
///
/// Writes go through the core's registry calls (`AddAccount`, `UpdateAccount`, `DeleteAccount`: `AccountSetupService`
/// and the account settings); only a DEBUG seeding store writes `core_accounts` itself (`seedRegistryAccount`), as it
/// seeds every other table the core owns.
/// How a local device authenticates to an account's IMAP and SMTP servers.
public enum AccountAuthenticationMethod: String, Codable, Sendable {
    case password
    case googleOAuth = "google_oauth"
    case microsoftOAuth = "microsoft_oauth"
}

public enum AccountAuthenticationState: String, Codable, Sendable {
    case ready
    /// The provider refused the stored grant; the user must sign in again.
    case reauthorizationRequired = "reauthorization_required"
}

#if DEBUG
public extension SQLiteMailStore {
    /// Test and fixture seeding only (CR-6): the account's sign-in method and state are the core registry's
    /// (`accountAuthentication(accountID:)`), which production changes through `UpdateAccount` and the core's own
    /// `needsSignIn`. Writes the seeded account's registry row.
    func setAccountAuthentication(
        accountID: AccountID,
        method: AccountAuthenticationMethod,
        state: AccountAuthenticationState
    ) throws {
        try seedRegistryAuthentication(accountID: accountID, method: method, state: state)
        MailStoreChangeSignal.post(scope: .accounts)
    }
}
#endif


public struct AccountRegistryNotLoaded: Error, Equatable, Sendable, CustomStringConvertible {
    public init() {}
    public var description: String { "The mail core hasn't loaded its accounts yet." }
}

extension CoreReadClient {
    /// The core's account registry (`Accounts`): each account with its mail source, without the ones being deleted.
    public func registry() throws -> CoreAPIV1.AccountsResult {
        guard case .accountsResult(let result) = try call(.accounts(.init())) else { throw ReadError.unexpectedResult }
        return result
    }
}

extension Account {
    /// A registry row as the app's account. An account that came through the Sync Node and was never signed in here
    /// knows no server (`servers` absent): its hosts are empty, as the app DB's rows for it were.
    public init(registry row: CoreAPIV1.RegistryAccount) {
        self.init(
            id: AccountID(row.accountID),
            displayName: row.displayName,
            email: EmailAddress(row.email),
            username: row.username,
            sentMailbox: row.sentMailbox,
            imapHost: row.servers?.imap.host ?? "",
            imapPort: row.servers.map { UInt16(clamping: $0.imap.port) } ?? 993,
            smtpHost: row.servers?.smtp.host ?? "",
            smtpPort: row.servers?.smtp.port ?? 465
        )
    }
}

extension AccountAuthenticationMethod {
    /// The registry's sign-in kind.
    public init(_ kind: CoreAPIV1.AccountAuthKind) {
        switch kind {
        case .password: self = .password
        case .oauthGoogle: self = .googleOAuth
        case .oauthMicrosoft: self = .microsoftOAuth
        }
    }

    public var registryKind: CoreAPIV1.AccountAuthKind {
        switch self {
        case .password: .password
        case .googleOAuth: .oauthGoogle
        case .microsoftOAuth: .oauthMicrosoft
        }
    }
}

extension SQLiteMailStore {
    /// The core's registry rows, sorted by account ID. Throws `AccountRegistryNotLoaded` while the core hasn't
    /// loaded it, and the read's own error when there is no core reader.
    public func registryAccounts() throws -> [CoreAPIV1.RegistryAccount] {
        #if DEBUG
        // A test's unsplit store (`coreStore: .none`, a pre-split migration fixture) has no core and so no registry:
        // its accounts are its app-DB rows, as every store's were before CR-6. Release has no unsplit store.
        if coreStorePath == nil { return try unsplitTestStoreAccounts() }
        #endif
        let result = try coreReads().registry()
        guard result.loaded else { throw AccountRegistryNotLoaded() }
        return result.accounts.sorted { $0.accountID < $1.accountID }
    }

    /// The device's accounts, from the core's registry (CR-6).
    package func readAccounts() throws -> [Account] {
        try registryAccounts().map(Account.init(registry:))
    }

    /// One account's registry row; nil when the registry (loaded) doesn't have it.
    public func registryAccount(accountID: AccountID) throws -> CoreAPIV1.RegistryAccount? {
        try registryAccounts().first { $0.accountID == accountID.rawValue }
    }

    /// The registry read inside `database`'s transaction, through the connection's core reader
    /// (`coreReads(attachedTo:)`), sorted by account ID; throws `AccountRegistryNotLoaded` while the core hasn't loaded
    /// it. A database that still has the app-DB `accounts` table (a migration step before v117, or a DEBUG unsplit
    /// test store, which never runs v117) answers with its rows instead.
    package static func registryAccounts(in database: Database) throws -> [CoreAPIV1.RegistryAccount] {
        if try tableExists(database, schema: "main", "accounts") { return try appDBAccounts(database) }
        let result = try coreReads(attachedTo: database).registry()
        guard result.loaded else { throw AccountRegistryNotLoaded() }
        return result.accounts.sorted { $0.accountID < $1.accountID }
    }

    /// The IDs of `registryAccounts(in:)` (an app-DB `accounts` table's `id`s, whatever its other columns).
    package static func registryAccountIDs(in database: Database) throws -> Set<String> {
        if try tableExists(database, schema: "main", "accounts") {
            return Set(try String.fetchAll(database, sql: "SELECT id FROM main.accounts"))
        }
        return Set(try registryAccounts(in: database).map(\.accountID))
    }

    /// Whether the registry has the account (`registryAccounts(in:)`).
    package static func registryHasAccount(_ accountID: String, in database: Database) throws -> Bool {
        try registryAccounts(in: database).contains { $0.accountID == accountID }
    }

    /// An app-DB `accounts` table's rows (with `account_authentication` while it exists; an absent row is a ready
    /// password account), as registry rows.
    static func appDBAccounts(_ database: Database) throws -> [CoreAPIV1.RegistryAccount] {
        let hasAuthentication = try tableExists(database, schema: "main", "account_authentication")
        let rows = try Row.fetchAll(database, sql: """
            SELECT accounts.id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port,
                   \(hasAuthentication ? "authentication.method, authentication.state" : "NULL AS method, NULL AS state")
            FROM main.accounts
            \(hasAuthentication ? "LEFT JOIN main.account_authentication authentication ON authentication.account_id = accounts.id" : "")
            ORDER BY accounts.id
            """)
        return rows.map { row in
            let method = (row["method"] as String?).flatMap(AccountAuthenticationMethod.init(rawValue:)) ?? .password
            let state = (row["state"] as String?).flatMap(AccountAuthenticationState.init(rawValue:)) ?? .ready
            let imapHost: String = row["imap_host"]
            let imapPort: Int = row["imap_port"]
            let smtpHost: String = row["smtp_host"]
            let smtpPort: Int = row["smtp_port"]
            return CoreAPIV1.RegistryAccount(
                accountID: row["id"], scope: "personal", email: row["email"], displayName: row["display_name"],
                username: row["username"], authKind: method.registryKind,
                authState: state == .reauthorizationRequired ? .needsSignIn : .ok,
                servers: imapHost.isEmpty ? nil : .init(
                    imap: .init(host: imapHost, port: imapPort, security: appDBIMAPSecurity(host: imapHost, port: imapPort)),
                    smtp: .init(host: smtpHost, port: smtpPort, security: appDBSMTPSecurity(host: smtpHost, port: smtpPort))),
                sentMailbox: row["sent_mailbox"], origin: imapHost.isEmpty ? .node : .device,
                createdAt: 0, updatedAt: 0)
        }
    }

    private static func appDBIMAPSecurity(host: String, port: Int) -> CoreAPIV1.SocketSecurity {
        #if DEBUG
        return seedIMAPSecurity(host: host, port: port)
        #else
        return port == 143 ? .startTLS : .ssl
        #endif
    }

    private static func appDBSMTPSecurity(host: String, port: Int) -> CoreAPIV1.SubmitSecurity {
        #if DEBUG
        return seedSMTPSecurity(host: host, port: port)
        #else
        return port == 587 ? .startTLS : .implicitTLS
        #endif
    }

    /// The account's sign-in method and state, from the core's registry: `needsSignIn` (the provider refused the
    /// grant, which the core persists) is `reauthorizationRequired`, and so is an account whose saved sign-in
    /// "Start Over with Saved Sign-ins" set aside (`accountIDsSetAsideByStartOver`). An account the registry doesn't
    /// have is a password account in the ready state, as an absent `account_authentication` row was.
    public func accountAuthentication(
        accountID: AccountID
    ) throws -> (method: AccountAuthenticationMethod, state: AccountAuthenticationState) {
        guard let row = try registryAccount(accountID: accountID) else { return (.password, .ready) }
        let setAside = try accountIDsSetAsideByStartOver()
        let needsSignIn = row.authState == .needsSignIn || setAside.contains(row.accountID)
        return (AccountAuthenticationMethod(row.authKind), needsSignIn ? .reauthorizationRequired : .ready)
    }

    /// Accounts whose sign-in must be renewed, sorted by account ID.
    public func reauthorizationRequiredAccountIDs() throws -> [AccountID] {
        let setAside = try accountIDsSetAsideByStartOver()
        return try registryAccounts()
            .filter { $0.authState == .needsSignIn || setAside.contains($0.accountID) }
            .map { AccountID($0.accountID) }
    }

    /// The accounts whose vault records "Start Over with Saved Sign-ins" archived after the vault key was lost
    /// (`credential_ciphertexts_archive`, reason `key_missing`) and that have no record in the vault since: their
    /// sign-in is gone until Sign In Again stores a new one. This is the secret store's own fact (the vault is the
    /// host's, CR-6): the core reads a missing secret as a moment's `unavailable`, never as `needsSignIn`.
    func accountIDsSetAsideByStartOver() throws -> Set<String> {
        try databasePool.read { database in
            guard try database.tableExists("credential_ciphertexts_archive") else { return [] }
            let archived = try String.fetchAll(
                database, sql: "SELECT DISTINCT record_key FROM credential_ciphertexts_archive WHERE reason = 'key_missing'")
            guard !archived.isEmpty else { return [] }
            let live = try String.fetchAll(database, sql: "SELECT record_key FROM credential_ciphertexts")
            return Set(archived.compactMap(Self.vaultRecordAccountID))
                .subtracting(live.compactMap(Self.vaultRecordAccountID))
        }
    }

    /// The account of a vault record key `account:<account ID>:<kind>` (an account ID may hold a colon; a kind never
    /// does); nil for another record.
    static func vaultRecordAccountID(_ recordKey: String) -> String? {
        let prefix = "account:"
        guard recordKey.hasPrefix(prefix), let kindStart = recordKey.lastIndex(of: ":") else { return nil }
        let id = recordKey[recordKey.index(recordKey.startIndex, offsetBy: prefix.count)..<kindStart]
        return id.isEmpty ? nil : String(id)
    }

    static let registryLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "account-registry")
}

#if DEBUG
/// What seeding does with a registry row already there (test seeding decides in its write; it never reads the
/// core's table through the attach, phase 5 decision 7).
package enum RegistrySeedConflict: Sendable {
    /// The seeded row wins.
    case replace
    /// The servers and names are the seeded ones; the sign-in kind and state stay.
    case keepAuthentication
    /// The row there stays as it is (a test registered the account itself first).
    case keepRow
}

extension SQLiteMailStore {
    /// Test and DEBUG fixture seeding only (CR-6): writes the account's `core_accounts` row as `AddAccount` would,
    /// without checking a server or storing a secret. With a core writer installed (the iPhone's UI fixtures, the
    /// seeded Mac, writer-core tests) the writer registers it (`CoreMailStoreWriting.seedRegistryAccount`), so the
    /// core's account engine has it as it would after `AddAccount`; otherwise a seeding store writes the row through
    /// its read-write attach. Each server's protection is the apps' rule from host and port (`core/policy/transport`;
    /// the mail fixture's TLS on loopback with `MailFixtureTransport`). An account with no IMAP host is one the Sync
    /// Node brought (origin `node`), which only the attach writes.
    package func seedRegistryAccount(
        _ account: Account, authentication: AccountAuthenticationMethod = .password,
        state: AccountAuthenticationState = .ready, origin: CoreAPIV1.RegistryAccountOrigin? = nil,
        conflict: RegistrySeedConflict = .replace
    ) throws {
        if coreStorePath == nil {
            // An unsplit store keeps its accounts in the app DB (`unsplitTestStoreAccounts`).
            try databasePool.write { database in
                try Self.seedUnsplitAccount(
                    account, authentication: authentication, state: state,
                    keepAuthentication: conflict == .keepAuthentication, database: database)
            }
            return
        }
        if let coreMailWriter, origin != .node, !account.imapHost.isEmpty, state == .ready || !seedsCoreTables {
            try coreMailWriter.seedRegistryAccount(account, authentication: authentication, state: state)
            return
        }
        try requireSwiftCoreTableWrites()
        try databasePool.write { database in
            try Self.seedRegistryAccount(
                account, authentication: authentication, state: state, origin: origin, conflict: conflict,
                database: database)
        }
    }

    /// Test seeding (CR-10: the app DB has no `accounts` table to insert into): a ready password registry row per
    /// `(id, displayName, email)`, with placeholder servers (`imap`, `smtp`), as tests wrote app-DB accounts. Call it
    /// outside any `databasePool` write (it writes through the writer core or the store's seeding attach).
    package func seedTestAccounts(_ accounts: [(id: String, displayName: String, email: String)]) throws {
        for account in accounts {
            try seedRegistryAccount(Account(
                id: AccountID(account.id), displayName: account.displayName, email: EmailAddress(account.email),
                imapHost: "imap", smtpHost: "smtp"))
        }
        MailStoreChangeSignal.post(scope: .accounts)
    }

    /// One `seedTestAccounts` row.
    package func seedTestAccount(_ id: String, displayName: String = "Account", email: String) throws {
        try seedTestAccounts([(id, displayName, email)])
    }

    /// An unsplit test store's accounts: its app-DB `accounts` rows (`appDBAccounts`).
    func unsplitTestStoreAccounts() throws -> [CoreAPIV1.RegistryAccount] {
        try databasePool.read(Self.appDBAccounts)
    }

    static func seedUnsplitAccount(
        _ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState,
        keepAuthentication: Bool = false, database: Database
    ) throws {
        try upsertSetupAccount(account, authentication: nil, database: database)
        guard !keepAuthentication, try database.tableExists("account_authentication") else { return }
        if authentication == .password, state == .ready {
            try database.execute(sql: "DELETE FROM account_authentication WHERE account_id = ?", arguments: [account.id.rawValue])
        } else {
            try database.execute(
                sql: """
                    INSERT INTO account_authentication (account_id, method, state, updated_at) VALUES (?, ?, ?, ?)
                    ON CONFLICT(account_id) DO UPDATE SET method = excluded.method, state = excluded.state,
                        updated_at = excluded.updated_at
                    """,
                arguments: [account.id.rawValue, authentication.rawValue, state.rawValue, Date().timeIntervalSince1970])
        }
    }

    /// Changes a seeded account's sign-in method or state (test seeding only).
    package func seedRegistryAuthentication(
        accountID: AccountID, method: AccountAuthenticationMethod, state: AccountAuthenticationState
    ) throws {
        guard let row = try registryAccount(accountID: accountID) else {
            throw PlainpostError.notFound("Account not found.")
        }
        try seedRegistryAccount(Account(registry: row), authentication: method, state: state)
    }

    /// Whether `database` has the core's file attached with its registry table (a split store; an unsplit one has
    /// neither).
    package static func coreRegistryAttached(_ database: Database) throws -> Bool {
        let schemas = try String.fetchAll(database, sql: "SELECT name FROM pragma_database_list")
        guard schemas.contains(coreSchemaName) else { return false }
        return try tableExists(database, schema: coreSchemaName, "core_accounts")
    }

    package static func seedRegistryAccount(
        _ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState,
        origin: CoreAPIV1.RegistryAccountOrigin? = nil, conflict: RegistrySeedConflict = .replace,
        database: Database
    ) throws {
        let now = Date().timeIntervalSince1970
        let onConflict = switch conflict {
        case .replace: """
            ON CONFLICT(account_id) DO UPDATE SET
                email = excluded.email, display_name = excluded.display_name, username = excluded.username,
                auth_kind = excluded.auth_kind, auth_state = excluded.auth_state,
                imap_host = excluded.imap_host, imap_port = excluded.imap_port,
                imap_security = excluded.imap_security, smtp_host = excluded.smtp_host,
                smtp_port = excluded.smtp_port, smtp_security = excluded.smtp_security,
                sent_mailbox = excluded.sent_mailbox, origin = excluded.origin, updated_at = excluded.updated_at
            """
        case .keepAuthentication: """
            ON CONFLICT(account_id) DO UPDATE SET
                email = excluded.email, display_name = excluded.display_name, username = excluded.username,
                imap_host = excluded.imap_host, imap_port = excluded.imap_port,
                imap_security = excluded.imap_security, smtp_host = excluded.smtp_host,
                smtp_port = excluded.smtp_port, smtp_security = excluded.smtp_security,
                sent_mailbox = excluded.sent_mailbox, origin = excluded.origin, updated_at = excluded.updated_at
            """
        case .keepRow: "ON CONFLICT(account_id) DO NOTHING"
        }
        let origin = (origin ?? (account.imapHost.isEmpty ? .node : .device)).rawValue
        let imapPort = account.imapPort == 0 ? 993 : Int(account.imapPort)
        let smtpPort = (1...65535).contains(account.smtpPort) ? account.smtpPort : 465
        try database.execute(
            sql: """
                INSERT INTO \(coreSchemaName).core_accounts (
                    account_id, scope, email, display_name, username, auth_kind, auth_state,
                    imap_host, imap_port, imap_security, smtp_host, smtp_port, smtp_security,
                    sent_mailbox, origin, created_at, updated_at
                ) VALUES (?, 'personal', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                \(onConflict)
                """,
            arguments: [
                account.id.rawValue, account.email.rawValue, account.displayName,
                account.username.isEmpty ? account.email.rawValue : account.username,
                authentication.registryKind.rawValue, state == .reauthorizationRequired ? "needsSignIn" : "ok",
                account.imapHost, imapPort, seedIMAPSecurity(host: account.imapHost, port: imapPort).rawValue,
                account.smtpHost, smtpPort, seedSMTPSecurity(host: account.smtpHost, port: smtpPort).rawValue,
                account.sentMailbox == "Sent" ? nil : account.sentMailbox, origin, now, now,
            ]
        )
    }

    /// The apps' rule (`core/policy/transport`): a loopback host is plaintext on this machine; IMAP 143 STARTTLS,
    /// else TLS.
    package static func seedIMAPSecurity(host: String, port: Int) -> CoreAPIV1.SocketSecurity {
        if MailFixtureTransport.tlsOnLoopback { return .ssl }
        return MailTransportSecurityPolicy.isLoopback(host) ? .onThisMac : (port == 143 ? .startTLS : .ssl)
    }

    /// SMTP 587 STARTTLS, else TLS; a loopback host plaintext on this machine.
    package static func seedSMTPSecurity(host: String, port: Int) -> CoreAPIV1.SubmitSecurity {
        if MailFixtureTransport.tlsOnLoopback { return MailFixtureTransport.smtpStartTLS ? .startTLS : .implicitTLS }
        return switch ProviderSMTPSecurity.forEndpoint(host: host, port: port) {
        case .onThisMac: .onThisMac
        case .startTLS: .startTLS
        case .implicitTLS, nil: .implicitTLS
        }
    }
}
#endif
