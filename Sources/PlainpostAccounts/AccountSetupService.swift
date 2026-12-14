import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostSecrets

public struct AccountSetupRequest: Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public let displayName: String
    public let email: EmailAddress
    public let imapHost: String
    public let imapPort: UInt16
    public let smtpHost: String
    public let smtpPort: Int
    public let username: String
    public let sentMailbox: String
    public let imapPassword: String
    public let smtpPassword: String

    public init(
        displayName: String,
        email: EmailAddress,
        imapHost: String,
        imapPort: UInt16,
        smtpHost: String,
        smtpPort: Int,
        username: String? = nil,
        sentMailbox: String? = nil,
        imapPassword: String,
        smtpPassword: String
    ) {
        let trimmedUsername = username?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let trimmedSentMailbox = sentMailbox?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        self.displayName = displayName
        self.email = email
        self.imapHost = imapHost
        self.imapPort = imapPort
        self.smtpHost = smtpHost
        self.smtpPort = smtpPort
        self.username = trimmedUsername.isEmpty ? email.rawValue : trimmedUsername
        self.sentMailbox = trimmedSentMailbox.isEmpty ? "Sent" : trimmedSentMailbox
        self.imapPassword = imapPassword
        self.smtpPassword = smtpPassword
    }

    public var description: String {
        "AccountSetupRequest(email: \(email.rawValue), credentials: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(
            self,
            children: [
                "displayName": displayName,
                "email": email.rawValue,
                "imapHost": imapHost,
                "imapPort": imapPort,
                "smtpHost": smtpHost,
                "smtpPort": smtpPort,
                "username": username,
                "sentMailbox": sentMailbox,
                "credentials": "<redacted>",
            ],
            displayStyle: .struct
        )
    }
}

public struct AccountSetupResult: Equatable, Sendable {
    public let account: Account
    public let imapVerified: Bool
    public let smtpVerified: Bool
    public let syncedMessageCount: Int

    public init(
        account: Account,
        imapVerified: Bool,
        smtpVerified: Bool,
        syncedMessageCount: Int = 0
    ) {
        self.account = account
        self.imapVerified = imapVerified
        self.smtpVerified = smtpVerified
        self.syncedMessageCount = syncedMessageCount
    }
}

public struct AccountConnectionTestResult: Equatable, Sendable {
    public let imapVerified: Bool
    public let smtpVerified: Bool

    public init(imapVerified: Bool, smtpVerified: Bool) {
        self.imapVerified = imapVerified
        self.smtpVerified = smtpVerified
    }
}

public enum AccountSetupProgress: Equatable, Sendable {
    case verifyingIMAP
    case verifyingSMTP
    case syncingInbox(IMAPSyncProgress)
}

public enum AccountInboxSyncReason: Equatable, Sendable {
    case accountSetup
    case manual
    case background
}

public protocol AccountInboxSyncOrchestrating: Sendable {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult
}

public typealias AccountSetupSMTPClientFactory = @Sendable (String, Int) -> SMTPClientProtocol
/// Account setup's IMAP check through the mail core (`VerifyIMAP`, P4-f1): logs in to (host, port)
/// as username, lists the mailboxes and answers INBOX's highest UID. Setup opens no Swift IMAP
/// connection; the verification message it sends is deleted on the server by the core's first
/// sync (decision 9), not by setup.
public typealias AccountSetupIMAPVerifier = @Sendable (_ host: String, _ port: UInt16, _ username: String, _ authentication: MailAuthentication) async throws -> Int?
public final class AccountSetupService: @unchecked Sendable {
    private let store: SQLiteMailStore
    private let credentials: any CredentialVault
    private let inboxSyncOrchestrator: (any AccountInboxSyncOrchestrating)?
    private let imapVerifier: AccountSetupIMAPVerifier?
    private let smtpClientFactory: AccountSetupSMTPClientFactory
    let googleOAuthTokens: GoogleOAuthTokenClient?
    let microsoftOAuth: MicrosoftMailOAuthProvider?
    private let publishDirectMailSource: Bool

    /// The accounts are the core's registry (core-account-registry CR-6): adding one is `AddAccount`, which checks
    /// the servers, puts the credentials into the vault once and writes the registry row (setup waits for its
    /// `AccountsChanged`); Sign In Again and the settings are `UpdateAccount`; deletion is `DeleteAccount` inside
    /// the store's deletion. They go to the store's core writer (`coreMailWriter`: the iPhone's own core, the Mac
    /// service's); without one (no core: "Mail can't start") setup refuses before any change. The connection test
    /// is still `imapVerifier` (`VerifyIMAP`) and an SMTP self-send, and the first sync `inboxSyncOrchestrator`.
    /// Gmail mail signs in with an app password (#50): there is no Google mail sign-in.
    public init(
        store: SQLiteMailStore,
        credentials: any CredentialVault,
        inboxSyncOrchestrator: (any AccountInboxSyncOrchestrating)? = nil,
        smtpClientFactory: @escaping AccountSetupSMTPClientFactory = {
            MailTransportClientFactory.smtpClient(host: $0, port: $1)
        },
        googleOAuthTokens: GoogleOAuthTokenClient? = nil,
        microsoftOAuth: MicrosoftMailOAuthProvider? = nil,
        publishDirectMailSource: Bool = false,
        imapVerifier: AccountSetupIMAPVerifier? = nil
    ) {
        self.imapVerifier = imapVerifier
        self.store = store
        self.credentials = credentials
        self.inboxSyncOrchestrator = inboxSyncOrchestrator
        self.smtpClientFactory = smtpClientFactory
        self.googleOAuthTokens = googleOAuthTokens
        self.microsoftOAuth = microsoftOAuth
        self.publishDirectMailSource = publishDirectMailSource
    }

    public func addAccount(_ request: AccountSetupRequest) async throws -> AccountSetupResult {
        try await addAccount(request, progress: { _ in })
    }

    public func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        let registry = try registryWriter()
        let accountID = AccountID.stableAccountID(email: request.email, scope: .personal)
        if publishDirectMailSource, try store.registryAccount(accountID: accountID) != nil {
            throw Self.alreadyConnected
        }
        await progress(.verifyingIMAP)
        // IMAP first (`VerifyIMAP`), so a refusal names its server: `AddAccount` checks IMAP and then an SMTP login
        // again before it stores anything, and its refusal doesn't say which server refused (CR-6).
        let imapChecked = imapVerifier != nil
        if imapChecked { _ = try await verifyIMAP(request) }
        await progress(.verifyingSMTP)
        let credentials = CoreAPIV1.AccountCredentials.password(.init(
            imapPassword: request.imapPassword, smtpPassword: request.smtpPassword))
        let servers = Self.profileServers(
            imapHost: request.imapHost, imapPort: request.imapPort, smtpHost: request.smtpHost, smtpPort: request.smtpPort)
        let added: CoreAPIV1.AccountAdded
        do {
            added = try await registry.addAccount(.init(profile: .init(
                email: request.email.rawValue, displayName: request.displayName, username: request.username,
                servers: servers, sentMailbox: request.sentMailbox == "Sent" ? nil : request.sentMailbox
            ), credentials: credentials))
            if added.outcome == .alreadyOnDevice {
                // The Mac's replacement path: the same account with new servers and passwords.
                guard !publishDirectMailSource else { throw Self.alreadyConnected }
                try await registry.updateAccount(.init(
                    accountID: added.accountID, displayName: request.displayName, sentMailbox: request.sentMailbox,
                    servers: servers, credentials: credentials))
            }
        } catch {
            throw Self.registryError(error, imapChecked: imapChecked)
        }
        // The views read the accounts from the registry again (an engine reading the core's events posts it too).
        MailStoreChangeSignal.post(scope: .accounts)
        let account = try registeredAccount(AccountID(added.accountID))
        // Default new accounts to a 1-month (30-day) time-based window so sync matches Settings ("1 month").
        if added.outcome == .added {
            try? store.saveDefaultSyncKeepDays(accountID: account.id)
        }

        let syncResult: IMAPSyncResult
        do {
            syncResult = try await syncInbox(for: account, reason: .accountSetup) { syncProgress in
                await progress(.syncingInbox(syncProgress))
            }
        } catch {
            if publishDirectMailSource, added.outcome == .added {
                // A new iOS account is not connected until its first inbox pass succeeds: it goes again, with its
                // secrets and what the first pass cached.
                try await store.deleteAccountData(accountID: account.id, credentials: self.credentials)
            }
            throw error
        }

        return AccountSetupResult(
            account: account,
            imapVerified: true,
            smtpVerified: true,
            syncedMessageCount: syncResult.syncedMessageCount
        )
    }

    public func testAccount(_ request: AccountSetupRequest) async throws
        -> AccountConnectionTestResult
    {
        _ = try await verifyIMAP(request)
        try await verifySMTP(request, message: AccountVerificationMessage(accountEmail: request.email))
        return AccountConnectionTestResult(imapVerified: true, smtpVerified: true)
    }

    /// New passwords for a password account (Sign In Again, the settings' passwords): `UpdateAccount`, which checks
    /// them first, stores them once and clears the account's `needsSignIn`.
    public func replaceCredentials(accountID: AccountID, imapPassword: String, smtpPassword: String)
        async throws
    {
        try await Self.replaceCredentials(
            accountID: accountID, imapPassword: imapPassword, smtpPassword: smtpPassword, store: store)
    }

    /// `replaceCredentials` on any store with a core writer: the iPhone's own core, the Mac service's (shared, both
    /// apps).
    ///
    /// `serversIfUnknown`: the provider whose fixed servers an account this device knows only through its Sync Node
    /// (no servers here) signs in with. The core takes an account's first servers only together with its
    /// credentials, as one `UpdateAccount`; the TLS mode follows from host and port (`transport-security.json`).
    /// Without it, such an account is refused, as before.
    public static func replaceCredentials(
        accountID: AccountID, imapPassword: String, smtpPassword: String, store: SQLiteMailStore,
        serversIfUnknown: MailProviderProfile? = nil
    ) async throws {
        let registry = try registryWriter(store)
        guard let account = store.accounts.first(where: { $0.id == accountID }) else {
            throw PlainpostError.notFound("Account not found.")
        }
        var servers: CoreAPIV1.AccountProfileServers?
        if account.imapHost.isEmpty, let profile = serversIfUnknown {
            servers = Self.profileServers(
                imapHost: profile.imapHost, imapPort: profile.imapPort,
                smtpHost: profile.smtpHost, smtpPort: profile.smtpPort)
        }
        // The provider the account signs in at: its own servers', or the ones it gets now.
        func isProvider(_ profile: MailProviderProfile) -> Bool {
            servers != nil ? serversIfUnknown == profile : profile.matches(account)
        }
        // A Google-signed-in account from before the cutover moves to an app password here (#50).
        guard try store.accountAuthentication(accountID: accountID).method != .microsoftOAuth else {
            throw PlainpostError.validationFailed(
                "This account signs in with Microsoft. Use Sign in again instead of a password."
            )
        }
        let replacement: (imap: String, smtp: String)
        if isProvider(.gmail) {
            let imap = MailProviderProfile.gmail.normalizedAppPassword(imapPassword)
            let smtp = MailProviderProfile.gmail.normalizedAppPassword(smtpPassword)
            guard imap.count == 16, smtp.count == 16, imap == smtp else {
                throw PlainpostError.validationFailed(
                    "Enter the same 16-character Google App Password for incoming and outgoing mail."
                )
            }
            replacement = (imap, imap)
        } else if isProvider(.icloud) {
            let imap = MailProviderProfile.icloud.normalizedAppPassword(imapPassword)
            let smtp = MailProviderProfile.icloud.normalizedAppPassword(smtpPassword)
            guard !imap.isEmpty, imap == smtp else {
                throw PlainpostError.validationFailed(
                    "Enter the same Apple app-specific password for incoming and outgoing mail."
                )
            }
            replacement = (imap, imap)
        } else {
            replacement = (imapPassword, smtpPassword)
        }
        do {
            try await registry.updateAccount(.init(
                accountID: accountID.rawValue, servers: servers,
                credentials: .password(.init(imapPassword: replacement.imap, smtpPassword: replacement.smtp))))
        } catch {
            throw Self.registryError(error)
        }
        MailStoreChangeSignal.post(scope: .accounts)
    }

    /// The account settings' edits (display name, Sent folder, servers): `UpdateAccount`. New servers are checked
    /// with the stored credentials first. Answers the account as the registry has it now.
    @discardableResult
    public func updateAccountSettings(_ account: Account) async throws -> Account {
        try await Self.updateAccountSettings(account, store: store)
    }

    /// `updateAccountSettings` on any store with a core writer: the iPhone's own core, the Mac app's writer over XPC
    /// to the service (`UpdateAccount` is an `app` submit), so both apps' settings save the same way.
    @discardableResult
    public static func updateAccountSettings(_ account: Account, store: SQLiteMailStore) async throws -> Account {
        let registry = try registryWriter(store)
        guard let current = try store.registryAccount(accountID: account.id) else {
            throw PlainpostError.notFound("Account not found.")
        }
        let stored = Account(registry: current)
        let serversChanged = stored.imapHost != account.imapHost || stored.imapPort != account.imapPort
            || stored.smtpHost != account.smtpHost || stored.smtpPort != account.smtpPort
            || stored.username != account.username
        guard serversChanged || stored.displayName != account.displayName || stored.sentMailbox != account.sentMailbox
        else { return stored }
        if serversChanged, stored.username != account.username {
            throw PlainpostError.validationFailed("To change the user name, sign in again with its password.")
        }
        do {
            try await registry.updateAccount(.init(
                accountID: account.id.rawValue,
                displayName: stored.displayName != account.displayName ? account.displayName : nil,
                sentMailbox: stored.sentMailbox != account.sentMailbox ? account.sentMailbox : nil,
                servers: serversChanged ? Self.profileServers(
                    imapHost: account.imapHost, imapPort: account.imapPort,
                    smtpHost: account.smtpHost, smtpPort: account.smtpPort) : nil))
        } catch {
            throw Self.registryError(error)
        }
        MailStoreChangeSignal.post(scope: .accounts)
        guard let row = try store.registryAccount(accountID: account.id) else {
            throw PlainpostError.notFound("Account not found.")
        }
        return Account(registry: row)
    }

    public func deleteAccount(accountID: AccountID) async throws {
        // Outdate in-flight refreshes first so none of them caches an access
        // token for the account. A refresh that already reached Google may
        // still persist its rotated refresh token after this and before the
        // deletion runs; that write is harmless because the deletion removes
        // the refresh-token record unconditionally. Forget again afterwards to
        // drop any token cached meanwhile.
        do {
            try await store.deleteAccountData(
                accountID: accountID,
                credentials: credentials
            )
        } catch {
            throw error
        }
    }

    public func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void = { _ in }
    ) async throws -> IMAPSyncResult {
        try await syncInbox(for: account, reason: .manual, progress: progress)
    }

    private func syncInbox(
        for account: Account,
        reason: AccountInboxSyncReason,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        if publishDirectMailSource {
            try store.requireDirectSyncSource(accountID: account.id)
        } else if try skipsDirectSync(account) {
            return IMAPSyncResult(syncedMessageCount: 0)
        }
        guard let inboxSyncOrchestrator else { throw Self.mailEngineUnavailable }
        await progress(.connecting)
        let result = try await inboxSyncOrchestrator.syncInbox(for: account, reason: reason)
        await progress(.downloading(
            completed: result.syncedMessageCount,
            total: result.syncedMessageCount
        ))
        return result
    }

    /// Re-adding (or re-verifying) an account the Sync Node already handles
    /// must not start a direct initial sync: its mail comes from the Node
    /// mirror. A source read error propagates so setup fails and can be
    /// retried, rather than syncing a Node-mode account directly.
    func skipsDirectSync(_ account: Account) throws -> Bool {
        !(try store.mailSource(accountID: account.id).runsDirectSync)
    }

    private func restore(_ value: Data?, for key: CredentialRecordKey) async throws {
        if let value {
            try await credentials.store(value, for: key)
        } else {
            try await credentials.remove(key)
        }
    }

    private static func imapPasswordKey(for accountID: AccountID) -> CredentialRecordKey {
        MailCredentialKeys.imapPassword(accountID)
    }

    private static func smtpPasswordKey(for accountID: AccountID) -> CredentialRecordKey {
        MailCredentialKeys.smtpPassword(accountID)
    }

    /// Setup without the mail core: nothing is verified, stored or synced.
    static let mailEngineUnavailable = PlainpostError.validationFailed(mailEngineUnavailableMessage)
    static let mailEngineUnavailableMessage =
        "Mail can't start, so the account can't be checked. Restart Plainpost and try again."

    @discardableResult
    private func verifyIMAP(_ request: AccountSetupRequest) async throws -> Int? {
        guard let imapVerifier else { throw Self.mailEngineUnavailable }
        return try await imapVerifier(
            request.imapHost, request.imapPort, request.username, .password(request.imapPassword))
    }

    private func verifySMTP(
        _ request: AccountSetupRequest,
        message: AccountVerificationMessage
    ) async throws {
        let client = smtpClientFactory(request.smtpHost, request.smtpPort)
        try await client.send(
            username: request.username,
            password: request.smtpPassword,
            from: request.email,
            to: [request.email],
            data: message.smtpData
        )
    }

    /// The store's core writer, which takes the registry calls; without one setup refuses before any change.
    private func registryWriter() throws -> any AccountRegistryWriting {
        try Self.registryWriter(store)
    }

    static func registryWriter(_ store: SQLiteMailStore) throws -> any AccountRegistryWriting {
        guard let writer = store.accountRegistry else { throw mailEngineUnavailable }
        return writer
    }

    /// The account as the registry has it after a write (the write waited for its `AccountsChanged`).
    func registeredAccount(_ accountID: AccountID) throws -> Account {
        guard let row = try store.registryAccount(accountID: accountID) else {
            throw PlainpostError.notFound("Account not found.")
        }
        return Account(registry: row)
    }

    static let alreadyConnected = PlainpostError.validationFailed(
        "This account is already connected; sign in again from account settings."
    )

    /// A profile's servers: host and port; the core works out each one's protection (`core/policy/transport`).
    /// DEBUG, against the mail fixture (TLS on loopback ports), each names its own (`Config.allowTestAnchors`).
    static func profileServers(imapHost: String, imapPort: UInt16, smtpHost: String, smtpPort: Int)
        -> CoreAPIV1.AccountProfileServers
    {
        var imap = CoreAPIV1.ProfileIMAPServer(host: imapHost, port: Int(imapPort))
        var smtp = CoreAPIV1.ProfileSMTPServer(host: smtpHost, port: smtpPort)
        #if DEBUG
        if MailFixtureTransport.tlsOnLoopback {
            imap.security = .ssl
            smtp.security = MailFixtureTransport.smtpStartTLS ? .startTLS : .implicitTLS
        }
        #endif
        return .init(imap: imap, smtp: smtp)
    }

    /// A registry call's failure as the errors setup's callers read (the ones the Swift IMAP and SMTP checks
    /// threw). The core checks IMAP, then an SMTP login, and its refusal doesn't name the server: after setup's own
    /// IMAP check passed (`imapChecked`) it is the SMTP login's, as is one with an SMTP reply code.
    static func registryError(_ error: any Error, imapChecked: Bool = false) -> any Error {
        guard let failure = error as? ProviderFailure else { return error }
        if !imapChecked, failure.smtpCode == nil {
            switch failure.kind {
            case .authFailed, .authDisabled: return IMAPClientError.authenticationFailed
            case .mechanismUnavailable: return MailAuthenticationError.mechanismUnavailable
            case .invalidCredentialCharacters: return MailAuthenticationError.invalidCredentialCharacters
            case .tls: return IMAPClientError.tlsFailed
            case .timeout: return IMAPClientError.timedOut
            case .unavailable: return IMAPClientError.unreachableBeforeCommand
            default: return failure
            }
        }
        switch failure.kind {
        case .authFailed, .authDisabled: return SMTPClientError.authenticationFailed
        case .mechanismUnavailable: return MailAuthenticationError.mechanismUnavailable
        case .invalidCredentialCharacters: return MailAuthenticationError.invalidCredentialCharacters
        case .tls: return SMTPClientError.tlsFailed
        case .unavailable, .timeout: return SMTPClientError.connectionFailed
        default: return failure
        }
    }

}

// MARK: - Google sign-in (Gmail)

/// A Gmail account setup after Google sign-in. Only the grant crosses from the
/// app; the code and PKCE verifier never do.
public struct GoogleAccountSetupRequest: Sendable, CustomStringConvertible, CustomDebugStringConvertible,
    CustomReflectable
{
    public let displayName: String
    public let email: EmailAddress
    public let grant: GoogleTokenGrant

    public init(displayName: String, email: EmailAddress, grant: GoogleTokenGrant) {
        self.displayName = displayName
        self.email = email
        self.grant = grant
    }

    public var description: String {
        "GoogleAccountSetupRequest(email: \(email.rawValue), grant: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(self, children: ["displayName": displayName, "email": email.rawValue, "grant": "<redacted>"],
               displayStyle: .struct)
    }
}

public enum GoogleAccountSetupError: Error, Equatable, Sendable {
    /// The Google identity the service verified is not the account address.
    case identityMismatch(expected: String)
    case notGmailAccount
    /// The app's pre-check: Google signed in `signedIn`, but setup is for `expected`.
    case signedInAsDifferentAccount(signedIn: String, expected: String)
    /// Direct setup was interrupted after publication and account cleanup
    /// could not be confirmed. The UI must reload durable accounts.
    case cleanupFailed(accountID: AccountID)
}

public extension AccountSetupService {
    /// Gmail mail signs in with an app password (owner ruling, #50; core-account-registry CR-5/CR-6): `AddAccount`
    /// takes no Google credentials, so a Google sign-in for mail is refused before anything changes. Google sign-in
    /// is Google Calendar's.
    func addGoogleAccount(
        _ request: GoogleAccountSetupRequest,
        identity: String,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        throw Self.gmailUsesAppPassword
    }

    /// A Gmail account signs in again with an app password (`replaceCredentials`), never with a Google grant.
    func replaceGoogleCredential(accountID: AccountID, grant: GoogleTokenGrant, identity: String) async throws {
        throw Self.gmailUsesAppPassword
    }

    static let gmailUsesAppPassword = PlainpostError.validationFailed(
        "Gmail connects with a Google app password. Choose “Use an app password instead”."
    )
}

// MARK: - Google app password (Gmail)

public extension AccountSetupService {
    /// "Use an App Password" (SPEC-H §8.1): a Gmail account signed in with Google connects with a Google app password
    /// instead, keeping its ID, mail and settings. It is `UpdateAccount` with the password (core-account-registry
    /// CR-6), which checks the IMAP and SMTP logins before it stores anything, stores both password records once,
    /// makes the account `password`/OK and drops the old Google mail token (Google Calendar has its own grant,
    /// SPEC-H 8.1). A refusal changes nothing.
    func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws {
        guard let account = store.accounts.first(where: { $0.id == accountID }) else {
            throw GoogleAppPasswordSwitchFailure.accountMissing
        }
        guard MailProviderProfile.gmail.matches(account) else { throw GoogleAppPasswordSwitchFailure.notGmail }
        guard try store.accountAuthentication(accountID: accountID).method == .googleOAuth else {
            throw GoogleAppPasswordSwitchFailure.alreadyAppPassword
        }
        let password = MailProviderProfile.gmail.normalizedAppPassword(appPassword)
        guard MailProviderProfile.gmail.isValidAppPassword(password) else {
            throw GoogleAppPasswordSwitchFailure.invalidAppPassword
        }
        try await Self.replaceCredentials(
            accountID: accountID, imapPassword: password, smtpPassword: password, store: store)
    }
}

public enum MicrosoftAccountSetupError: Error, Equatable, Sendable {
    case notConfigured
    case incompatibleMailbox(service: String)
    case cleanupFailed(accountID: AccountID)
}

extension MicrosoftAccountSetupError: LocalizedError {
    public var errorDescription: String? {
        switch self {
        case .notConfigured:
            "Microsoft mail sign-in is not configured in this app."
        case .incompatibleMailbox(let service) where service == MicrosoftAccountSetupError.sendingService:
            "This Microsoft account doesn't let mail apps send mail. If it's a work or school account, ask your administrator to allow Plainpost to send, then try again."
        case .incompatibleMailbox(let service):
            "Exchange refused \(service) sign-in. Check that IMAP is turned on for this mailbox, then try again."
        case .cleanupFailed:
            "Account setup stopped, but local cleanup could not finish. Reopen account settings to review the connected account."
        }
    }
}

extension MicrosoftAccountSetupError {
    /// The `incompatibleMailbox` service when neither Graph nor SMTP can send.
    public static let sendingService = "sending"
}

public extension AccountSetupService {
    /// Graph proves the address, Exchange IMAP must accept the opaque Exchange
    /// token, and sending must work (Graph `Mail.Send`, else an SMTP self-send)
    /// before the account and credential are published.
    func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        guard let microsoftOAuth else { throw MicrosoftAccountSetupError.notConfigured }
        let account = MailProviderProfile.microsoft.makeOAuthAccount(displayName: displayName, email: email)
        guard try store.registryAccount(accountID: account.id) == nil else { throw Self.alreadyConnected }
        let grant = try await microsoftOAuth.exchangeAndVerify(authorization, expectedEmail: account.email.rawValue)
        try Task.checkCancellation()
        // The exchange and its identity check come first (they change nothing); the registry call needs the core.
        let registry = try registryWriter()

        await progress(.verifyingIMAP)
        // Exchange IMAP first (`VerifyIMAP` with the exchange's token), so a refusal names its server; then sending:
        // a Graph token with Mail.Send proves it, else an SMTP self-send.
        let imapChecked = try await verifyMicrosoftIMAP(account: account, grant: grant)
        await progress(.verifyingSMTP)
        try await verifyMicrosoftSending(account: account, grant: grant)
        try Task.checkCancellation()
        // The core checks Exchange IMAP and the SMTP login with the exchange's access token, stores the refresh
        // token once and writes the registry row (CR-6).
        let added: CoreAPIV1.AccountAdded
        do {
            added = try await registry.addAccount(.init(
                profile: .init(
                    email: account.email.rawValue, displayName: account.displayName, username: account.username,
                    servers: Self.profileServers(imapHost: account.imapHost, imapPort: account.imapPort,
                                                 smtpHost: account.smtpHost, smtpPort: account.smtpPort)),
                credentials: .microsoftOAuth(.init(refreshToken: grant.refreshToken, accessToken: grant.exchangeAccessToken))))
        } catch {
            throw Self.microsoftRegistryError(error, imapChecked: imapChecked)
        }
        guard added.outcome == .added else { throw Self.alreadyConnected }
        MailStoreChangeSignal.post(scope: .accounts)
        try? store.saveDefaultSyncKeepDays(accountID: account.id)
        let syncResult: IMAPSyncResult
        do {
            let registered = try registeredAccount(account.id)
            guard let inboxSyncOrchestrator else { throw Self.mailEngineUnavailable }
            await progress(.syncingInbox(.connecting))
            syncResult = try await inboxSyncOrchestrator.syncInbox(for: registered, reason: .accountSetup)
            try Task.checkCancellation()
        } catch {
            do { try await store.deleteAccountData(accountID: account.id, credentials: credentials) }
            catch { throw MicrosoftAccountSetupError.cleanupFailed(accountID: account.id) }
            throw error
        }
        return AccountSetupResult(account: try registeredAccount(account.id), imapVerified: true, smtpVerified: true,
                                  syncedMessageCount: syncResult.syncedMessageCount)
    }

    /// Replaces a revoked Microsoft grant only after the same mailbox proves its identity: `UpdateAccount` with the
    /// new refresh token, which the core checks against Exchange IMAP and SMTP first and which clears `needsSignIn`.
    func replaceMicrosoftCredential(
        accountID: AccountID, authorization: MicrosoftAuthorizationCode
    ) async throws {
        guard let microsoftOAuth else { throw MicrosoftAccountSetupError.notConfigured }
        let registry = try registryWriter()
        guard let account = store.accounts.first(where: { $0.id == accountID }) else {
            throw PlainpostError.notFound("Account not found.")
        }
        guard MailProviderProfile.microsoft.matches(account),
              try store.accountAuthentication(accountID: accountID).method == .microsoftOAuth,
              try store.explicitMailSource(accountID: accountID)?.kind == .direct
        else {
            throw PlainpostError.validationFailed("This account does not use Microsoft sign-in.")
        }
        let grant = try await microsoftOAuth.exchangeAndVerify(
            authorization, expectedEmail: account.email.rawValue)
        try Task.checkCancellation()
        let imapChecked = try await verifyMicrosoftIMAP(account: account, grant: grant)
        try await verifyMicrosoftSending(account: account, grant: grant)
        try Task.checkCancellation()
        do {
            try await registry.updateAccount(.init(
                accountID: accountID.rawValue,
                credentials: .microsoftOAuth(.init(refreshToken: grant.refreshToken, accessToken: grant.exchangeAccessToken))))
        } catch {
            throw Self.microsoftRegistryError(error, imapChecked: imapChecked)
        }
    }

    /// Exchange's refusals as Microsoft setup words them: IMAP's, or (after setup's own IMAP check, or with an
    /// SMTP reply code) the SMTP login's.
    internal static func microsoftRegistryError(_ error: any Error, imapChecked: Bool = false) -> any Error {
        guard let failure = error as? ProviderFailure,
              [.authFailed, .authDisabled, .mechanismUnavailable].contains(failure.kind) else {
            return registryError(error, imapChecked: imapChecked)
        }
        let smtp = imapChecked || failure.smtpCode != nil
        return MicrosoftAccountSetupError.incompatibleMailbox(service: smtp ? MicrosoftAccountSetupError.sendingService : "IMAP")
    }

    /// Exchange IMAP with the exchange's token (`VerifyIMAP`), when setup has the core's check; answers whether it
    /// ran. A refused token or mechanism is "Exchange refused IMAP sign-in".
    private func verifyMicrosoftIMAP(account: Account, grant: MicrosoftMailGrant) async throws -> Bool {
        guard let imapVerifier else { return false }
        do {
            _ = try await imapVerifier(account.imapHost, account.imapPort, account.username,
                                       .xoauth2(accessToken: grant.exchangeAccessToken))
        } catch MailAuthenticationError.mechanismUnavailable, MailAuthenticationError.rejected {
            throw MicrosoftAccountSetupError.incompatibleMailbox(service: "IMAP")
        }
        return true
    }
}

extension AccountSetupService {
    /// Sending is proved by a Graph token that carries `Mail.Send`; only
    /// without one does an SMTP self-send have to prove it. Neither (SMTP AUTH
    /// off, `535 5.7.139`, or refused) is `incompatibleMailbox("sending")`, so
    /// a mailbox with SMTP AUTH off can be added when Graph may send.
    private func verifyMicrosoftSending(account: Account, grant: MicrosoftMailGrant) async throws {
        guard grant.graphMailSend != .granted else { return }
        let message = AccountVerificationMessage(accountEmail: account.email)
        do {
            try await smtpClientFactory(account.smtpHost, account.smtpPort).send(
                username: account.username, authentication: .xoauth2(accessToken: grant.exchangeAccessToken),
                from: account.email, to: [account.email], data: message.smtpData)
        } catch MailAuthenticationError.mechanismUnavailable, MailAuthenticationError.rejected {
            throw MicrosoftAccountSetupError.incompatibleMailbox(service: MicrosoftAccountSetupError.sendingService)
        } catch let error as SMTPClientError where MicrosoftSMTPAuthentication.isDisabled(error) {
            throw MicrosoftAccountSetupError.incompatibleMailbox(service: MicrosoftAccountSetupError.sendingService)
        }
    }

}

public extension GoogleAppPasswordSwitchFailure {
    /// The reason an "Use an App Password" error carries, or nil for one with a reason of its own (a locked vault)
    /// or none.
    init?(error: Error) {
        switch error {
        case let failure as GoogleAppPasswordSwitchFailure: self = failure
        case IMAPClientError.authenticationFailed, MailAuthenticationError.rejected, SMTPClientError.authenticationFailed,
             MailAuthenticationError.invalidCredentialCharacters:
            self = .rejected
        case IMAPClientError.throttled, IMAPClientError.connectionLimit, MailAuthenticationError.temporarilyRefused:
            self = .busy
        case IMAPClientError.connectionFailed, IMAPClientError.tlsFailed, IMAPClientError.timedOut,
             IMAPClientError.unreachableBeforeCommand, SMTPClientError.connectionFailed, SMTPClientError.tlsFailed,
             SMTPClientError.unreachableBeforeData, SMTPClientError.refusedBeforeData:
            self = .unreachable
        case is URLError: self = .unreachable
        case GoogleAccountSetupError.notGmailAccount: self = .notGmail
        case PlainpostError.notFound: self = .accountMissing
        case PlainpostError.validationFailed(let message) where message == AccountSetupService.mailEngineUnavailableMessage:
            self = .mailUnavailable
        default: return nil
        }
    }
}

public extension MicrosoftSetupFailure {
    /// The reason a Microsoft setup error carries, or nil for any other error.
    init?(error: Error) {
        switch error {
        case MicrosoftOAuthError.notConfigured, MicrosoftAccountSetupError.notConfigured: self = .notConfigured
        case MicrosoftOAuthError.identityMismatch: self = .identityMismatch
        case MicrosoftOAuthError.scopeMissing: self = .scopeMissing
        case MicrosoftOAuthError.wrongAudience: self = .wrongAudience
        case MicrosoftOAuthError.invalidGrant: self = .invalidGrant
        case MicrosoftAccountSetupError.incompatibleMailbox(let service):
            self = service == MicrosoftAccountSetupError.sendingService ? .sendingRefused : .imapRefused
        default: return nil
        }
    }

    /// The error setup threw in the service, rebuilt in the app. A cleanup failure is not
    /// carried: the service cleans up after itself, and the app refreshes its account list.
    var error: Error {
        switch self {
        case .notConfigured: MicrosoftAccountSetupError.notConfigured
        case .identityMismatch: MicrosoftOAuthError.identityMismatch
        case .scopeMissing: MicrosoftOAuthError.scopeMissing
        case .wrongAudience: MicrosoftOAuthError.wrongAudience
        case .invalidGrant: MicrosoftOAuthError.invalidGrant
        case .imapRefused: MicrosoftAccountSetupError.incompatibleMailbox(service: "IMAP")
        case .sendingRefused: MicrosoftAccountSetupError.incompatibleMailbox(service: MicrosoftAccountSetupError.sendingService)
        }
    }
}
