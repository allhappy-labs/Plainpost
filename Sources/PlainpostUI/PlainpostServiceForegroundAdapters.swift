import Foundation
#if os(macOS)
import AppKit
#endif
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostLocalServer
import PlainpostOperations
import PlainpostServiceIPC

public final class PlainpostServiceAccountSetupAdapter: AccountSetupHandling, @unchecked Sendable {
    private let serviceClient: any PlainpostServiceClientProtocol
    private let operations: PlainpostServiceOperationAdapter
    private let googleOAuthTokens: GoogleOAuthTokenClient?

    /// `googleOAuthTokens` performs the app's transient Google setup work:
    /// the authorization-code exchange and the identity check. The resulting
    /// grant goes to the service; the app never stores or refreshes tokens.
    public init(
        serviceClient: any PlainpostServiceClientProtocol,
        googleOAuthTokens: GoogleOAuthTokenClient? = nil
    ) {
        self.serviceClient = serviceClient
        self.operations = PlainpostServiceOperationAdapter(serviceClient: serviceClient)
        self.googleOAuthTokens = googleOAuthTokens
    }

    public func addGoogleAccount(
        displayName: String,
        email: EmailAddress,
        authorization: GmailAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        let (grant, identity) = try await verifiedGrant(authorization, expectedEmail: email)
        await progress(.verifyingIMAP)
        await progress(.verifyingSMTP)
        await progress(.syncingInbox(.connecting))
        guard
            case .googleAccountAdd(let result) = try await serviceClient.perform(
                .googleAccountAdd(
                    PlainpostGoogleAccountSetupPayload(
                        displayName: displayName, email: email.rawValue, identity: identity,
                        accessToken: grant.accessToken, refreshToken: grant.refreshToken,
                        accessTokenExpiresAt: grant.expiresAt.timeIntervalSince1970,
                        grantedScopes: grant.grantedScopes)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        let account = MailProviderProfile.gmail.makeGoogleAccount(
            displayName: displayName, email: EmailAddress(result.email))
        await progress(
            .syncingInbox(
                .downloading(completed: result.syncedMessageCount, total: result.syncedMessageCount)))
        return AccountSetupResult(
            account: Account(
                id: AccountID(result.accountID), displayName: account.displayName, email: account.email,
                username: account.username, sentMailbox: account.sentMailbox, imapHost: account.imapHost,
                imapPort: account.imapPort, smtpHost: account.smtpHost, smtpPort: account.smtpPort),
            imapVerified: result.isIMAPVerified, smtpVerified: result.isSMTPVerified,
            syncedMessageCount: result.syncedMessageCount)
    }

    public func reauthorizeGoogleAccount(
        accountID: AccountID,
        email: EmailAddress,
        authorization: GmailAuthorizationCode
    ) async throws {
        let (grant, identity) = try await verifiedGrant(authorization, expectedEmail: email)
        guard
            case .replaceGoogleAccountCredential = try await serviceClient.perform(
                .replaceGoogleAccountCredential(
                    PlainpostGoogleCredentialReplacementPayload(
                        accountID: accountID.rawValue, identity: identity,
                        accessToken: grant.accessToken, refreshToken: grant.refreshToken,
                        accessTokenExpiresAt: grant.expiresAt.timeIntervalSince1970,
                        grantedScopes: grant.grantedScopes)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
    }

    /// "Use an App Password" on the Mac: the service verifies the app password and stores it.
    public func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws {
        guard
            case .switchGoogleAccountToAppPassword = try await serviceClient.perform(
                .switchGoogleAccountToAppPassword(
                    PlainpostGoogleAppPasswordSwitchPayload(accountID: accountID.rawValue, appPassword: appPassword)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
    }

    /// Microsoft on the Mac: only the code, its verifier and the exact
    /// loopback redirect cross to the service, which exchanges the code and
    /// keeps the refresh token.
    public func addMicrosoftAccount(
        displayName: String, email: EmailAddress, authorization: MicrosoftAuthorizationCode,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        await progress(.verifyingIMAP)
        await progress(.verifyingSMTP)
        await progress(.syncingInbox(.connecting))
        guard
            case .microsoftAccountAdd(let result) = try await Self.withMicrosoftReason({
                try await serviceClient.perform(
                    .microsoftAccountAdd(
                        PlainpostMicrosoftAccountSetupPayload(
                            displayName: displayName, email: email.rawValue, code: authorization.code,
                            verifier: authorization.verifier, redirectURI: authorization.redirectURI)))
            })
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        let account = MailProviderProfile.microsoft.makeOAuthAccount(
            displayName: displayName, email: EmailAddress(result.email))
        await progress(
            .syncingInbox(
                .downloading(completed: result.syncedMessageCount, total: result.syncedMessageCount)))
        return AccountSetupResult(
            account: Account(
                id: AccountID(result.accountID), displayName: account.displayName, email: account.email,
                username: account.username, sentMailbox: account.sentMailbox, imapHost: account.imapHost,
                imapPort: account.imapPort, smtpHost: account.smtpHost, smtpPort: account.smtpPort),
            imapVerified: result.isIMAPVerified, smtpVerified: result.isSMTPVerified,
            syncedMessageCount: result.syncedMessageCount)
    }

    public func reauthorizeMicrosoftAccount(
        accountID: AccountID, email: EmailAddress, authorization: MicrosoftAuthorizationCode
    ) async throws {
        guard
            case .replaceMicrosoftAccountCredential = try await Self.withMicrosoftReason({
                try await serviceClient.perform(
                    .replaceMicrosoftAccountCredential(
                        PlainpostMicrosoftCredentialReplacementPayload(
                            accountID: accountID.rawValue, email: email.rawValue, code: authorization.code,
                            verifier: authorization.verifier, redirectURI: authorization.redirectURI)))
            })
        else { throw PlainpostForegroundOperationError.unexpectedResult }
    }

    /// The service's Microsoft refusal as the error setup threw, so the shared setup copy reads
    /// the same on the Mac as on the iPhone.
    static func withMicrosoftReason<T>(_ body: () async throws -> T) async throws -> T {
        do { return try await body() }
        catch PlainpostServiceClientError.microsoftSetupFailed(let failure) { throw failure.error }
    }

    /// Removes an account the service published after the user went back.
    public func discardAddedMicrosoftAccount(accountID: AccountID) async throws {
        try await plainpostServiceAccountDeleter(serviceClient: serviceClient)(accountID)
    }

    /// Exchanges the code and refuses a grant for a different Google account
    /// before anything reaches the service, which checks again itself.
    private func verifiedGrant(
        _ authorization: GmailAuthorizationCode,
        expectedEmail: EmailAddress
    ) async throws -> (GoogleTokenGrant, String) {
        guard let googleOAuthTokens else { throw GoogleOAuthError.notConfigured }
        let grant = try await googleOAuthTokens.exchange(authorization)
        let identity = try await googleOAuthTokens.verifiedIdentity(accessToken: grant.accessToken)
        let expected = expectedEmail.rawValue.lowercased()
        guard identity == expected else {
            throw GoogleAccountSetupError.signedInAsDifferentAccount(signedIn: identity, expected: expected)
        }
        return (grant, identity)
    }

    public func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        await progress(.verifyingIMAP)
        await progress(.verifyingSMTP)
        await progress(.syncingInbox(.connecting))
        guard
            case .accountAdd(let result) = try await serviceClient.perform(
                .accountAdd(Self.payload(request)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        let account = Account(
            id: AccountID(result.accountID), displayName: request.displayName,
            email: EmailAddress(result.email), username: request.username,
            sentMailbox: request.sentMailbox, imapHost: request.imapHost,
            imapPort: request.imapPort, smtpHost: request.smtpHost, smtpPort: request.smtpPort)
        await progress(
            .syncingInbox(
                .downloading(completed: result.syncedMessageCount, total: result.syncedMessageCount)
            ))
        return AccountSetupResult(
            account: account, imapVerified: result.isIMAPVerified,
            smtpVerified: result.isSMTPVerified, syncedMessageCount: result.syncedMessageCount)
    }

    public func testAccount(_ request: AccountSetupRequest) async throws
        -> PlainpostAccountTestSemanticResult
    {
        guard
            case .accountTest(let result) = try await serviceClient.perform(
                .accountTest(Self.payload(request)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        return result
    }

    public func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        await progress(.connecting)
        let result = try await operations.executeInboxSync(
            PlainpostInboxSyncInput(accountID: account.id, trigger: .manual, scope: .recent))
        await progress(
            .downloading(completed: result.syncedMessageCount, total: result.syncedMessageCount))
        return IMAPSyncResult(syncedMessageCount: result.syncedMessageCount)
    }

    private static func payload(_ request: AccountSetupRequest) -> PlainpostAccountSetupPayload {
        PlainpostAccountSetupPayload(
            displayName: request.displayName, email: request.email.rawValue,
            imapHost: request.imapHost, imapPort: request.imapPort, smtpHost: request.smtpHost,
            smtpPort: request.smtpPort, username: request.username,
            sentMailbox: request.sentMailbox, imapPassword: request.imapPassword,
            smtpPassword: request.smtpPassword)
    }
}

/// The app's Google sign-in for guided Gmail setup: the packaged Desktop
/// client, the browser-based loopback authorizer and the transient token
/// client used for the code exchange and identity check.
public struct PlainpostGoogleSignIn: Sendable {
    public let tokens: GoogleOAuthTokenClient
    /// Opens Google's consent page (`GoogleOAuthConsent`) for a login hint.
    public let authorize: @MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode

    /// `nil` when this build carries no Google Desktop OAuth client.
    @MainActor
    public static func production(bundle: Bundle = .main) -> PlainpostGoogleSignIn? {
        #if os(macOS)
        guard let client = GoogleOAuthDesktopClient.resolve(from: bundle) else { return nil }
        let authorizer = GmailOAuthAuthorizer(clientID: client.clientID) { url in
            NSWorkspace.shared.open(url)
        }
        return PlainpostGoogleSignIn(
            // The exchange and the identity check run in the app's reader core
            // (`ProviderTransportRuntime.setup`, installed by `PlainpostAppCore.start`).
            tokens: GoogleOAuthTokenClient(client: client, transport: ProcessProviderTransport(.setup)),
            authorize: { loginHint, consent in try await authorizer.authorize(loginHint: loginHint, consent: consent) }
        )
        #else
        return nil
        #endif
    }
}

/// The app's Microsoft sign-in on the Mac: the packaged public Entra client
/// and the browser-based loopback authorizer. The code goes to the service;
/// the app never holds a Microsoft token.
public struct PlainpostMicrosoftSignIn: Sendable {
    public let authorize: @MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode

    /// `nil` when this build carries no Microsoft Mac client.
    @MainActor
    public static func production(bundle: Bundle = .main) -> PlainpostMicrosoftSignIn? {
        #if os(macOS)
        guard let client = MicrosoftOAuthPublicClient.resolveMac(from: bundle) else { return nil }
        let authorizer = MicrosoftLoopbackAuthorizer(client: client) { url in
            NSWorkspace.shared.open(url)
        }
        return PlainpostMicrosoftSignIn(authorize: { loginHint in
            try await authorizer.authorize(loginHint: loginHint)
        })
        #else
        return nil
        #endif
    }
}

public func plainpostServiceAccountCredentialSaver(
    serviceClient: any PlainpostServiceClientProtocol
) -> @Sendable (AccountID, String, String) async throws -> Void {
    { accountID, imapPassword, smtpPassword in
        guard
            case .replaceAccountCredentials = try await serviceClient.perform(
                .replaceAccountCredentials(
                    PlainpostAccountCredentialReplacementPayload(
                        accountID: accountID.rawValue, imapPassword: imapPassword,
                        smtpPassword: smtpPassword)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
    }
}

public func plainpostServiceAccountDeleter(
    serviceClient: any PlainpostServiceClientProtocol
) -> @Sendable (AccountID) async throws -> Void {
    { accountID in
        guard
            case .deleteAccount = try await serviceClient.perform(
                .deleteAccount(
                    PlainpostAccountDeletionPayload(
                        accountID: accountID.rawValue
                    )
                )
            )
        else { throw PlainpostForegroundOperationError.unexpectedResult }
    }
}

public final class PlainpostServiceDirectComposerSender: DirectComposerSending, @unchecked Sendable
{
    private let serviceClient: any PlainpostServiceClientProtocol

    public init(serviceClient: any PlainpostServiceClientProtocol) {
        self.serviceClient = serviceClient
    }

    public func send(draft: Draft) async throws -> DirectComposerSendResult {
        let semantic: PlainpostForegroundOperationResult
        do {
            semantic = try await serviceClient.perform(
                .deliverDirectDraft(
                    PlainpostDirectDraftDeliveryPayload(
                        draftID: draft.id.rawValue, expectedHash: draft.contentHash,
                        actorID: draft.createdBy)))
        } catch PlainpostServiceClientError.mailActionRefused(let refusal) {
            // A refusal with a reason (a hosted Node's sending cap) reads as on iPhone.
            throw PlainpostError.validationFailed(refusal.message)
        } catch PlainpostServiceClientError.deliveryUncertain, PlainpostServiceClientError.timedOut {
            // The core's "may have been sent" (R4 M2), and a send whose answer never came: the
            // service may still be sending. Both read as the iPhone's in-process refusal does.
            throw DirectSendIntentError.alreadySubmitted(.uncertain)
        }
        guard case .deliverDirectDraft(let result) = semantic
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        return DirectComposerSendResult(
            messageID: result.messageID, remoteSentCopyAppended: result.remoteSentCopyAppended,
            isQueuedForSyncNode: result.waitingForNode)
    }
}

/// The Mac: the service uploads the stored draft to the Node through its mail intent router.
public final class ServiceNodeDraftUploader: NodeDraftUploading, @unchecked Sendable {
    private let serviceClient: any PlainpostServiceClientProtocol

    public init(serviceClient: any PlainpostServiceClientProtocol) {
        self.serviceClient = serviceClient
    }

    public func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        guard case .uploadNodeDraft(let result) = try await serviceClient.perform(
            .uploadNodeDraft(PlainpostNodeDraftUploadPayload(
                draftID: draft.id.rawValue, expectedHash: draft.contentHash, baseRevision: baseRevision)))
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        switch result.state {
        case .confirmed: return .confirmed(pin: result.pin)
        case .nodeUnreachable: return .nodeUnreachable
        case .failed: return .failed(result.message ?? "The draft couldn't be saved to \(NodeWording.current.yourName).")
        }
    }
}

public final class PlainpostServiceBrowserReplyDeliveryAdapter: BrowserReplyDelivering,
    @unchecked Sendable
{
    private let serviceClient: any PlainpostServiceClientProtocol

    public init(serviceClient: any PlainpostServiceClientProtocol) {
        self.serviceClient = serviceClient
    }

    public func send(draftID: String, expectedHash: String, idempotencyKey: String) async throws
        -> LocalAPIDeliveryResult
    {
        guard
            case .deliverBrowserReply(let result) = try await serviceClient.perform(
                .deliverBrowserReply(
                    PlainpostBrowserReplyDeliveryPayload(
                        draftID: draftID, expectedHash: expectedHash, idempotencyKey: idempotencyKey
                    ))), let state = LocalAPIDeliveryState(rawValue: result.state)
        else { throw PlainpostForegroundOperationError.unexpectedResult }
        // The browser extension knows sent, failed and deliveryUncertain.
        // A reply queued for the Sync Node is shown as "may have been sent"
        // (the extension locks the reply and never resends it) until the
        // extension learns the queued state.
        return LocalAPIDeliveryResult(
            requestID: result.requestID, jobID: result.jobID,
            state: state == .waitingForNode ? .deliveryUncertain : state)
    }
}

public final class PlainpostServiceInboxMailActionAdapter: InboxMailActionHandling,
    @unchecked Sendable
{
    private let serviceClient: any PlainpostServiceClientProtocol
    /// Store-first actions, their Undo and cancel (client-runtime A5, O4): core requests to the service's writer
    /// core over the core channel, the stack read on the app's reader core. Nil where the service client has no
    /// core channel: every action is then a service operation.
    private let intentTransport: (any MailIntentTransport)?
    private let accountOf: @Sendable (MessageID) -> AccountID?
    /// The source generation a list read the message's account at (the runtime's read state, #79).
    private let readGeneration: @Sendable (MessageID, AccountID) -> Int64?

    public init(
        serviceClient: any PlainpostServiceClientProtocol,
        intentTransport: (any MailIntentTransport)? = nil,
        accountOf: @escaping @Sendable (MessageID) -> AccountID? = { _ in nil },
        readGeneration: @escaping @Sendable (MessageID, AccountID) -> Int64? = { _, _ in nil }
    ) {
        self.serviceClient = serviceClient
        self.intentTransport = intentTransport
        self.accountOf = accountOf
        self.readGeneration = readGeneration
    }

    public var intents: (any MailIntentTransport)? { intentTransport }

    /// The generation the Mac's list read the message's account at, which the person's `PerformAction` carries so the
    /// core refuses it when the account moved between Direct and its Sync Node since (#75, #79). A message no list
    /// read, of an account no inbox read saw, goes unfenced, as every Mac action did before.
    public func personActionSource(_ messageID: MessageID) throws -> PersonActionSource? {
        guard let owner = accountOf(messageID), let generation = readGeneration(messageID, owner) else { return nil }
        return PersonActionSource(accountID: owner.rawValue, generation: generation)
    }

    public func perform(_ action: InboxMailAction, messageID: MessageID) async throws
        -> InboxMailActionResult
    {
        try await perform(action, messageID: messageID, shownIn: nil)
    }

    /// What calls the handler itself (Auto Done, Delete Permanently); a person's actions from the shells go to the
    /// service's core as `PerformAction`s through `intents` (agent-actions slice 9). Removals and stars go store first
    /// with no undo window (they have no service operation any more), leaving at once.
    public func perform(_ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?) async throws
        -> InboxMailActionResult
    {
        if action.goesStoreFirst {
            // No core channel (a service client without one): nothing can make the change.
            guard let intentTransport else { throw PlainpostServiceClientError.serviceUnavailable }
            guard let accountID = accountOf(messageID) else { throw PlainpostError.notFound("Message not found.") }
            return try await intentTransport.mailboxAction(
                action, messageID: messageID, accountID: accountID, intent: MailIntentRequest(undoWindow: .zero, undoTitle: nil))
        }
        // Read state is the person's PerformAction on the core channel (the typed operations are retired, agent-actions
        // section 16); only erase (D8) stays a service operation.
        if action == .markRead || action == .markUnread {
            guard let intentTransport else { throw PlainpostServiceClientError.serviceUnavailable }
            let outcome = await intentTransport.personActions.perform(
                action, messageIDs: [messageID.rawValue], shownIn: mailboxPath)
            switch outcome.outcomes[messageID.rawValue] {
            case .succeeded(let result)?: return result
            case .failed(let text, _)?: throw PlainpostError.validationFailed(text)
            case nil: throw PlainpostForegroundOperationError.unexpectedResult
            }
        }
        let operation: PlainpostForegroundOperation
        switch action {
        case .deletePermanently:
            operation = .delete(PlainpostMailActionPayload(
                messageID: messageID.rawValue, permanent: true, sourceMailbox: mailboxPath
            ))
        default: throw PlainpostForegroundOperationError.unexpectedResult
        }
        let semantic: PlainpostForegroundOperationResult
        do {
            semantic = try await serviceClient.perform(operation)
        } catch PlainpostServiceClientError.mailActionRefused(let refusal) where refusal.failureKind == nil {
            // Shown to the user as the reason, like a refusal on iPhone. A refusal carrying a
            // failure kind goes on as itself: `MailActionFailure` reads its kind.
            throw PlainpostError.validationFailed(refusal.message)
        }
        let result: PlainpostMailActionSemanticResult
        switch semantic {
        case .delete(let value):
            result = value
        default: throw PlainpostForegroundOperationError.unexpectedResult
        }
        return InboxMailActionResult(
            messageID: MessageID(result.messageID), action: action, seen: result.seen,
            mailboxPath: result.mailboxPath, deleted: result.isDeleted, deleteOutcome: result.deleteOutcome)
    }
}

