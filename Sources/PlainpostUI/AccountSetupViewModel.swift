import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostServiceIPC

public protocol AccountSetupHandling: Sendable {
    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult
    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult
    func addGoogleAccount(
        displayName: String,
        email: EmailAddress,
        authorization: GmailAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult
    func reauthorizeGoogleAccount(
        accountID: AccountID,
        email: EmailAddress,
        authorization: GmailAuthorizationCode
    ) async throws

    /// Removes a just-published Direct Gmail account when the user cancelled
    /// while the setup result was crossing back to the UI.
    func discardAddedGoogleAccount(accountID: AccountID) async throws
    func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult
    func discardAddedMicrosoftAccount(accountID: AccountID) async throws
    func reauthorizeMicrosoftAccount(
        accountID: AccountID, email: EmailAddress, authorization: MicrosoftAuthorizationCode
    ) async throws
    /// "Use an App Password": a Gmail account signed in with Google connects with a Google app password instead,
    /// verified on IMAP and SMTP first (SPEC-H §8.1).
    func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws
}

/// Thrown by account setup handlers that do not support a capability, for
/// example fixtures without Google sign-in.
public enum AccountSetupHandlingError: Error, Equatable, Sendable {
    case unsupported
}

public extension AccountSetupHandling {
    /// Adds a Gmail account from a Google authorization code. The handler
    /// exchanges the code, checks the Google identity against `email`, and hands
    /// only the resulting grant to the service.
    func addGoogleAccount(
        displayName: String,
        email: EmailAddress,
        authorization: GmailAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        throw AccountSetupHandlingError.unsupported
    }

    /// Replaces an existing Gmail account's Google grant ("Reauthorize Gmail"),
    /// converting an App Password account to Google sign-in.
    func reauthorizeGoogleAccount(
        accountID: AccountID,
        email: EmailAddress,
        authorization: GmailAuthorizationCode
    ) async throws {
        throw AccountSetupHandlingError.unsupported
    }

    func discardAddedGoogleAccount(accountID: AccountID) async throws {
        throw AccountSetupHandlingError.unsupported
    }

    func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult { throw AccountSetupHandlingError.unsupported }

    func discardAddedMicrosoftAccount(accountID: AccountID) async throws {
        throw AccountSetupHandlingError.unsupported
    }

    func reauthorizeMicrosoftAccount(
        accountID: AccountID, email: EmailAddress, authorization: MicrosoftAuthorizationCode
    ) async throws { throw AccountSetupHandlingError.unsupported }

    func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws {
        throw AccountSetupHandlingError.unsupported
    }
}

extension AccountSetupService: AccountSetupHandling {}

/// Which side of a mail server form a host and port belong to.
public enum MailServerDirection: Sendable {
    case incoming
    case outgoing
}

public enum GmailSignInState: Equatable, Sendable {
    case idle
    case waitingForBrowser
    case verifying
    /// This build has no registered OAuth client for the selected provider.
    case unavailable
    case failed(String)
}

/// The account's Direct-mode authentication as the Mac UI shows it.
public struct AccountAuthenticationSummary: Equatable, Sendable {
    public let method: AccountAuthenticationMethod
    public let state: AccountAuthenticationState

    public init(method: AccountAuthenticationMethod, state: AccountAuthenticationState) {
        self.method = method
        self.state = state
    }
}

public enum AccountSetupStatus: Equatable, Sendable {
    case idle
    case validating
    case syncing(progress: IMAPSyncProgress)
    case connected(accountID: String)
    case failed(message: String)
}

public struct AccountSetupCompletedAddEvent: Equatable, Sendable {
    public let id: UUID
    public let accountID: AccountID

    public init(accountID: AccountID) {
        self.id = UUID()
        self.accountID = accountID
    }
}

@MainActor
public final class AccountSetupViewModel: ObservableObject {
    @Published public private(set) var selectedProvider: MailProviderKind?
    @Published public var displayName: String
    @Published public var email: String
    @Published public var imapHost: String
    @Published public var imapPort: String
    @Published public var smtpHost: String
    @Published public var smtpPort: String
    @Published public var username: String
    @Published public var imapPassword: String
    @Published public var smtpPassword: String
    @Published public var gmailAppPassword: String
    @Published public var icloudAppPassword: String
    /// The guided app password of the email-first setup (iCloud, Yahoo, AOL,
    /// Fastmail), checked against `appPasswordGuide.rule`.
    @Published public var appPassword: String = ""
    /// The address an iCloud custom domain signs in with (its iCloud
    /// address); prefilled with the entered address.
    @Published public var appPasswordSignInAddress: String = ""
    /// Set by `prepare(route:email:displayName:)` for an app-password route.
    @Published public private(set) var appPasswordGuide: AppPasswordGuide?
    @Published public private(set) var isSubmitting: Bool
    @Published public private(set) var isSyncing: Bool
    @Published public private(set) var isSavingAccountCredentials: Bool
    @Published public private(set) var isDeletingAccount: Bool
    @Published public private(set) var status: AccountSetupStatus
    @Published public private(set) var completedAddEvent: AccountSetupCompletedAddEvent?
    @Published public private(set) var lastConnectedEmail: String?
    @Published public private(set) var account: Account?
    @Published public private(set) var accounts: [Account]
    @Published public private(set) var lastSyncedMessageCount: Int?
    @Published public private(set) var lastSyncError: String?
    /// `lastSyncError` is this page's own sync pass failing (not a save error): the core's sync
    /// health for the account answers for it on the Status row once the core keeps one.
    private var lastSyncErrorIsHostPass: Bool { lastSyncError == Self.inboxSyncFailedMessage }
    static let inboxSyncFailedMessage = "Inbox sync failed. Check the account’s server settings and try again."
    /// The core's sync health for this page's account (`ok`, `retrying`, `failing`); nil with no
    /// provider or when the core keeps none for it.
    @Published public private(set) var syncHealth: AccountSyncHealth?
    @Published public private(set) var accountSettingsMessage: String?
    /// Whether the last account-settings save (name or servers) failed, so pages can show
    /// `accountSettingsMessage` as an error without parsing it.
    @Published public private(set) var accountSettingsSaveFailed = false
    @Published public private(set) var googleSetupRecoveryMessage: String?
    @Published public private(set) var googleSetupRecoveryAccountID: AccountID?
    @Published public private(set) var microsoftSetupRecoveryMessage: String?
    @Published public private(set) var microsoftSetupRecoveryAccountID: AccountID?
    @Published public private(set) var credentialSettingsMessage: String?
    /// What `credentialSettingsMessage` reports: saved, or a problem to fix.
    @Published public private(set) var credentialSettingsMessageKind: StatusKind = .warning
    @Published public private(set) var accountDeletionMessage: String?
    /// What `accountDeletionMessage` reports: deleted (cleanup pending), or not deleted.
    @Published public private(set) var accountDeletionMessageKind: StatusKind = .warning
    @Published public var downloadCompleteHistory: Bool
    @Published public var recentMessageLimit: Int
    @Published public var keepDays: Int?
    @Published public var realTimeMonitoringEnabled: Bool
    @Published public private(set) var mailboxModes: [String: MailboxSyncMode]
    @Published public private(set) var mailboxSyncStatuses: [MailboxSyncStatus]
    @Published public private(set) var gmailSignInState: GmailSignInState
    @Published public private(set) var microsoftSignInState: GmailSignInState
    @Published public private(set) var accountAuthentications: [AccountID: AccountAuthenticationSummary]
    /// Each Sync Node account's sign-in on this device; Direct accounts have none.
    @Published public private(set) var syncNodeSignIns: [AccountID: SyncNodeSignIn] = [:]
    @Published public private(set) var gmailReauthorizationMessage: String?
    @Published public private(set) var microsoftReauthorizationMessage: String?
    @Published public private(set) var reauthorizingAccountID: AccountID?

    /// Opens Google consent for a login hint and returns the loopback
    /// authorization code. `nil` means Google sign-in isn't available in this
    /// build. Cancelling the calling task cancels the authorization.
    public var googleAuthorization: (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)? {
        didSet { refreshGmailAvailability() }
    }
    public var microsoftAuthorization: (@MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode)? {
        didSet { microsoftSignInState = microsoftAuthorization == nil ? .unavailable : .idle }
    }

    private let setup: AccountSetupHandling
    private let accountAuthenticationProvider: (@Sendable (AccountID) throws -> AccountAuthenticationSummary)?
    private let syncNodeSignInProvider: (@Sendable (AccountID) async -> SyncNodeSignIn?)?
    private var googleSignInTask: Task<Void, Never>?
    private var googleSignInGeneration: UInt64 = 0
    private var microsoftSignInTask: Task<Void, Never>?
    private var microsoftSignInGeneration: UInt64 = 0
    private let accountsProvider: (@Sendable () throws -> [Account])?
    private let accountSaver: (@Sendable (Account) async throws -> Void)?
    private let accountCredentialSaver: (@Sendable (AccountID, String, String) async throws -> Void)?
    private let accountDeleter: (@Sendable (AccountID) async throws -> Void)?
    /// Runs when a deletion leaves no account on this device: what the app kept for all of
    /// them goes too (the notification avatar cache; `PlainpostAppRuntime` sets it).
    var lastAccountRemoved: (@MainActor () -> Void)?
    private let syncPreferencesProvider: (@Sendable (AccountID) throws -> MailSyncPreferences?)?
    private let mailboxPreferencesProvider: (@Sendable (AccountID) throws -> [MailboxSyncPreference])?
    private let mailboxPathsProvider: (@Sendable (AccountID) throws -> [String])?
    private let syncPreferencesSaver: (@Sendable (MailSyncPreferences) throws -> Void)?
    private let mailboxPreferenceSaver: (@Sendable (MailboxSyncPreference) throws -> Void)?
    /// Starts the sync a saved preference asks for (`SyncPreferenceSync`): the iPhone's engine,
    /// the Mac's service.
    private let preferenceSyncStarter: (@Sendable (AccountID, SyncPreferenceSync) async throws -> Void)?
    /// The sync the last preference save started, while it runs.
    private(set) var preferenceSyncTask: Task<Void, Never>?
    private let mailboxStatusProvider: (@Sendable () throws -> [MailboxSyncStatus])?
    private let accountMailboxStatusProvider: (@Sendable (AccountID) throws -> [MailboxSyncStatus])?
    private let accountSyncHealthProvider: (@Sendable (AccountID) -> AccountSyncHealth?)?
    private var accountConfigurationGeneration: UInt64
    private let onCompletedAdd: @MainActor (AccountID) -> Void

    public init(
        setup: AccountSetupHandling,
        selectedProvider: MailProviderKind? = nil,
        displayName: String = "",
        email: String = "",
        imapHost: String = "",
        imapPort: String = "993",
        smtpHost: String = "",
        smtpPort: String = "587",
        username: String = "",
        imapPassword: String = "",
        smtpPassword: String = "",
        gmailAppPassword: String = "",
        icloudAppPassword: String = "",
        status: AccountSetupStatus = .idle,
        lastConnectedEmail: String? = nil,
        account: Account? = nil,
        accounts: [Account] = [],
        lastSyncedMessageCount: Int? = nil,
        lastSyncError: String? = nil,
        accountsProvider: (@Sendable () throws -> [Account])? = nil,
        accountSaver: (@Sendable (Account) async throws -> Void)? = nil,
        accountCredentialSaver: (@Sendable (AccountID, String, String) async throws -> Void)? = nil,
        accountDeleter: (@Sendable (AccountID) async throws -> Void)? = nil,
        syncPreferences: MailSyncPreferences? = nil,
        syncPreferencesProvider: (@Sendable (AccountID) throws -> MailSyncPreferences?)? = nil,
        syncPreferencesSaver: (@Sendable (MailSyncPreferences) throws -> Void)? = nil,
        mailboxPreferences: [MailboxSyncPreference] = [],
        availableMailboxPaths: [String] = ["INBOX"],
        mailboxPreferencesProvider: (@Sendable (AccountID) throws -> [MailboxSyncPreference])? = nil,
        mailboxPathsProvider: (@Sendable (AccountID) throws -> [String])? = nil,
        mailboxPreferenceSaver: (@Sendable (MailboxSyncPreference) throws -> Void)? = nil,
        preferenceSyncStarter: (@Sendable (AccountID, SyncPreferenceSync) async throws -> Void)? = nil,
        mailboxSyncStatuses: [MailboxSyncStatus] = [],
        mailboxStatusProvider: (@Sendable () throws -> [MailboxSyncStatus])? = nil,
        accountMailboxStatusProvider: (@Sendable (AccountID) throws -> [MailboxSyncStatus])? = nil,
        accountSyncHealthProvider: (@Sendable (AccountID) -> AccountSyncHealth?)? = nil,
        googleAuthorization: (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)? = nil,
        microsoftAuthorization: (@MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode)? = nil,
        accountAuthenticationProvider: (@Sendable (AccountID) throws -> AccountAuthenticationSummary)? = nil,
        syncNodeSignInProvider: (@Sendable (AccountID) async -> SyncNodeSignIn?)? = nil,
        onCompletedAdd: @escaping @MainActor (AccountID) -> Void = { _ in }
    ) {
        self.setup = setup
        self.syncNodeSignInProvider = syncNodeSignInProvider
        self.googleAuthorization = googleAuthorization
        self.microsoftAuthorization = microsoftAuthorization
        self.accountAuthenticationProvider = accountAuthenticationProvider
        self.gmailSignInState = googleAuthorization == nil ? .unavailable : .idle
        self.microsoftSignInState = microsoftAuthorization == nil ? .unavailable : .idle
        self.accountAuthentications = [:]
        self.gmailReauthorizationMessage = nil
        self.microsoftReauthorizationMessage = nil
        self.reauthorizingAccountID = nil
        self.selectedProvider = selectedProvider
        self.displayName = displayName
        self.email = email
        self.imapHost = imapHost
        self.imapPort = imapPort
        self.smtpHost = smtpHost
        self.smtpPort = smtpPort
        self.username = username
        self.imapPassword = imapPassword
        self.smtpPassword = smtpPassword
        self.gmailAppPassword = gmailAppPassword
        self.icloudAppPassword = icloudAppPassword
        self.isSubmitting = false
        self.isSyncing = false
        self.isSavingAccountCredentials = false
        self.isDeletingAccount = false
        self.status = status
        self.completedAddEvent = nil
        self.onCompletedAdd = onCompletedAdd
        self.lastConnectedEmail = lastConnectedEmail
        self.account = account
        self.accounts = accounts.isEmpty ? [account].compactMap { $0 } : accounts
        self.lastSyncedMessageCount = lastSyncedMessageCount
        self.lastSyncError = lastSyncError
        self.accountSettingsMessage = nil
        self.accountSettingsSaveFailed = false
        self.googleSetupRecoveryMessage = nil
        self.googleSetupRecoveryAccountID = nil
        self.microsoftSetupRecoveryMessage = nil
        self.microsoftSetupRecoveryAccountID = nil
        self.credentialSettingsMessage = nil
        self.accountDeletionMessage = nil
        self.downloadCompleteHistory = syncPreferences?.downloadCompleteHistory ?? false
        self.recentMessageLimit = syncPreferences?.recentMessageLimit ?? 100
        self.keepDays = syncPreferences?.keepDays
        self.realTimeMonitoringEnabled = syncPreferences?.realTimeMonitoringEnabled ?? true
        self.accountsProvider = accountsProvider
        self.accountSaver = accountSaver
        self.accountCredentialSaver = accountCredentialSaver
        self.accountDeleter = accountDeleter
        self.syncPreferencesProvider = syncPreferencesProvider
        self.syncPreferencesSaver = syncPreferencesSaver
        self.mailboxModes = MailboxSyncSelection.effectiveModes(
            availableMailboxPaths: availableMailboxPaths,
            preferences: mailboxPreferences
        )
        self.mailboxPreferencesProvider = mailboxPreferencesProvider
        self.mailboxPathsProvider = mailboxPathsProvider
        self.mailboxPreferenceSaver = mailboxPreferenceSaver
        self.preferenceSyncStarter = preferenceSyncStarter
        self.mailboxSyncStatuses = mailboxSyncStatuses
        self.mailboxStatusProvider = mailboxStatusProvider
        self.accountMailboxStatusProvider = accountMailboxStatusProvider
        self.accountSyncHealthProvider = accountSyncHealthProvider
        self.accountConfigurationGeneration = 0
        refreshAccountAuthentications()
    }

    /// Applies an account-scope store change, whichever process committed it:
    /// the service marks a refused Google grant and posts `.accounts` from its
    /// own process. The surface's single `MailStoreChangeMonitor` calls this;
    /// this model deliberately observes no notifications itself, so one signal
    /// never costs two reads of the store.
    public func applyAccountStoreChange() {
        refreshAccountAuthentications()
        refreshMailboxSyncStatuses()
    }

    public var isConnectDisabled: Bool {
        if let appPasswordGuide {
            return isSubmitting || displayName.trimmedForAccountSetup.isEmpty || !isGmailEmailValid
                || !appPasswordGuide.rule.isValid(appPassword)
                || (appPasswordGuide.asksForICloudAddress
                    && !Self.isPlausibleAddress(appPasswordSignInAddress.trimmedForAccountSetup))
        }
        if selectedProvider == .icloud {
            return isSubmitting || displayName.trimmedForAccountSetup.isEmpty
                || !isGmailEmailValid || !isICloudAppPasswordValid
        }
        if selectedProvider == .gmail {
            return isSubmitting ||
                displayName.trimmedForAccountSetup.isEmpty ||
                !isGmailEmailValid ||
                !isGmailAppPasswordValid
        }
        return isSubmitting ||
            displayName.trimmedForAccountSetup.isEmpty ||
            email.trimmedForAccountSetup.isEmpty ||
            imapHost.trimmedForAccountSetup.isEmpty ||
            smtpHost.trimmedForAccountSetup.isEmpty ||
            username.trimmedForAccountSetup.isEmpty ||
            imapPassword.isEmpty ||
            smtpPassword.isEmpty
    }

    public var gmailAppPasswordCharacterCount: Int {
        MailProviderProfile.gmail.normalizedAppPassword(gmailAppPassword).count
    }

    public var isGmailEmailValid: Bool {
        let value = email.trimmedForAccountSetup
        guard !value.isEmpty,
              !value.contains(where: \Character.isWhitespace)
        else { return false }

        let parts = value.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return false }
        let domain = String(parts[1])
        return domain.contains(".") && !domain.hasPrefix(".") && !domain.hasSuffix(".")
    }

    public var isGmailAppPasswordValid: Bool {
        MailProviderProfile.gmail.isValidAppPassword(gmailAppPassword)
    }

    public var isICloudAppPasswordValid: Bool {
        !MailProviderProfile.icloud.normalizedAppPassword(icloudAppPassword).isEmpty
    }

    public var icloudReadinessMessage: String {
        if displayName.trimmedForAccountSetup.isEmpty { return "Enter the name shown to recipients." }
        if !isGmailEmailValid { return "Enter your full iCloud Mail email address." }
        if !isICloudAppPasswordValid { return "Paste an Apple app-specific password." }
        return "Ready to connect securely."
    }

    public var gmailReadinessMessage: String {
        if displayName.trimmedForAccountSetup.isEmpty {
            return "Enter the name shown to recipients."
        }
        if !isGmailEmailValid {
            return "Enter a valid Google account email address."
        }
        if gmailAppPasswordCharacterCount == 0 {
            return "Create and paste a Google App Password."
        }
        if !isGmailAppPasswordValid {
            return "The App Password must contain 16 characters."
        }
        return "Ready to connect securely."
    }

    /// Readies the form for an email-first route: the provider, the name and
    /// address, and the servers the route knows (also the prefill of the
    /// Server settings fallback when a sign-in isn't available).
    public func prepare(route: MailSetupRoute, email address: String, displayName name: String) {
        cancelGoogleSignIn()
        cancelMicrosoftSignIn()
        let address = address.trimmedForAccountSetup
        email = address
        displayName = name
        username = address
        status = .idle
        imapPassword = ""
        smtpPassword = ""
        gmailAppPassword = ""
        icloudAppPassword = ""
        appPassword = ""
        appPasswordSignInAddress = ""
        appPasswordGuide = nil
        func fill(_ settings: MailServerSettings) {
            imapHost = settings.imap.host
            imapPort = String(settings.imap.port)
            smtpHost = settings.smtp.host
            smtpPort = String(settings.smtp.port)
            username = settings.username(for: EmailAddress(address))
        }
        func fill(_ profile: MailProviderProfile) {
            imapHost = profile.imapHost
            imapPort = String(profile.imapPort)
            smtpHost = profile.smtpHost
            smtpPort = String(profile.smtpPort)
        }
        switch route {
        case .google:
            fill(.gmail)
            selectedProvider = isGoogleSignInAvailable ? .gmail : .other
        case .microsoft:
            fill(.microsoft)
            selectedProvider = isMicrosoftSignInAvailable ? .microsoft : .other
        case .appPassword(let guide):
            fill(guide.profile)
            appPasswordGuide = guide
            appPasswordSignInAddress = guide.asksForICloudAddress ? address : ""
            selectedProvider = guide.profile.kind
        case .password(let settings, _), .serverSettings(let settings, _):
            fill(settings)
            selectedProvider = .other
        }
    }

    nonisolated static let unsupportedServerPortsMessage =
        "Plainpost connects securely: incoming mail on port 993 or 143, outgoing on 465 or 587."

    /// What the transports would speak to a typed host and port, or nil when
    /// they can't: SSL 993 / STARTTLS 143 incoming, SSL 465 / STARTTLS 587
    /// outgoing, or any port on this Mac itself (`MailTransportSecurityPolicy`'s
    /// loopback: localhost, ::1, 127.0.0.0/8 literals; never a name like
    /// `127.evil.example`), which is Proton Mail Bridge's `onThisMac`.
    nonisolated public static func serverEndpoint(host: String, port: String, kind: MailServerDirection) -> MailServerEndpoint? {
        let host = host.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !host.isEmpty, let port = Int(port.trimmingCharacters(in: .whitespacesAndNewlines)) else { return nil }
        let security: MailSocketSecurity
        if MailTransportSecurityPolicy.isLoopback(host) {
            security = .onThisMac
        } else {
            switch (kind, port) {
            case (.incoming, 993), (.outgoing, 465): security = .ssl
            case (.incoming, 143), (.outgoing, 587): security = .startTLS
            default: return nil
            }
        }
        let endpoint = MailServerEndpoint(host: host, port: port, security: security)
        let supported = kind == .incoming ? endpoint.isSupportedIMAP : endpoint.isSupportedSMTP
        return supported ? endpoint : nil
    }

    private static func isPlausibleAddress(_ value: String) -> Bool {
        let parts = value.split(separator: "@", omittingEmptySubsequences: false)
        return parts.count == 2 && !parts[0].isEmpty && parts[1].contains(".")
            && !value.contains(where: \.isWhitespace)
    }

    public func submit() async throws {
        if let guide = appPasswordGuide {
            let name = displayName.trimmedForAccountSetup
            let signIn = guide.asksForICloudAddress
                ? appPasswordSignInAddress.trimmedForAccountSetup : email.trimmedForAccountSetup
            guard !name.isEmpty, isGmailEmailValid, Self.isPlausibleAddress(signIn) else {
                status = .failed(message: "Enter your name and your full email address.")
                return
            }
            guard guide.rule.isValid(appPassword) else {
                status = .failed(message: "Paste the \(guide.providerName) app password (\(guide.formatHint)).")
                return
            }
            let password = guide.rule.normalized(appPassword)
            let profile = guide.profile
            try await submit(
                AccountSetupRequest(
                    displayName: name, email: EmailAddress(email.trimmedForAccountSetup),
                    imapHost: profile.imapHost, imapPort: profile.imapPort,
                    smtpHost: profile.smtpHost, smtpPort: profile.smtpPort,
                    username: signIn, sentMailbox: profile.sentMailbox,
                    imapPassword: password, smtpPassword: password),
                provider: profile.kind)
            return
        }
        if selectedProvider == .icloud {
            guard !displayName.trimmedForAccountSetup.isEmpty, isGmailEmailValid,
                  isICloudAppPasswordValid else {
                status = .failed(message: icloudReadinessMessage)
                return
            }
            try await submit(
                MailProviderProfile.icloud.makeRequest(
                    displayName: displayName.trimmedForAccountSetup,
                    email: EmailAddress(email.trimmedForAccountSetup),
                    appPassword: icloudAppPassword
                ),
                provider: .icloud
            )
            return
        }
        if selectedProvider == .gmail {
            let normalizedPassword = MailProviderProfile.gmail.normalizedAppPassword(gmailAppPassword)
            guard MailProviderProfile.gmail.isValidAppPassword(gmailAppPassword) else {
                status = .failed(message: "Enter the 16-character Google App Password.")
                return
            }
            guard !displayName.trimmedForAccountSetup.isEmpty,
                  isGmailEmailValid
            else {
                status = .failed(message: "Enter your name and a valid Google account email address.")
                return
            }

            try await submit(
                MailProviderProfile.gmail.makeRequest(
                    displayName: displayName.trimmedForAccountSetup,
                    email: EmailAddress(email.trimmedForAccountSetup),
                    appPassword: normalizedPassword
                ),
                provider: .gmail
            )
            return
        }

        guard let parsedIMAPPort = UInt16(imapPort.trimmedForAccountSetup),
              let parsedSMTPPort = Int(smtpPort.trimmedForAccountSetup),
              (1...65535).contains(parsedSMTPPort)
        else {
            status = .failed(message: "Enter valid IMAP and SMTP ports.")
            return
        }
        guard Self.serverEndpoint(host: imapHost, port: imapPort, kind: .incoming) != nil,
              Self.serverEndpoint(host: smtpHost, port: smtpPort, kind: .outgoing) != nil
        else {
            status = .failed(message: Self.unsupportedServerPortsMessage)
            return
        }

        try await submit(
            AccountSetupRequest(
                displayName: displayName.trimmedForAccountSetup,
                email: EmailAddress(email.trimmedForAccountSetup),
                imapHost: imapHost.trimmedForAccountSetup,
                imapPort: parsedIMAPPort,
                smtpHost: smtpHost.trimmedForAccountSetup,
                smtpPort: parsedSMTPPort,
                username: username.trimmedForAccountSetup,
                imapPassword: imapPassword,
                smtpPassword: smtpPassword
            ),
            provider: selectedProvider
        )
    }

    // MARK: Google sign-in

    /// Gmail mail connects with a Google app password (SPEC-H §8.1, no CASA at launch). The Google sign-in code
    /// below stays for later and for Calendar; setup and settings don't offer it for mail.
    public var gmailSetupRequiresAppPassword: Bool { true }

    public var isGoogleSignInAvailable: Bool { googleAuthorization != nil }
    public var isMicrosoftSignInAvailable: Bool { microsoftAuthorization != nil }
    public var isMicrosoftSignInInProgress: Bool {
        microsoftSignInState == .waitingForBrowser || microsoftSignInState == .verifying
    }
    public var isMicrosoftSignInDisabled: Bool {
        !isMicrosoftSignInAvailable || isMicrosoftSignInInProgress || isSubmitting
            || displayName.trimmedForAccountSetup.isEmpty || !isGmailEmailValid
    }
    public static let microsoftSignInUnavailableMessage = "Outlook sign-in isn't available in this build yet."
    public var microsoftSignInReadinessMessage: String {
        switch microsoftSignInState {
        case .unavailable: Self.microsoftSignInUnavailableMessage
        case .waitingForBrowser: "Finish signing in with Microsoft in your browser."
        case .verifying: "Checking Microsoft account and mail access…"
        case .failed(let message): message
        case .idle:
            displayName.trimmedForAccountSetup.isEmpty ? "Enter the name shown to recipients."
                : (!isGmailEmailValid ? "Enter a valid Microsoft account email address."
                   : "Ready to sign in with Microsoft.")
        }
    }

    public var gmailProviderDetail: String {
        "Connect with a Google app password. Plainpost shows you how to make one."
    }

    public var otherIMAPDetail: String {
        "Enter custom incoming and outgoing mail server settings."
    }

    public var isGoogleSignInInProgress: Bool {
        gmailSignInState == .waitingForBrowser || gmailSignInState == .verifying
    }

    public var isGoogleSignInDisabled: Bool {
        #if os(iOS)
        return !isGoogleSignInAvailable || isGoogleSignInInProgress || isSubmitting
        #else
        !isGoogleSignInAvailable || isGoogleSignInInProgress || isSubmitting
            || displayName.trimmedForAccountSetup.isEmpty || !isGmailEmailValid
        #endif
    }

    public var gmailSignInReadinessMessage: String {
        switch gmailSignInState {
        case .unavailable:
            return Self.googleSignInUnavailableMessage
        case .waitingForBrowser:
            return "Finish signing in with Google in your browser."
        case .verifying:
            return "Checking your Google account and Gmail access…"
        case .failed(let message):
            return message
        case .idle:
            #if os(iOS)
            return "Sign in with Google to connect Gmail."
            #else
            if displayName.trimmedForAccountSetup.isEmpty {
                return "Enter the name shown to recipients."
            }
            if !isGmailEmailValid {
                return "Enter a valid Google account email address."
            }
            return "Ready to sign in with Google."
            #endif
        }
    }

    public static let googleSignInUnavailableMessage = "Google sign-in isn't available in this build."

    /// Accounts whose Google grant was refused and need "Reauthorize Gmail".
    public var reauthorizationRequiredAccountIDs: [AccountID] {
        accounts.map(\.id).filter { accountAuthentications[$0]?.state == .reauthorizationRequired }
    }

    public var isSelectedAccountGoogleOAuth: Bool {
        guard let account else { return false }
        return accountAuthentications[account.id]?.method == .googleOAuth
    }

    public var isSelectedAccountMicrosoftOAuth: Bool {
        guard let account else { return false }
        return accountAuthentications[account.id]?.method == .microsoftOAuth
    }

    public var isSelectedAccountOAuth: Bool {
        isSelectedAccountGoogleOAuth || isSelectedAccountMicrosoftOAuth
    }

    public func needsReauthorization(_ accountID: AccountID) -> Bool {
        accountAuthentications[accountID]?.state == .reauthorizationRequired
    }

    /// The account list label: the address, marked when Gmail needs the user to sign in again.
    public func accountListTitle(for account: Account) -> String {
        needsReauthorization(account.id)
            ? "\(account.email.rawValue) — Needs you to sign in again"
            : account.email.rawValue
    }

    public var selectedAccountNeedsReauthorization: Bool {
        guard let account else { return false }
        return accountAuthentications[account.id]?.state == .reauthorizationRequired
    }

    /// A password account asked to sign in again: "Start Over with Saved
    /// Sign-ins" set its saved password aside, so it needs the password again.
    public var selectedAccountNeedsPasswordAgain: Bool {
        selectedAccountNeedsReauthorization && !isSelectedAccountOAuth
    }

    /// Opens Google sign-in for the entered address, then adds the Gmail
    /// account through the setup handler. Only a successful, identity-checked
    /// grant reaches the service.
    public func signInWithGoogle() async {
        guard !isGoogleSignInInProgress, !isSubmitting else { return }
        guard let googleAuthorization else {
            gmailSignInState = .unavailable
            status = .failed(message: Self.googleSignInUnavailableMessage)
            return
        }
        #if os(iOS)
        // The iPhone presents no manual Gmail fields. A prefilled value may
        // still be supplied by a deep link or test; the verified Google
        // profile remains the account identity in the local setup handler.
        let name = displayName.trimmedForAccountSetup
        let emailAddress = EmailAddress(email.trimmedForAccountSetup)
        #else
        let name = displayName.trimmedForAccountSetup
        guard !name.isEmpty, isGmailEmailValid else {
            status = .failed(message: "Enter your name and a valid Google account email address.")
            return
        }
        let emailAddress = EmailAddress(email.trimmedForAccountSetup)
        #endif
        googleSignInGeneration += 1
        let generation = googleSignInGeneration
        let task = Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                self.gmailSignInState = .waitingForBrowser
                self.status = .idle
                let code = try await googleAuthorization(emailAddress.rawValue, .newSignIn)
                try Task.checkCancellation()
                guard self.googleSignInGeneration == generation else { return }
                self.gmailSignInState = .verifying
                self.status = .validating
                self.isSubmitting = true
                defer { self.isSubmitting = false }
                let result = try await self.setup.addGoogleAccount(
                    displayName: name, email: emailAddress, authorization: code
                ) { [weak self] progress in
                    await self?.receive(progress)
                }
                if self.googleSignInGeneration != generation || Task.isCancelled {
                    do {
                        try await Task {
                            try await self.setup.discardAddedGoogleAccount(accountID: result.account.id)
                        }.value
                    } catch {
                        // The old attempt may have published an account, but
                        // a newer setup now owns the form and route.
                        self.reconcileFailedGoogleCleanup(
                            accountID: result.account.id, expectedEmail: result.account.email,
                            currentAttempt: false, fallback: result.account)
                    }
                    return
                }
                self.account = result.account
                self.accounts = self.refreshedAccounts(fallback: result.account)
                self.advanceAccountConfigurationGeneration()
                self.lastConnectedEmail = result.account.email.rawValue
                self.lastSyncedMessageCount = result.syncedMessageCount
                self.lastSyncError = nil
                self.gmailAppPassword = ""
                self.refreshAccountAuthentications()
                self.gmailSignInState = .idle
                self.publishCompletedAdd(result.account.id)
                self.status = .connected(accountID: result.account.id.rawValue)
            } catch {
                if case GoogleAccountSetupError.cleanupFailed(let accountID) = error {
                    self.reconcileFailedGoogleCleanup(
                        accountID: accountID, expectedEmail: emailAddress,
                        currentAttempt: self.googleSignInGeneration == generation && !Task.isCancelled)
                    return
                }
                guard self.googleSignInGeneration == generation, !Task.isCancelled else { return }
                if Self.isSilentCancellation(error) {
                    self.gmailSignInState = .idle
                    self.status = .idle
                    return
                }
                let message = Self.googleSignInMessage(for: error, email: emailAddress.rawValue)
                self.gmailSignInState = .failed(message)
                self.status = .failed(message: message)
            }
        }
        googleSignInTask = task
        await task.value
        if googleSignInGeneration == generation { googleSignInTask = nil }
    }

    public func signInWithMicrosoft() async {
        guard !isMicrosoftSignInInProgress, !isSubmitting else { return }
        guard let microsoftAuthorization else {
            microsoftSignInState = .unavailable
            status = .failed(message: Self.microsoftSignInUnavailableMessage)
            return
        }
        let name = displayName.trimmedForAccountSetup
        guard !name.isEmpty, isGmailEmailValid else {
            status = .failed(message: "Enter your name and a valid Microsoft account email address.")
            return
        }
        let address = EmailAddress(email.trimmedForAccountSetup)
        microsoftSignInGeneration += 1
        let generation = microsoftSignInGeneration
        let task = Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                self.microsoftSignInState = .waitingForBrowser
                self.status = .idle
                let code = try await microsoftAuthorization(address.rawValue)
                try Task.checkCancellation()
                guard self.microsoftSignInGeneration == generation else { return }
                self.microsoftSignInState = .verifying
                self.status = .validating
                self.isSubmitting = true
                defer { self.isSubmitting = false }
                let result = try await self.setup.addMicrosoftAccount(
                    displayName: name, email: address, authorization: code
                ) { [weak self] progress in
                    guard let self, await self.microsoftSignInGeneration == generation else { return }
                    await self.receive(progress)
                }
                if self.microsoftSignInGeneration != generation || Task.isCancelled {
                    do {
                        try await Task { try await self.setup.discardAddedMicrosoftAccount(accountID: result.account.id) }.value
                    } catch {
                        self.reconcileFailedMicrosoftCleanup(
                            accountID: result.account.id, expectedEmail: address,
                            currentAttempt: false, fallback: result.account)
                    }
                    return
                }
                self.account = result.account
                self.accounts = self.refreshedAccounts(fallback: result.account)
                self.advanceAccountConfigurationGeneration()
                self.lastConnectedEmail = result.account.email.rawValue
                self.lastSyncedMessageCount = result.syncedMessageCount
                self.lastSyncError = nil
                self.refreshAccountAuthentications()
                self.microsoftSignInState = .idle
                self.publishCompletedAdd(result.account.id)
                self.status = .connected(accountID: result.account.id.rawValue)
            } catch {
                if case MicrosoftAccountSetupError.cleanupFailed(let accountID) = error {
                    self.reconcileFailedMicrosoftCleanup(
                        accountID: accountID, expectedEmail: address,
                        currentAttempt: self.microsoftSignInGeneration == generation && !Task.isCancelled)
                    return
                }
                guard self.microsoftSignInGeneration == generation, !Task.isCancelled else { return }
                let message = Self.microsoftSignInMessage(for: error)
                self.microsoftSignInState = .failed(message)
                self.status = .failed(message: message)
            }
        }
        microsoftSignInTask = task
        await task.value
        if microsoftSignInGeneration == generation { microsoftSignInTask = nil }
    }

    private func reconcileFailedMicrosoftCleanup(
        accountID: AccountID, expectedEmail: EmailAddress, currentAttempt: Bool,
        fallback: Account? = nil
    ) {
        let explanation = "Microsoft setup was interrupted. Check connected accounts before retrying."
        let persisted = try? accountsProvider?()
        let connected = persisted?.first(where: {
            $0.id == accountID && $0.email.rawValue.caseInsensitiveCompare(expectedEmail.rawValue) == .orderedSame
        }) ?? (persisted == nil ? fallback.flatMap {
            $0.id == accountID && $0.email.rawValue.caseInsensitiveCompare(expectedEmail.rawValue) == .orderedSame
                ? $0 : nil
        } : nil)
        guard let connected else {
            accountSettingsMessage = explanation
            accountSettingsSaveFailed = false
            microsoftSetupRecoveryMessage = explanation
            microsoftSetupRecoveryAccountID = nil
            if currentAttempt { status = .failed(message: explanation) }
            return
        }
        accounts = persisted ?? refreshedAccounts(fallback: connected)
        accountSettingsMessage = explanation
        accountSettingsSaveFailed = false
        microsoftSetupRecoveryMessage = explanation
        microsoftSetupRecoveryAccountID = connected.id
        if currentAttempt {
            account = connected
            refreshAccountAuthentications()
            publishCompletedAdd(connected.id)
            status = .connected(accountID: connected.id.rawValue)
        }
    }

    public func openRecoveredMicrosoftAccount() {
        guard let accountID = microsoftSetupRecoveryAccountID,
              accounts.contains(where: { $0.id == accountID }) else { return }
        selectAccount(id: accountID)
        microsoftSetupRecoveryMessage = nil
        microsoftSetupRecoveryAccountID = nil
        publishCompletedAdd(accountID)
    }

    private static func microsoftSignInMessage(for error: Error) -> String {
#if os(iOS)
        if let native = error as? IOSMailOAuthSession.Failure {
            switch native {
            case .cancelled, .denied: return "Microsoft sign-in was cancelled."
            case .busy: return "Microsoft sign-in is already open. Finish or cancel it first."
            case .cannotStart: return "Plainpost couldn't open Microsoft sign-in. Try again."
            case .invalidCallback: return MicrosoftSignInFailureCopy.unexpectedReturn
            case .invalidConfiguration: return microsoftSignInUnavailableMessage
            }
        }
#endif
        if let refused = error as? MicrosoftAuthorizationRefused { return MicrosoftSignInFailureCopy.message(for: refused) }
        if error is MicrosoftConsentBlocked { return MicrosoftSignInFailureCopy.organizationApproval }
        switch error {
        case MicrosoftOAuthError.notConfigured, AccountSetupHandlingError.unsupported,
             MicrosoftAccountSetupError.notConfigured: return microsoftSignInUnavailableMessage
        case MicrosoftOAuthError.identityMismatch: return "Sign in with the Microsoft account matching the entered email address."
        case MicrosoftOAuthError.scopeMissing: return "Allow Plainpost to access Microsoft Mail, then try again."
        case MicrosoftOAuthError.wrongAudience: return "This Microsoft account isn't supported by this app registration."
        case MicrosoftOAuthError.invalidGrant: return "Microsoft sign-in expired. Try again."
        case MicrosoftAccountSetupError.incompatibleMailbox(let service) where service == MicrosoftAccountSetupError.sendingService:
            return "This Microsoft account doesn't let mail apps send mail. If it's a work or school account, ask your administrator to allow Plainpost to send, then try again."
        case MicrosoftAccountSetupError.incompatibleMailbox(let service):
            return "Microsoft \(service) is disabled for this mailbox. Ask your Microsoft 365 administrator to enable it."
        case MicrosoftAccountSetupError.cleanupFailed:
            return "Microsoft setup was interrupted. Check connected accounts before retrying."
        case GmailOAuthAuthorizer.Error.denied, GmailOAuthAuthorizer.Error.cancelled:
            return "Microsoft sign-in was cancelled."
        case GmailOAuthAuthorizer.Error.busy:
            return "Microsoft sign-in is already open. Finish or cancel it first."
        case GmailOAuthAuthorizer.Error.timedOut:
            return "Microsoft sign-in timed out. Try again."
        case GmailOAuthAuthorizer.Error.cannotStart:
            return "Plainpost couldn't open Microsoft sign-in in your browser. Try again."
        case GmailOAuthAuthorizer.Error.invalidCallback:
            return MicrosoftSignInFailureCopy.unexpectedReturn
        case GmailOAuthAuthorizer.Error.invalidConfiguration:
            return microsoftSignInUnavailableMessage
        case is CancellationError: return "Microsoft sign-in was cancelled."
        default: return "Microsoft Mail setup failed. Check your connection and try again."
        }
    }

    private func reconcileFailedGoogleCleanup(
        accountID: AccountID, expectedEmail: EmailAddress, currentAttempt: Bool,
        fallback: Account? = nil
    ) {
        let explanation = "Gmail setup was interrupted, and Plainpost couldn't finish removing the account. Check connected accounts before retrying."
        let persisted = try? accountsProvider?()
        let connected = persisted?.first(where: {
            $0.id == accountID && $0.email.rawValue.caseInsensitiveCompare(expectedEmail.rawValue) == .orderedSame
        }) ?? (persisted == nil ? fallback.flatMap {
            $0.id == accountID && $0.email.rawValue.caseInsensitiveCompare(expectedEmail.rawValue) == .orderedSame
                ? $0 : nil
        } : nil)
        guard let connected else {
            accountSettingsMessage = explanation
            accountSettingsSaveFailed = false
            googleSetupRecoveryMessage = explanation
            googleSetupRecoveryAccountID = nil
            if currentAttempt { status = .failed(message: explanation) }
            return
        }
        accounts = persisted ?? refreshedAccounts(fallback: connected)
        accountSettingsMessage = explanation
        accountSettingsSaveFailed = false
        googleSetupRecoveryMessage = explanation
        googleSetupRecoveryAccountID = connected.id
        if currentAttempt {
            account = connected
            refreshAccountAuthentications()
            publishCompletedAdd(connected.id)
            status = .connected(accountID: connected.id.rawValue)
        }
    }

    public func openRecoveredGoogleAccount() {
        guard let accountID = googleSetupRecoveryAccountID,
              accounts.contains(where: { $0.id == accountID }) else { return }
        selectAccount(id: accountID)
        googleSetupRecoveryMessage = nil
        googleSetupRecoveryAccountID = nil
        publishCompletedAdd(accountID)
    }

    /// "Reauthorize Gmail": signs in with Google for an existing Gmail account
    /// and replaces its grant in the service. An App Password Gmail account
    /// becomes a Google sign-in account and its passwords are erased.
    public func reauthorizeGmail(accountID: AccountID) async {
        guard reauthorizingAccountID == nil,
              let target = accounts.first(where: { $0.id == accountID }) ?? (account?.id == accountID ? account : nil)
        else { return }
        guard let googleAuthorization else {
            gmailReauthorizationMessage = Self.googleSignInUnavailableMessage
            return
        }
        guard MailProviderProfile.gmail.matches(target) else {
            gmailReauthorizationMessage = "Only Gmail accounts can sign in with Google."
            return
        }
        gmailReauthorizationMessage = nil
        reauthorizingAccountID = accountID
        defer { reauthorizingAccountID = nil }
        do {
            let code = try await googleAuthorization(target.email.rawValue, .signInAgain)
            try await setup.reauthorizeGoogleAccount(
                accountID: accountID, email: target.email, authorization: code)
            refreshAccountAuthentications()
            await refreshSyncNodeSignIns()
            gmailReauthorizationMessage = "Gmail is signed in with Google."
        } catch {
            if Self.isSilentCancellation(error) { return }
            gmailReauthorizationMessage = Self.googleSignInMessage(for: error, email: target.email.rawValue)
        }
    }

    public func reauthorizeMicrosoft(accountID: AccountID) async {
        guard reauthorizingAccountID == nil,
              let target = accounts.first(where: { $0.id == accountID })
                ?? (account?.id == accountID ? account : nil),
              accountAuthentications[accountID]?.method == .microsoftOAuth
        else { return }
        guard let microsoftAuthorization else {
            microsoftReauthorizationMessage = Self.microsoftSignInUnavailableMessage
            return
        }
        microsoftReauthorizationMessage = nil
        reauthorizingAccountID = accountID
        defer { reauthorizingAccountID = nil }
        do {
            let code = try await microsoftAuthorization(target.email.rawValue)
            try await setup.reauthorizeMicrosoftAccount(
                accountID: accountID, email: target.email, authorization: code)
            refreshAccountAuthentications()
            microsoftReauthorizationMessage = "Microsoft Mail is signed in again."
        } catch {
            if Self.isSilentCancellation(error) { return }
            microsoftReauthorizationMessage = Self.microsoftSignInMessage(for: error)
        }
    }

    /// Cancels an in-flight Google sign-in (for example when the user goes
    /// Back); a late result is ignored.
    public func cancelGoogleSignIn() {
        guard let googleSignInTask else { return }
        googleSignInGeneration += 1
        googleSignInTask.cancel()
        self.googleSignInTask = nil
        isSubmitting = false
        gmailSignInState = isGoogleSignInAvailable ? .idle : .unavailable
        if case .validating = status { status = .idle }
    }

    public func cancelMicrosoftSignIn() {
        guard let microsoftSignInTask else { return }
        microsoftSignInGeneration += 1
        microsoftSignInTask.cancel()
        self.microsoftSignInTask = nil
        isSubmitting = false
        microsoftSignInState = isMicrosoftSignInAvailable ? .idle : .unavailable
        if case .validating = status { status = .idle }
    }

    public func refreshAccountAuthentications() {
        guard let accountAuthenticationProvider else { return }
        var summaries: [AccountID: AccountAuthenticationSummary] = [:]
        for candidate in accounts + [account].compactMap({ $0 }) {
            if let summary = try? accountAuthenticationProvider(candidate.id) {
                summaries[candidate.id] = summary
            }
        }
        accountAuthentications = summaries
    }

    /// Reads each Sync Node account's sign-in on this device again.
    public func refreshSyncNodeSignIns() async {
        guard let syncNodeSignInProvider else { return }
        var signIns: [AccountID: SyncNodeSignIn] = [:]
        for candidate in accounts + [account].compactMap({ $0 }) where signIns[candidate.id] == nil {
            if let signIn = await syncNodeSignInProvider(candidate.id) { signIns[candidate.id] = signIn }
        }
        if signIns != syncNodeSignIns { syncNodeSignIns = signIns }
    }

    private func refreshGmailAvailability() {
        if googleAuthorization == nil {
            gmailSignInState = .unavailable
        } else if gmailSignInState == .unavailable {
            gmailSignInState = .idle
        }
    }

    private static func isSilentCancellation(_ error: Error) -> Bool {
        if error is CancellationError { return true }
        return false
    }

    static func googleSignInMessage(for error: Error, email: String) -> String {
#if os(iOS)
        if let native = error as? IOSMailOAuthSession.Failure {
            switch native {
            case .cancelled, .denied: return "Google sign-in was cancelled."
            case .cannotStart: return "Plainpost couldn't open Google sign-in. Try again."
            case .invalidCallback: return "Google sign-in returned an unexpected response. Try again."
            case .invalidConfiguration: return googleSignInUnavailableMessage
            case .busy: return "Google sign-in is already open. Finish or cancel it first."
            }
        }
#endif
        switch error {
        case GoogleAccountSetupError.signedInAsDifferentAccount(let signedIn, let expected):
            return "You signed in to Google as \(signedIn), but this account is \(expected). Sign in with \(expected) to continue."
        case GoogleAccountSetupError.identityMismatch(let expected):
            return "You signed in to Google with a different account. Sign in with \(expected) to continue."
        case GoogleAccountSetupError.notGmailAccount:
            return "Only Gmail accounts can sign in with Google."
        case GoogleAccountSetupError.cleanupFailed:
            return "Gmail setup was interrupted, and Plainpost couldn't finish removing the account. Check connected accounts before retrying."
        case GmailOAuthAuthorizer.Error.denied, GmailOAuthAuthorizer.Error.cancelled:
            return "Google sign-in was cancelled."
        case GmailOAuthAuthorizer.Error.busy:
            return "Google sign-in is already open. Finish or cancel it first."
        case GmailOAuthAuthorizer.Error.timedOut:
            return "Google sign-in timed out. Try again."
        case GmailOAuthAuthorizer.Error.cannotStart:
            return "Plainpost couldn't open Google sign-in in your browser. Try again."
        case GmailOAuthAuthorizer.Error.invalidCallback:
            return "Google sign-in returned an unexpected response. Try again."
        case GmailOAuthAuthorizer.Error.invalidConfiguration, GoogleOAuthError.notConfigured,
             MailCredentialError.oauthNotConfigured, AccountSetupHandlingError.unsupported:
            return googleSignInUnavailableMessage
        case GoogleOAuthError.invalidResponse:
            return "Google didn't return a usable sign-in for Gmail. Try again."
        case GoogleOAuthError.scopeMissing:
            return "Google did not grant the Gmail scope Plainpost needs. Check the consent screen and OAuth app configuration."
        case GoogleOAuthError.gmailAPIUnavailable:
            return "The Gmail API is disabled for Plainpost's Google project. Enable it in Google Cloud, then try again."
        case GoogleOAuthError.gmailAccessDenied:
            return "Google refused Gmail access after sign-in. Check your Google account or Workspace app policy."
        case GoogleOAuthError.invalidGrant:
            return "Google sign-in expired before it finished. Try again."
        case GoogleOAuthError.unavailable:
            return "Plainpost couldn't reach Google. Check your connection and try again."
        default:
            return "Gmail setup failed. Check your connection and account details, then try again."
        }
    }

    public func clearProviderChoice() {
        cancelGoogleSignIn()
        cancelMicrosoftSignIn()
        selectedProvider = nil
        status = .idle
        gmailAppPassword = ""
        icloudAppPassword = ""
        appPassword = ""
        appPasswordSignInAddress = ""
        appPasswordGuide = nil
        imapPassword = ""
        smtpPassword = ""
    }

    public var hasConnectedAccount: Bool {
        account != nil
    }

    public var isAccountSaveDisabled: Bool {
        guard let account else { return true }
        guard let editedAccount = editedAccount(id: account.id) else { return true }
        return editedAccount == account
    }

    public func selectAccount(id: AccountID) {
        guard let selected = accounts.first(where: { $0.id == id }) else { return }
        load(selected)
    }

    public func reloadAccounts(selecting accountID: AccountID? = nil) {
        advanceAccountConfigurationGeneration()
        if let refreshed = try? accountsProvider?() {
            accounts = refreshed
        }
        refreshAccountAuthentications()
        let selected = accountID.flatMap { id in accounts.first { $0.id == id } }
            ?? account.flatMap { current in accounts.first { $0.id == current.id } }
            ?? accounts.first
        if let selected {
            load(selected)
        } else {
            loadNoAccount()
        }
    }

    public func deleteSelectedAccount() async {
        guard !isDeletingAccount,
              let accountID = account?.id,
              let accountDeleter
        else { return }
        accountDeletionMessage = nil
        isDeletingAccount = true
        defer { isDeletingAccount = false }
        do {
            try await accountDeleter(accountID)
            finishDeletion(of: accountID, cleanupPending: false)
        } catch where AccountDeletionOutcome.isCleanupPending(error) || AccountDeletionOutcome.isAlreadyRemoved(error) {
            // The Mac's service and the iPhone's store say it alike: the core purged the account's mail and only
            // the local cleanup after it is left, or the account is gone already.
            if AccountDeletionOutcome.isCleanupPending(error) {
                finishDeletion(of: accountID, cleanupPending: true)
            } else {
                // "Not found" is only gone when the list agrees; an account still listed wasn't removed.
                reloadAccounts()
                if accounts.contains(where: { $0.id == accountID }) {
                    accountDeletionMessageKind = .warning
                    accountDeletionMessage = AccountDeletionOutcome.failureMessage(for: error)
                } else if accounts.isEmpty {
                    lastAccountRemoved?()
                }
            }
        } catch {
            accountDeletionMessageKind = .warning
            accountDeletionMessage = AccountDeletionOutcome.failureMessage(for: error)
        }
    }

    /// The list without the removed account. A cleanup still pending says so: done when the account left the
    /// list, unfinished (Remove again, or the next launch finishes it) while its rows are still there.
    private func finishDeletion(of accountID: AccountID, cleanupPending: Bool) {
        reloadAccounts()
        if accounts.isEmpty { lastAccountRemoved?() }
        guard cleanupPending else { return }
        if accounts.contains(where: { $0.id == accountID }) {
            accountDeletionMessageKind = .warning
            accountDeletionMessage = AccountDeletionOutcome.unfinishedMessage
        } else {
            accountDeletionMessageKind = .success
            accountDeletionMessage = AccountDeletionOutcome.removedCleanupPendingMessage
        }
    }

    public func saveAccountSettings() async {
        guard let current = account,
              let edited = editedAccount(id: current.id)
        else {
            accountSettingsMessage = "Enter valid account and server details."
            accountSettingsSaveFailed = true
            return
        }

        do {
            try await accountSaver?(edited)
            account = edited
            lastConnectedEmail = edited.email.rawValue
            accounts = accounts.map { $0.id == edited.id ? edited : $0 }
            advanceAccountConfigurationGeneration()
            accountSettingsMessage = "Account settings saved."
            accountSettingsSaveFailed = false
        } catch {
            accountSettingsMessage = "Account settings could not be saved."
            accountSettingsSaveFailed = true
        }
    }

    /// Saves a new name for one account, whichever account is selected now, so an edit made on
    /// an account's page lands on that account even after another page took the selection.
    /// Leaves the shared, possibly half-edited server fields alone.
    public func saveDisplayName(_ name: String, accountID: AccountID) async {
        guard let current = accounts.first(where: { $0.id == accountID }) else { return }
        let trimmed = name.trimmedForAccountSetup
        guard !trimmed.isEmpty else {
            accountSettingsMessage = "Enter a name for this account."
            accountSettingsSaveFailed = true
            return
        }
        guard trimmed != current.displayName else { return }
        let edited = Account(
            id: current.id, displayName: trimmed,
            email: current.email, username: current.username, sentMailbox: current.sentMailbox,
            imapHost: current.imapHost, imapPort: current.imapPort,
            smtpHost: current.smtpHost, smtpPort: current.smtpPort)
        do {
            try await accountSaver?(edited)
            accounts = accounts.map { $0.id == edited.id ? edited : $0 }
            if account?.id == accountID {
                account = edited
                displayName = trimmed
            }
            advanceAccountConfigurationGeneration()
            accountSettingsMessage = nil
            accountSettingsSaveFailed = false
        } catch {
            accountSettingsMessage = "Account settings could not be saved."
            accountSettingsSaveFailed = true
        }
    }

    public var isSelectedAccountGmail: Bool {
        account.map(MailProviderProfile.gmail.matches) ?? false
    }

    public var isSelectedAccountICloud: Bool {
        account.map(MailProviderProfile.icloud.matches) ?? false
    }

    public var credentialReplacementHelp: String {
        if isSelectedAccountGoogleOAuth {
            return "This Gmail account is signed in with Google. Use an app password to keep it syncing."
        }
        if isSelectedAccountMicrosoftOAuth {
            return "This Microsoft Mail account signs in with Microsoft. Passwords aren't used."
        }
        if isSelectedAccountGmail {
            return "One 16-character Google App Password covers incoming and outgoing mail."
        }
        if isSelectedAccountICloud {
            return "One Apple app-specific password covers incoming and outgoing mail."
        }
        #if os(iOS)
        return "Passwords are stored only in this device's Keychain."
        #else
        return "Passwords are stored only in macOS Keychain."
        #endif
    }

    /// Gmail and iCloud use one app password for IMAP and SMTP, so the replacement form
    /// asks for it once (in `imapPassword`) and saves it to both.
    public var usesSharedAppPassword: Bool {
        isSelectedAccountGmail || isSelectedAccountICloud
    }

    public var isCredentialSaveDisabled: Bool {
        guard account != nil, !isSavingAccountCredentials,
              !isSelectedAccountGoogleOAuth, !isSelectedAccountMicrosoftOAuth else { return true }
        if isSelectedAccountGmail {
            return MailProviderProfile.gmail.normalizedAppPassword(imapPassword).count != 16
        }
        if isSelectedAccountICloud {
            return MailProviderProfile.icloud.normalizedAppPassword(imapPassword).isEmpty
        }
        return imapPassword.isEmpty || smtpPassword.isEmpty
    }

    /// Starts a fresh password change: no drafts, no message from the last one.
    public func resetCredentialReplacement() {
        guard !isSavingAccountCredentials else { return }
        imapPassword = ""
        smtpPassword = ""
        credentialSettingsMessage = nil
    }

    /// Saves the replacement password(s); `true` once they're saved for the account still selected.
    @discardableResult
    public func saveAccountPasswords() async -> Bool {
        guard !isSavingAccountCredentials, let account,
              !isSelectedAccountGoogleOAuth, !isSelectedAccountMicrosoftOAuth else { return false }
        let submittedAccountID = account.id
        let submittedIMAPDraft = imapPassword
        let submittedSMTPDraft = smtpPassword
        let submittedForGmail = MailProviderProfile.gmail.matches(account)
        let submittedForICloud = MailProviderProfile.icloud.matches(account)
        let submittedGeneration = accountConfigurationGeneration
        let replacement: (imap: String, smtp: String)
        if submittedForGmail {
            let imap = MailProviderProfile.gmail.normalizedAppPassword(submittedIMAPDraft)
            guard imap.count == 16 else {
                credentialSettingsMessageKind = .warning
                credentialSettingsMessage = "Enter the 16-character Google App Password."
                return false
            }
            replacement = (imap, imap)
        } else if submittedForICloud {
            let imap = MailProviderProfile.icloud.normalizedAppPassword(submittedIMAPDraft)
            guard !imap.isEmpty else {
                credentialSettingsMessageKind = .warning
                credentialSettingsMessage = "Enter the Apple app-specific password."
                return false
            }
            replacement = (imap, imap)
        } else {
            guard !isCredentialSaveDisabled else { return false }
            replacement = (submittedIMAPDraft, submittedSMTPDraft)
        }

        credentialSettingsMessage = nil
        isSavingAccountCredentials = true
        defer { isSavingAccountCredentials = false }
        do {
            try await accountCredentialSaver?(submittedAccountID, replacement.imap, replacement.smtp)
            guard isCurrentCredentialReplacement(
                accountID: submittedAccountID,
                imapDraft: submittedIMAPDraft,
                smtpDraft: submittedSMTPDraft,
                generation: submittedGeneration
            ) else { return false }
            imapPassword = ""
            smtpPassword = ""
            credentialSettingsMessageKind = .success
            credentialSettingsMessage = submittedForGmail || submittedForICloud
                ? "Password updated." : "Passwords updated."
            // Saving the password clears an account's "sign in again" state.
            refreshAccountAuthentications()
            return true
        } catch {
            guard isCurrentCredentialReplacement(
                accountID: submittedAccountID,
                imapDraft: submittedIMAPDraft,
                smtpDraft: submittedSMTPDraft,
                generation: submittedGeneration
            ) else { return false }
            credentialSettingsMessageKind = .warning
            credentialSettingsMessage = if submittedForGmail {
                "Check the 16-character Google App Password and try again."
            } else if submittedForICloud {
                "Check the Apple app-specific password and try again."
            } else {
                "Passwords could not be updated. Check both passwords and try again."
            }
            return false
        }
    }

    // MARK: Sign-in row and "Use an App Password"

    /// The selected account's Sign-in row (`AccountSignInPresenter`), both apps.
    /// The account page's sign-in-again section, for the selected account.
    public var selectedAccountReauthorization: AccountReauthorizationPresentation {
        AccountReauthorizationPresentation.presentation(
            needsPasswordAgain: selectedAccountNeedsPasswordAgain,
            isGoogleOAuth: isSelectedAccountGoogleOAuth,
            microsoftMessage: microsoftReauthorizationMessage,
            microsoftSignInAvailable: isMicrosoftSignInAvailable,
            isSigningIn: reauthorizingAccountID != nil)
    }

    public var selectedAccountSignIn: AccountSignInPresentation? {
        guard let account else { return nil }
        let summary = accountAuthentications[account.id]
            ?? AccountAuthenticationSummary(method: .password, state: .ready)
        return AccountSignInPresenter.presentation(
            provider: AccountSignInProvider.of(account, method: summary.method),
            method: summary.method, state: summary.state,
            microsoftSignInAvailable: isMicrosoftSignInAvailable,
            isSigningIn: reauthorizingAccountID == account.id)
    }

    /// A Gmail account signed in with Google can switch to a Google app password (SPEC-H §8.1).
    public var canSwitchSelectedAccountToAppPassword: Bool {
        isSelectedAccountGoogleOAuth && isSelectedAccountGmail
    }

    public var isAppPasswordSwitchDisabled: Bool {
        !canSwitchSelectedAccountToAppPassword || isSavingAccountCredentials
            || !MailProviderProfile.gmail.isValidAppPassword(imapPassword)
    }

    /// "Use an App Password": the app password typed in `imapPassword` replaces the account's Google sign-in. The
    /// service checks it on IMAP and SMTP before anything changes; `true` once the account switched and is still the
    /// one selected.
    @discardableResult
    public func switchSelectedAccountToAppPassword() async -> Bool {
        guard !isSavingAccountCredentials, let account, canSwitchSelectedAccountToAppPassword else { return false }
        let submittedAccountID = account.id
        let submittedIMAPDraft = imapPassword
        let submittedSMTPDraft = smtpPassword
        let submittedGeneration = accountConfigurationGeneration
        guard MailProviderProfile.gmail.isValidAppPassword(submittedIMAPDraft) else {
            credentialSettingsMessageKind = .warning
            credentialSettingsMessage = "Enter the 16-character Google App Password."
            return false
        }
        credentialSettingsMessage = nil
        isSavingAccountCredentials = true
        defer { isSavingAccountCredentials = false }
        let isCurrent = { [unowned self] in
            isCurrentCredentialReplacement(
                accountID: submittedAccountID, imapDraft: submittedIMAPDraft, smtpDraft: submittedSMTPDraft,
                generation: submittedGeneration)
        }
        do {
            try await setup.switchGoogleAccountToAppPassword(
                accountID: submittedAccountID,
                appPassword: MailProviderProfile.gmail.normalizedAppPassword(submittedIMAPDraft))
            // The account changed whichever page shows now.
            refreshAccountAuthentications()
            guard isCurrent() else { return false }
            imapPassword = ""
            smtpPassword = ""
            gmailReauthorizationMessage = nil
            credentialSettingsMessageKind = .success
            credentialSettingsMessage = AccountSignInPresenter.switchedMessage
            return true
        } catch {
            guard isCurrent() else { return false }
            if Self.isSilentCancellation(error) { return false }
            credentialSettingsMessageKind = .warning
            credentialSettingsMessage = AccountSignInPresenter.switchFailureMessage(for: error)
            return false
        }
    }

    private func isCurrentCredentialReplacement(
        accountID: AccountID,
        imapDraft: String,
        smtpDraft: String,
        generation: UInt64
    ) -> Bool {
        accountConfigurationGeneration == generation
            && account?.id == accountID
            && imapPassword == imapDraft
            && smtpPassword == smtpDraft
    }

    private func advanceAccountConfigurationGeneration() {
        accountConfigurationGeneration += 1
    }

    public func makeAdditionalAccountViewModel() -> AccountSetupViewModel {
        AccountSetupViewModel(
            setup: setup,
            accountsProvider: accountsProvider,
            accountSaver: accountSaver,
            accountCredentialSaver: accountCredentialSaver,
            accountDeleter: accountDeleter,
            syncPreferencesProvider: syncPreferencesProvider,
            syncPreferencesSaver: syncPreferencesSaver,
            mailboxPreferencesProvider: mailboxPreferencesProvider,
            mailboxPathsProvider: mailboxPathsProvider,
            mailboxPreferenceSaver: mailboxPreferenceSaver,
            preferenceSyncStarter: preferenceSyncStarter,
            accountMailboxStatusProvider: accountMailboxStatusProvider,
            googleAuthorization: googleAuthorization,
            microsoftAuthorization: microsoftAuthorization,
            accountAuthenticationProvider: accountAuthenticationProvider,
            syncNodeSignInProvider: syncNodeSignInProvider,
            onCompletedAdd: { [weak self] accountID in self?.publishCompletedAdd(accountID) }
        )
    }

    private func publishCompletedAdd(_ accountID: AccountID) {
        completedAddEvent = AccountSetupCompletedAddEvent(accountID: accountID)
        onCompletedAdd(accountID)
    }

    public func resetForNewAccount() {
        cancelGoogleSignIn()
        cancelMicrosoftSignIn()
        advanceAccountConfigurationGeneration()
        selectedProvider = nil
        displayName = ""
        email = ""
        imapHost = ""
        imapPort = "993"
        smtpHost = ""
        smtpPort = "587"
        username = ""
        imapPassword = ""
        smtpPassword = ""
        gmailAppPassword = ""
        icloudAppPassword = ""
        appPassword = ""
        appPasswordSignInAddress = ""
        appPasswordGuide = nil
        account = nil
        status = .idle
        lastConnectedEmail = nil
        lastSyncedMessageCount = nil
        lastSyncError = nil
        accountSettingsMessage = nil
        accountSettingsSaveFailed = false
        credentialSettingsMessage = nil
    }

    public var syncStatusMessage: String { syncStatusMessage(now: Date()) }

    func syncStatusMessage(now: Date) -> String {
        var progress: IMAPSyncProgress?
        if case .syncing(let current) = status { progress = current }
        return DirectAccountSyncStatus.text(
            lastSyncError: lastSyncErrorIsHostPass ? nil : lastSyncError,
            hostPassError: lastSyncErrorIsHostPass ? lastSyncError : nil,
            health: syncHealth,
            accountTitle: account.map { $0.displayName.isEmpty ? $0.email.rawValue : $0.displayName },
            progress: progress,
            mailboxStatuses: mailboxSyncStatuses.filter { $0.accountID == account?.id },
            syncedThisSession: lastSyncedMessageCount != nil,
            now: now
        )
    }

    nonisolated static func syncProgressMessage(_ progress: IMAPSyncProgress) -> String {
        switch progress {
        case .connecting:
            return "Connecting…"
        case .discoveringMailboxes, .discoveringMessages:
            return "Checking for mail…"
        case .downloading(let completed, let total):
            return total == 0 ? "No messages yet" : "Downloading \(completed.formatted()) of \(total.formatted()) messages"
        case .syncingMailbox(_, _, let completed, let total):
            return total == 0 ? "Downloading" : "Downloading \(completed.formatted()) of \(total.formatted()) messages"
        }
    }

    public var syncStatusValue: String {
        if isSyncing {
            return "Syncing"
        }
        if lastSyncError != nil {
            return "Needs attention"
        }
        if let lastSyncedMessageCount {
            return "\(lastSyncedMessageCount) synced"
        }
        return "Not synced"
    }

    public func syncInbox() async {
        guard let account, !isSyncing else {
            return
        }

        isSyncing = true
        lastSyncError = nil
        status = .syncing(progress: .connecting)
        defer { isSyncing = false }

        do {
            let result = try await setup.syncInbox(for: account) { [weak self] progress in
                await self?.receive(.syncingInbox(progress))
            }
            lastSyncedMessageCount = result.syncedMessageCount
            mailboxSyncStatuses = (try? accountMailboxStatusProvider?(account.id))
                ?? (try? mailboxStatusProvider?())
                ?? mailboxSyncStatuses
            status = .connected(accountID: account.id.rawValue)
        } catch {
            lastSyncError = Self.inboxSyncFailedMessage
            status = .connected(accountID: account.id.rawValue)
        }
    }

    public func saveSyncPreferences() {
        updateSyncPreferences(
            downloadCompleteHistory: downloadCompleteHistory,
            recentMessageLimit: recentMessageLimit,
            realTimeMonitoringEnabled: realTimeMonitoringEnabled,
            keepDays: keepDays
        )
    }

    public func updateSyncPreferences(
        downloadCompleteHistory: Bool,
        recentMessageLimit: Int,
        realTimeMonitoringEnabled: Bool,
        keepDays: Int? = nil
    ) {
        let previous = (
            self.downloadCompleteHistory,
            self.recentMessageLimit,
            self.realTimeMonitoringEnabled,
            self.keepDays
        )
        self.downloadCompleteHistory = downloadCompleteHistory
        self.recentMessageLimit = recentMessageLimit
        self.realTimeMonitoringEnabled = realTimeMonitoringEnabled
        self.keepDays = keepDays
        do {
            try saveCurrentSyncPreferences()
            lastSyncError = nil
            if let account {
                let before = MailSyncPreferences(
                    accountID: account.id, downloadCompleteHistory: previous.0,
                    recentMessageLimit: previous.1, realTimeMonitoringEnabled: previous.2, keepDays: previous.3
                )
                let after = MailSyncPreferences(
                    accountID: account.id, downloadCompleteHistory: self.downloadCompleteHistory,
                    recentMessageLimit: self.recentMessageLimit, realTimeMonitoringEnabled: self.realTimeMonitoringEnabled,
                    keepDays: self.keepDays
                )
                startPreferenceSync(SyncPreferenceSync.after(saving: after, over: before), accountID: account.id)
            }
        } catch {
            (
                self.downloadCompleteHistory,
                self.recentMessageLimit,
                self.realTimeMonitoringEnabled,
                self.keepDays
            ) = previous
            lastSyncError = "Sync preferences could not be saved."
        }
    }

    private func saveCurrentSyncPreferences() throws {
        guard let account else { return }
        let preferences = MailSyncPreferences(
            accountID: account.id,
            downloadCompleteHistory: downloadCompleteHistory,
            recentMessageLimit: recentMessageLimit,
            realTimeMonitoringEnabled: realTimeMonitoringEnabled,
            keepDays: keepDays
        )
        try syncPreferencesSaver?(preferences)
        recentMessageLimit = preferences.recentMessageLimit
        keepDays = preferences.keepDays
    }

    /// Publishes only a change: an unchanged read leaves every view observing this model alone,
    /// so a page that re-reads on a timer or a store signal can't re-render itself into another read.
    public func refreshMailboxSyncStatuses() {
        guard let account else { return }
        let latest = (try? accountMailboxStatusProvider?(account.id))
            ?? (try? mailboxStatusProvider?())
            ?? mailboxSyncStatuses
        if latest != mailboxSyncStatuses { mailboxSyncStatuses = latest }
        let health = accountSyncHealthProvider?(account.id)
        if health != syncHealth { syncHealth = health }
    }

    public var availableMailboxPaths: [String] {
        mailboxModes.keys.sorted { $0.localizedCaseInsensitiveCompare($1) == .orderedAscending }
    }

    public func isMailboxSelected(_ path: String) -> Bool {
        mailboxModes[path] != .off
    }

    public func isMailboxSyncDisabled(path: String) -> Bool {
        mailboxModes[path] == .off
    }

    public func enableMailboxSync(path: String) async {
        guard let account, mailboxModes[path] == .off else { return }
        let preference = MailboxSyncPreference(
            accountID: account.id,
            mailboxPath: path,
            mode: .recent
        )
        do {
            try mailboxPreferenceSaver?(preference)
            mailboxModes[path] = .recent
            lastSyncError = nil
            await syncInbox()
        } catch {
            lastSyncError = "Mailbox sync could not be enabled."
        }
    }

    public func setMailboxSelected(_ selected: Bool, path: String) {
        guard let account else { return }
        let previousMode = mailboxModes[path] ?? .off
        let requestedMode: MailboxSyncMode = selected
            ? (downloadCompleteHistory ? .complete : .recent)
            : .off
        mailboxModes[path] = requestedMode
        do {
            let preference = MailboxSyncPreference(accountID: account.id, mailboxPath: path, mode: requestedMode)
            try mailboxPreferenceSaver?(preference)
            lastSyncError = nil
            startPreferenceSync(SyncPreferenceSync.after(saving: preference, over: previousMode), accountID: account.id)
        } catch {
            mailboxModes[path] = previousMode
            lastSyncError = "Mailbox selection could not be saved."
        }
    }

    /// Starts `sync` once the save went through. A failed sync shows as the account's sync
    /// state, like any other pass; the saved preference stands.
    private func startPreferenceSync(_ sync: SyncPreferenceSync?, accountID: AccountID) {
        guard let sync, let preferenceSyncStarter else { return }
        preferenceSyncTask = Task { [weak self] in
            do { try await preferenceSyncStarter(accountID, sync) } catch {}
            self?.refreshMailboxSyncStatuses()
        }
    }

    private func receive(_ progress: AccountSetupProgress) {
        switch progress {
        case .verifyingIMAP, .verifyingSMTP:
            status = .validating
        case .syncingInbox(let syncProgress):
            status = .syncing(progress: syncProgress)
        }
    }

    private func submit(
        _ request: AccountSetupRequest,
        provider: MailProviderKind?
    ) async throws {
        // One add at a time: a second Connect while one runs does nothing.
        guard !isSubmitting else { return }
        status = .validating
        isSubmitting = true
        defer { isSubmitting = false }

        do {
            let result = try await setup.addAccount(request) { [weak self] progress in
                await self?.receive(progress)
            }
            account = result.account
            accounts = refreshedAccounts(fallback: result.account)
            advanceAccountConfigurationGeneration()
            lastConnectedEmail = result.account.email.rawValue
            lastSyncedMessageCount = result.syncedMessageCount
            lastSyncError = nil
            imapPassword = ""
            smtpPassword = ""
            gmailAppPassword = ""
            icloudAppPassword = ""
            appPassword = ""
            publishCompletedAdd(result.account.id)
            status = .connected(accountID: result.account.id.rawValue)
        } catch {
            let failureMessage: String
            switch provider {
            case .gmail:
                failureMessage = "Gmail setup failed. Check your connection and account details, then try again."
            case .microsoft:
                failureMessage = "Microsoft Mail setup failed. Check your connection and try again."
            case .icloud:
                failureMessage = "iCloud setup failed. Check your app-specific password and connection, then try again."
            case .yahoo:
                failureMessage = "Yahoo setup failed. Check your app password and connection, then try again."
            case .aol:
                failureMessage = "AOL setup failed. Check your app password and connection, then try again."
            case .fastmail:
                failureMessage = "Fastmail setup failed. Check your app password and connection, then try again."
            case .other, nil:
                failureMessage = "Account verification failed."
            }
            #if DEBUG
            // The cause, for a simulator run's log (`log show`); the UI shows only the summary.
            NSLog("Mail account setup failed: %@", String(describing: error))
            #endif
            status = .failed(message: failureMessage)
            throw error
        }
    }

    private func refreshedAccounts(fallback: Account) -> [Account] {
        if let refreshed = try? accountsProvider?() {
            return refreshed
        }
        var merged = accounts.filter { $0.id != fallback.id }
        merged.append(fallback)
        return merged.sorted { $0.email.rawValue.localizedCaseInsensitiveCompare($1.email.rawValue) == .orderedAscending }
    }

    private func editedAccount(id: AccountID) -> Account? {
        if isSelectedAccountOAuth {
            guard let current = account, current.id == id,
                  !displayName.trimmedForAccountSetup.isEmpty else { return nil }
            return Account(
                id: current.id, displayName: displayName.trimmedForAccountSetup,
                email: current.email, username: current.username, sentMailbox: current.sentMailbox,
                imapHost: current.imapHost, imapPort: current.imapPort,
                smtpHost: current.smtpHost, smtpPort: current.smtpPort)
        }
        guard let imapPort = UInt16(imapPort.trimmedForAccountSetup),
              let smtpPort = Int(smtpPort.trimmedForAccountSetup),
              (1...65535).contains(smtpPort),
              !displayName.trimmedForAccountSetup.isEmpty,
              !email.trimmedForAccountSetup.isEmpty,
              !username.trimmedForAccountSetup.isEmpty,
              !imapHost.trimmedForAccountSetup.isEmpty,
              !smtpHost.trimmedForAccountSetup.isEmpty
        else { return nil }

        return Account(
            id: id,
            displayName: displayName.trimmedForAccountSetup,
            email: EmailAddress(email.trimmedForAccountSetup),
            username: username.trimmedForAccountSetup,
            sentMailbox: account?.sentMailbox,
            imapHost: imapHost.trimmedForAccountSetup,
            imapPort: imapPort,
            smtpHost: smtpHost.trimmedForAccountSetup,
            smtpPort: smtpPort
        )
    }

    private func load(_ selected: Account) {
        advanceAccountConfigurationGeneration()
        account = selected
        gmailReauthorizationMessage = nil
        microsoftReauthorizationMessage = nil
        displayName = selected.displayName
        email = selected.email.rawValue
        username = selected.username
        imapHost = selected.imapHost
        imapPort = String(selected.imapPort)
        smtpHost = selected.smtpHost
        smtpPort = String(selected.smtpPort)
        imapPassword = ""
        smtpPassword = ""
        lastConnectedEmail = selected.email.rawValue
        lastSyncedMessageCount = nil
        lastSyncError = nil
        status = .connected(accountID: selected.id.rawValue)
        accountSettingsMessage = nil
        accountSettingsSaveFailed = false
        credentialSettingsMessage = nil

        let preferences: MailSyncPreferences?
        if let syncPreferencesProvider {
            preferences = try? syncPreferencesProvider(selected.id)
        } else {
            preferences = nil
        }
        downloadCompleteHistory = preferences?.downloadCompleteHistory ?? false
        recentMessageLimit = preferences?.recentMessageLimit ?? 100
        keepDays = preferences?.keepDays
        realTimeMonitoringEnabled = preferences?.realTimeMonitoringEnabled ?? true

        let mailboxPreferences = (try? mailboxPreferencesProvider?(selected.id)) ?? []
        let paths = (try? mailboxPathsProvider?(selected.id)) ?? ["INBOX"]
        mailboxModes = MailboxSyncSelection.effectiveModes(
            availableMailboxPaths: paths,
            preferences: mailboxPreferences
        )
        mailboxSyncStatuses = (try? accountMailboxStatusProvider?(selected.id)) ?? []
    }

    private func loadNoAccount() {
        advanceAccountConfigurationGeneration()
        selectedProvider = nil
        displayName = ""
        email = ""
        imapHost = ""
        imapPort = "993"
        smtpHost = ""
        smtpPort = "587"
        username = ""
        imapPassword = ""
        smtpPassword = ""
        gmailAppPassword = ""
        icloudAppPassword = ""
        account = nil
        accounts = []
        status = .idle
        lastConnectedEmail = nil
        lastSyncedMessageCount = nil
        lastSyncError = nil
        accountSettingsMessage = nil
        accountSettingsSaveFailed = false
        credentialSettingsMessage = nil
        downloadCompleteHistory = false
        recentMessageLimit = 100
        keepDays = nil
        realTimeMonitoringEnabled = true
        mailboxModes = [:]
        mailboxSyncStatuses = []
    }

    public static func preview() -> AccountSetupViewModel {
        return AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            displayName: "Personal",
            email: "me@example.com",
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com",
            username: "me@example.com"
        )
    }

    public static func connectedPreview() -> AccountSetupViewModel {
        let account = Account(
            id: AccountID("acc_preview"),
            displayName: "Personal",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            imapPort: 993,
            smtpHost: "smtp.example.com",
            smtpPort: 587
        )
        return AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            displayName: "Personal",
            email: "me@example.com",
            imapHost: "imap.example.com",
            imapPort: "993",
            smtpHost: "smtp.example.com",
            smtpPort: "587",
            username: "me@example.com",
            status: .connected(accountID: "acc_preview"),
            lastConnectedEmail: "me@example.com",
            account: account,
            lastSyncedMessageCount: 128
        )
    }

    /// Preview-only Google authorization that never opens a browser.
    private static let previewGoogleAuthorization: @MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode = { _, _ in
        throw CancellationError()
    }

    public static func gmailRecoveryPreview() -> AccountSetupViewModel {
        let account = MailProviderProfile.gmail.makeGoogleAccount(
            displayName: "Personal Gmail", email: EmailAddress("alex@gmail.com"))
        let model = AccountSetupViewModel(
            setup: PreviewAccountSetupService(), accounts: [account],
            googleAuthorization: previewGoogleAuthorization)
        model.googleSetupRecoveryMessage = "Gmail setup was interrupted. Check the connected account before retrying."
        model.googleSetupRecoveryAccountID = account.id
        return model
    }

    public static func otherPreview() -> AccountSetupViewModel {
        AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            selectedProvider: .other,
            displayName: "Personal",
            email: "me@example.com",
            imapHost: "imap.example.com",
            imapPort: "993",
            smtpHost: "smtp.example.com",
            smtpPort: "587",
            username: "me@example.com"
        )
    }

    public static func gmailEmptyPreview() -> AccountSetupViewModel {
        AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            selectedProvider: .gmail,
            googleAuthorization: previewGoogleAuthorization
        )
    }

    public static func gmailFailurePreview() -> AccountSetupViewModel {
        let message = googleSignInMessage(
            for: GoogleAccountSetupError.signedInAsDifferentAccount(
                signedIn: "alex.work@gmail.com", expected: "alex@gmail.com"),
            email: "alex@gmail.com"
        )
        let viewModel = AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            selectedProvider: .gmail,
            displayName: "Personal Gmail",
            email: "alex@gmail.com",
            status: .failed(message: message),
            googleAuthorization: previewGoogleAuthorization
        )
        viewModel.gmailSignInState = .failed(message)
        return viewModel
    }

    /// A connected Gmail account whose Google grant needs reauthorization.
    public static func gmailReauthorizationPreview() -> AccountSetupViewModel {
        let account = MailProviderProfile.gmail.makeGoogleAccount(
            displayName: "Personal Gmail", email: EmailAddress("alex@gmail.com"))
        return AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            displayName: account.displayName,
            email: account.email.rawValue,
            imapHost: account.imapHost,
            imapPort: String(account.imapPort),
            smtpHost: account.smtpHost,
            smtpPort: String(account.smtpPort),
            username: account.username,
            status: .connected(accountID: account.id.rawValue),
            lastConnectedEmail: account.email.rawValue,
            account: account,
            lastSyncedMessageCount: 128,
            googleAuthorization: previewGoogleAuthorization,
            accountAuthenticationProvider: { _ in
                AccountAuthenticationSummary(method: .googleOAuth, state: .reauthorizationRequired)
            }
        )
    }

    public static func gmailPartialPasswordPreview() -> AccountSetupViewModel {
        AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            selectedProvider: .gmail,
            displayName: "Personal Gmail",
            email: "alex@gmail.com",
            gmailAppPassword: "abcdefgh"
        )
    }

    public static func gmailConnectingPreview() -> AccountSetupViewModel {
        let viewModel = AccountSetupViewModel(
            setup: PreviewAccountSetupService(),
            selectedProvider: .gmail,
            displayName: "Personal Gmail",
            email: "alex@gmail.com",
            status: .validating,
            googleAuthorization: previewGoogleAuthorization
        )
        viewModel.gmailSignInState = .verifying
        viewModel.isSubmitting = true
        return viewModel
    }
}

private struct PreviewAccountSetupService: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        AccountSetupResult(
            account: Account(
                id: AccountID("acc_preview"),
                displayName: request.displayName,
                email: request.email,
                imapHost: request.imapHost,
                imapPort: request.imapPort,
                smtpHost: request.smtpHost,
                smtpPort: request.smtpPort
            ),
            imapVerified: true,
            smtpVerified: true
        )
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}

private extension String {
    var trimmedForAccountSetup: String {
        trimmingCharacters(in: .whitespacesAndNewlines)
    }
}

/// A Sync Node account's sign-in on this device: with it, the device keeps the account
/// syncing while the Node is away.
public enum SyncNodeSignIn: Equatable, Sendable {
    /// The account's provider sign-in is on this device.
    case signedIn
    /// No sign-in on this device can be added for this account yet.
    case unavailable
}
