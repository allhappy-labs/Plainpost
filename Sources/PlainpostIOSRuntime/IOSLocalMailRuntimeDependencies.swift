import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostLocalServer
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostUI

/// Device-local dependencies for a Direct mail account. The same vault owns
/// setup, sync, sending and semantic account deletion.
public struct IOSLocalMailRuntimeDependencies: PlainpostAppRuntimeDependencyProviding {
    private let credentials: any CredentialVault
    private let googleClient: GoogleOAuthPublicClient?
    private let googleTokens: GoogleOAuthTokenClient?
    private let microsoftClient: MicrosoftOAuthPublicClient?
    private let microsoftTokens: MicrosoftMailOAuthProvider?
    private let smtpClientFactory: @Sendable (String, Int) -> SMTPClientProtocol
    public let deviceNodeMail: (any DeviceNodeMailBridging)?
    /// The Node mail writer a test double injects: see `nodeMailStoreWriter(store:)`. The app never sets it.
    let nodeMailWriter: (@Sendable (SQLiteMailStore) -> any NodeHostMailWriting)?
    /// The phone's core engine, when its mail runs there.
    let coreMail: IOSCoreMailEngine?
    public let nodeAppSender: (any NodeSessionRequestSending)?
    /// The core's Node client (P6-h1: `IOSCoreNodeClient.handle`, over the phone's writer core); the launch model
    /// builds `deviceNodeMail` over it (`NodeClientBridgeFactory.bridge`).
    public let nodeClient: NodeClientHandle?
    /// The Go core's rule evaluator (PlainpostCoreBridge), injected by the app: the runtimes and
    /// rule processors this makes evaluate rules with it.
    public let mailRuleEvaluator: (any MailRuleEvaluating)?
    /// The phone's writer core as its mail engine (P4-f1): sync, the mail actions, drafts and
    /// sends. Nil means the core didn't open: there is no mail engine ("Mail can't start").
    public let deviceMailEngine: (any DeviceMailEngine)?

    public init(credentials: IOSDeviceCredentialVault, googleClient: GoogleOAuthPublicClient? = nil,
                microsoftClient: MicrosoftOAuthPublicClient? = nil,
                deviceNodeMail: (any DeviceNodeMailBridging)? = nil,
                nodeAppSender: (any NodeSessionRequestSending)? = nil,
                mailRuleEvaluator: (any MailRuleEvaluating)? = nil,
                coreMail: IOSCoreMailEngine? = nil) {
        self.init(credentials: credentials as any CredentialVault, googleClient: googleClient,
                  microsoftClient: microsoftClient, deviceNodeMail: deviceNodeMail, nodeAppSender: nodeAppSender,
                  mailRuleEvaluator: mailRuleEvaluator, coreMail: coreMail, nodeMailWriter: nil)
    }

    /// Allows the assembly contract to be exercised without a live Keychain
    /// or network transport.
    ///
    /// `providerTransport` is the phone's writer core (installed at launch by
    /// `PlainpostCoreRuntime.startOrPauseRules`): the Google and Microsoft token, profile and
    /// Graph calls go through it, and so does SMTP unless `smtpClientFactory` says otherwise.
    public init(
        credentials: any CredentialVault,
        googleClient: GoogleOAuthPublicClient? = nil,
        microsoftClient: MicrosoftOAuthPublicClient? = nil,
        providerTransport: any ProviderTransport = ProcessProviderTransport(),
        smtpClientFactory: (@Sendable (String, Int) -> SMTPClientProtocol)? = nil,
        deviceNodeMail: (any DeviceNodeMailBridging)? = nil,
        nodeAppSender: (any NodeSessionRequestSending)? = nil,
        nodeClient: NodeClientHandle? = nil,
        mailRuleEvaluator: (any MailRuleEvaluating)? = nil,
        coreMail: IOSCoreMailEngine? = nil,
        nodeMailWriter: (@Sendable (SQLiteMailStore) -> any NodeHostMailWriting)? = nil
    ) {
        self.nodeClient = nodeClient
        self.nodeMailWriter = nodeMailWriter
        self.mailRuleEvaluator = mailRuleEvaluator
        self.coreMail = coreMail
        self.deviceMailEngine = coreMail
        self.deviceNodeMail = deviceNodeMail
        self.nodeAppSender = nodeAppSender
        self.credentials = credentials
        self.googleClient = googleClient
        self.googleTokens = googleClient.map { GoogleOAuthTokenClient(client: $0, transport: providerTransport) }
        self.microsoftClient = microsoftClient
        self.microsoftTokens = microsoftClient.map { MicrosoftMailOAuthProvider(client: $0, transport: providerTransport) }
        self.smtpClientFactory = smtpClientFactory ?? {
            MailTransportClientFactory.smtpClient(host: $0, port: $1, transport: providerTransport)
        }
    }

    public func makeDirectComposerSender(store: SQLiteMailStore) throws -> any DirectComposerSending {
        IOSDirectComposerSender(store: store, coreMail: coreMail)
    }

    public func makeOperationRuntime(
        store: SQLiteMailStore,
        allowedJobKinds: Set<PlainpostOperationKind>
    ) -> LocalOperationRuntime {
        let runtime = LocalOperationRuntime(
            store: store, credentials: credentials,
            allowedJobKinds: allowedJobKinds.subtracting([.approvedDelivery]),
            requireExplicitDirectSource: true
        )
        runtime.mailRuleEvaluator = mailRuleEvaluator
        return runtime
    }

    /// Setup's IMAP check through the core, when mail runs there.
    private var imapVerifier: AccountSetupIMAPVerifier? {
        guard let coreMail else { return nil }
        let verifier: AccountSetupIMAPVerifier = { host, port, username, authentication in
            try await coreMail.verifyIMAP(host: host, port: port, username: username, authentication: authentication)
        }
        return verifier
    }

    public func makeAccountSetupHandler(
        store: SQLiteMailStore,
        inboxSyncOrchestrator: any AccountInboxSyncOrchestrating
    ) -> any AccountSetupHandling {
        let service = AccountSetupService(
            store: store, credentials: credentials,
            inboxSyncOrchestrator: inboxSyncOrchestrator,
            smtpClientFactory: smtpClientFactory,
            googleOAuthTokens: googleTokens,
            microsoftOAuth: microsoftTokens,
            publishDirectMailSource: true,
            imapVerifier: imapVerifier
        )
        // The pass after a switch to an app password runs on its own; the switch has finished.
        var syncAfterSwitch: (@Sendable (AccountID) async -> Void)?
        if let coreMail {
            syncAfterSwitch = { @Sendable accountID in
                Task { try? await coreMail.syncNow(accountID: accountID, background: false) }
            }
        }
        return IOSDirectGoogleAccountSetupHandler(service: service, tokens: googleTokens, syncAfterSwitch: syncAfterSwitch)
    }

    @MainActor public func makeGoogleAuthorization() -> (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)? {
#if os(iOS)
        guard let googleClient else { return nil }
        return { loginHint, consent in
            try await IOSMailOAuthSession().authorize(client: googleClient, loginHint: loginHint, consent: consent)
        }
#else
        return nil
#endif
    }

    @MainActor public func makeMicrosoftAuthorization() -> (@MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode)? {
#if os(iOS)
        guard let microsoftClient else { return nil }
        return { loginHint in
            try await IOSMailOAuthSession().authorize(client: microsoftClient, loginHint: loginHint)
        }
#else
        return nil
#endif
    }

    /// New passwords from the account settings: the core's `UpdateAccount` (CR-6), as the Mac service's.
    public func saveAccountCredentials(
        accountID: AccountID,
        imapPassword: String,
        smtpPassword: String,
        store: SQLiteMailStore
    ) async throws {
        try await AccountSetupService.replaceCredentials(
            accountID: accountID, imapPassword: imapPassword, smtpPassword: smtpPassword, store: store)
    }

    public func makeInboxMailActionHandler(store: SQLiteMailStore) -> any InboxMailActionHandling {
        IOSDirectInboxActionHandler(store: store, coreMail: coreMail)
    }

    public func deleteLocalAccount(accountID: AccountID, store: SQLiteMailStore) async throws {
        let source = try store.mailSource(accountID: accountID)
        if source.kind == .nodeBacked {
            // Only this device's mirror goes; the account stays on the Sync Node.
            try await store.deleteNodeBackedAccountData(
                accountID: accountID, expectedSourceGeneration: source.generation, credentials: credentials
            )
            return
        }
        try store.requireDirectMailSource(accountID: accountID)
        let generation = try store.mailSource(accountID: accountID).generation
        try await store.deleteDirectAccountData(
            accountID: accountID, expectedSourceGeneration: generation,
            credentials: credentials
        )
    }

    /// The core resumes a deletion it recorded at its open; the app DB's part of any account the registry dropped is
    /// `AccountJanitor`'s (CR-10).
    public func recoverPendingLocalAccountDeletions(store: SQLiteMailStore) async throws {
        await AccountJanitor(store: store).run()
    }

    public func hasProviderSignIn(accountID: AccountID, store: SQLiteMailStore) async -> Bool {
        await MailProviderSignIn.isStored(accountID: accountID, store: store, credentials: credentials)
    }
}

public extension IOSLocalMailRuntimeDependencies {
    /// The writer for the Node writes the shared runtime makes itself (seen intents, Node bulk jobs): the core-backed
    /// `CoreNodeHostMailWriter` on the phone's writer core while the core's Node client runs here (P6-h1); the injected
    /// one (`nodeMailWriter`, a test's); else `RefusingNodeHostMailWriter`: a runtime with no Node client makes no
    /// Node writes, and none go through the store (R4-F4).
    func nodeMailStoreWriter(store: SQLiteMailStore) -> any NodeHostMailWriting {
        if let nodeMailWriter { return nodeMailWriter(store) }
        guard nodeClient != nil, let core = coreMail?.core, core.configuration.role == .writer else {
            return RefusingNodeHostMailWriter()
        }
        return CoreNodeHostMailWriter(core: core, appStore: store)
    }
}
