import Foundation
import XCTest
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostCoreTestSupport
import PlainpostLocalServer
import PlainpostNodeTransport
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostUI
import PlainpostSecrets
import PlainpostServiceIPC

public enum RuntimeForegroundOperationKind: String, Equatable, Sendable {
    case inboxSync
    case historicalSync
    case ai
    case translateMessage
    case approveSend
    case denySend
    case accountAdd
    case accountTest
    case replaceAccountCredentials
    case googleAccountAdd
    case replaceGoogleAccountCredential
    case microsoftAccountAdd
    case replaceMicrosoftAccountCredential
    case switchGoogleAccountToAppPassword
    case deleteAccount
    case deliverDirectDraft
    case deliverBrowserReply
    case archive
    case delete
    case markRead
    case markUnread
    case flag
    case unflag
    case move
    case addLabel
    case removeLabel
    case uploadNodeDraft
}

public actor RuntimeServiceClientFake: PlainpostServiceClientProtocol {
    public struct Snapshot: Equatable, Sendable {
        public let statusCallCount: Int
        public let unlockReasons: [String]
        public let lockCallCount: Int
        public let foregroundOperationKinds: [RuntimeForegroundOperationKind]
    }

    private var availability: PlainpostVaultStatus.Availability
    private var nextError: PlainpostServiceClientError?
    private var nextOperationFailure:
        (kind: RuntimeForegroundOperationKind, error: PlainpostServiceClientError)?
    private var statusCallCount = 0
    private var unlockReasons: [String] = []
    private var lockCallCount = 0
    private var foregroundOperationKinds: [RuntimeForegroundOperationKind] = []
    private var foregroundOperations: [PlainpostForegroundOperation] = []

    public init(
        availability: PlainpostVaultStatus.Availability = .unlocked
    ) {
        self.availability = availability
    }

    public func status() throws -> PlainpostVaultStatus {
        statusCallCount += 1
        if let nextError {
            self.nextError = nil
            throw nextError
        }
        return PlainpostVaultStatus(
            availability: availability,
            matchingKeyItemCount: availability == .keyMissing ? 0 : 1
        )
    }

    public func unlock(reason: String) throws {
        unlockReasons.append(reason)
        if let nextError {
            self.nextError = nil
            throw nextError
        }
        availability = .unlocked
    }

    public func lock() throws {
        lockCallCount += 1
        if let nextError {
            self.nextError = nil
            throw nextError
        }
        availability = .locked
    }

    public func perform(_ operation: PlainpostForegroundOperation) throws
        -> PlainpostForegroundOperationResult
    {
        let kind = Self.kind(operation)
        foregroundOperationKinds.append(kind)
        foregroundOperations.append(operation)
        if let nextOperationFailure, nextOperationFailure.kind == kind {
            self.nextOperationFailure = nil
            throw nextOperationFailure.error
        }
        switch operation {
        case .inboxSync(let input): return .inboxSync(Self.syncResult(input))
        case .historicalSync(let input): return .historicalSync(Self.syncResult(input))
        case .ai(let input): return .ai(Self.aiResult(input))
        case .translateMessage(let input): return .translateMessage(Self.aiResult(input))
        case .approveSend: return .approveSend
        case .denySend: return .denySend
        case .accountAdd(let input):
            return .accountAdd(
                PlainpostAccountSetupSemanticResult(
                    accountID: "acc-runtime-service-fake", email: input.email, isIMAPVerified: true,
                    isSMTPVerified: true, syncedMessageCount: 0))
        case .accountTest:
            return .accountTest(
                PlainpostAccountTestSemanticResult(isIMAPVerified: true, isSMTPVerified: true))
        case .replaceAccountCredentials: return .replaceAccountCredentials
        case .googleAccountAdd(let input):
            return .googleAccountAdd(
                PlainpostAccountSetupSemanticResult(
                    accountID: "acc-runtime-service-fake", email: input.email, isIMAPVerified: true,
                    isSMTPVerified: true, syncedMessageCount: 0))
        case .replaceGoogleAccountCredential: return .replaceGoogleAccountCredential
        case .microsoftAccountAdd(let input):
            return .microsoftAccountAdd(
                PlainpostAccountSetupSemanticResult(
                    accountID: "acc-runtime-service-fake", email: input.email, isIMAPVerified: true,
                    isSMTPVerified: true, syncedMessageCount: 0))
        case .replaceMicrosoftAccountCredential: return .replaceMicrosoftAccountCredential
        case .switchGoogleAccountToAppPassword: return .switchGoogleAccountToAppPassword
        case .deleteAccount: return .deleteAccount
        case .deliverDirectDraft(let input):
            return .deliverDirectDraft(
                PlainpostDirectDraftDeliverySemanticResult(
                    messageID: "sent-\(input.draftID)", remoteSentCopyAppended: true))
        case .deliverBrowserReply:
            return .deliverBrowserReply(
                PlainpostBrowserReplyDeliverySemanticResult(
                    requestID: "request-1", jobID: "job-1", state: "sent"))
        case .delete(let input): return .delete(Self.mailResult(input, isDeleted: true))
        case .uploadNodeDraft(let input):
            return .uploadNodeDraft(PlainpostNodeDraftUploadSemanticResult(draftID: input.draftID, state: .confirmed, message: nil))
        }
    }

    public func setAvailability(_ availability: PlainpostVaultStatus.Availability) {
        self.availability = availability
    }

    public func failNextCall(with error: PlainpostServiceClientError) {
        nextError = error
    }

    public func failNextOperation(
        _ kind: RuntimeForegroundOperationKind,
        with error: PlainpostServiceClientError
    ) {
        nextOperationFailure = (kind, error)
    }

    /// The operations performed so far, with their payloads (the snapshot keeps only kinds).
    public func performedOperations() -> [PlainpostForegroundOperation] {
        foregroundOperations
    }

    public func snapshot() -> Snapshot {
        Snapshot(
            statusCallCount: statusCallCount, unlockReasons: unlockReasons,
            lockCallCount: lockCallCount, foregroundOperationKinds: foregroundOperationKinds)
    }

    private static func syncResult(_ input: PlainpostInboxSyncInput) -> PlainpostInboxSyncResult {
        PlainpostInboxSyncResult(
            accountID: input.accountID, syncedMessageCount: 0, jobID: "runtime-service-fake-sync")
    }

    private static func aiResult(_ input: PlainpostAIOperationInput) -> PlainpostAIOperationResult {
        PlainpostAIOperationResult(
            operation: input.operation, recordID: input.recordID,
            artifactID: "runtime-service-fake-artifact", jobID: "runtime-service-fake-ai")
    }

    private static func mailResult(
        _ input: PlainpostMailActionPayload, seen: Bool? = nil, mailboxPath: String? = nil,
        isDeleted: Bool = false
    ) -> PlainpostMailActionSemanticResult {
        PlainpostMailActionSemanticResult(
            messageID: input.messageID, seen: seen, mailboxPath: mailboxPath, isDeleted: isDeleted)
    }

    private static func kind(_ operation: PlainpostForegroundOperation)
        -> RuntimeForegroundOperationKind
    {
        switch operation {
        case .inboxSync: .inboxSync
        case .historicalSync: .historicalSync
        case .ai: .ai
        case .translateMessage: .translateMessage
        case .approveSend: .approveSend
        case .denySend: .denySend
        case .accountAdd: .accountAdd
        case .accountTest: .accountTest
        case .replaceAccountCredentials: .replaceAccountCredentials
        case .googleAccountAdd: .googleAccountAdd
        case .replaceGoogleAccountCredential: .replaceGoogleAccountCredential
        case .microsoftAccountAdd: .microsoftAccountAdd
        case .replaceMicrosoftAccountCredential: .replaceMicrosoftAccountCredential
        case .switchGoogleAccountToAppPassword: .switchGoogleAccountToAppPassword
        case .deleteAccount: .deleteAccount
        case .deliverDirectDraft: .deliverDirectDraft
        case .deliverBrowserReply: .deliverBrowserReply
        case .delete: .delete
        case .uploadNodeDraft: .uploadNodeDraft
        }
    }
}

/// Test-only secret fixtures stay outside production UI/App targets. Production
/// code sees only service-client and non-secret runtime dependency protocols.
#if DEBUG
public final class RuntimeKeychainIsolation: @unchecked Sendable {
    public let configuration: PlainpostAppRuntimeConfiguration
    public let credentials: InMemoryCredentialVault
    public let serviceClient: RuntimeServiceClientFake
    public let runtimeDependencies: InMemoryAppRuntimeDependencies

    public init(
        testCase: XCTestCase,
        databaseURL: URL,
        keychainService: String
    ) {
        let identifier = UUID().uuidString
        let credentials = InMemoryCredentialVault()
        let serviceClient = RuntimeServiceClientFake()
        let runtimeDependencies = InMemoryAppRuntimeDependencies(
            credentials: credentials
        )
        self.credentials = credentials
        self.serviceClient = serviceClient
        self.runtimeDependencies = runtimeDependencies
        configuration = PlainpostAppRuntimeConfiguration(
            databaseURL: databaseURL,
            keychainService: keychainService,
            serviceClient: serviceClient
        ).withRuntimeDependencies(runtimeDependencies)
        _ = testCase
    }

    public func attachingRuntimeDependencies(
        to configuration: PlainpostAppRuntimeConfiguration
    ) -> PlainpostAppRuntimeConfiguration {
        configuration.withRuntimeDependencies(runtimeDependencies)
    }

    public func cleanup() throws {}
}
#endif

public final class InMemoryAppRuntimeDependencies:
    PlainpostAppRuntimeDependencyProviding,
    @unchecked Sendable
{
    private let credentials: InMemoryCredentialVault
    private let constructionLock = NSLock()
    private var constructionCalls = 0
    public let deviceNodeMail: (any DeviceNodeMailBridging)?
    /// When set, the mailbox action handler the runtime gets, in place of the IMAP-backed one.
    public var inboxMailActionHandler: (any InboxMailActionHandling)?
    /// When set, the app's Node session sender (the iPhone's in-process broker in production).
    public var nodeAppSender: (any NodeSessionRequestSending)?

    public var constructionCallCount: Int {
        constructionLock.withLock { constructionCalls }
    }

    public init(credentials: InMemoryCredentialVault, deviceNodeMail: (any DeviceNodeMailBridging)? = nil) {
        self.credentials = credentials
        self.deviceNodeMail = deviceNodeMail
    }

    public func makeDirectComposerSender(
        store: SQLiteMailStore
    ) throws -> any DirectComposerSending {
        recordConstruction()
        return InMemoryRuntimeDirectComposerSender(
            store: store,
            credentials: credentials
        )
    }

    public func makeOperationRuntime(
        store: SQLiteMailStore,
        allowedJobKinds: Set<PlainpostOperationKind>
    ) -> LocalOperationRuntime {
        recordConstruction()
        return LocalOperationRuntime(
            store: store,
            credentials: credentials,
            allowedJobKinds: allowedJobKinds
        )
    }

    public func makeAccountSetupHandler(
        store: SQLiteMailStore,
        inboxSyncOrchestrator: any AccountInboxSyncOrchestrating
    ) -> any AccountSetupHandling {
        recordConstruction()
        return AccountSetupService(
            store: store,
            credentials: credentials,
            inboxSyncOrchestrator: inboxSyncOrchestrator,
            publishDirectMailSource: true
        )
    }

    public func saveAccountCredentials(
        accountID: AccountID,
        imapPassword: String,
        smtpPassword: String,
        store: SQLiteMailStore
    ) async throws {
        recordConstruction()
        try await credentials.store(
            Data(imapPassword.utf8),
            for: CredentialRecordKey(
                rawValue: "account:\(accountID.rawValue):imap-password"
            )
        )
        try await credentials.store(
            Data(smtpPassword.utf8),
            for: CredentialRecordKey(
                rawValue: "account:\(accountID.rawValue):smtp-password"
            )
        )
    }

    public func makeInboxMailActionHandler(store: SQLiteMailStore) -> any InboxMailActionHandling {
        recordConstruction()
        if let inboxMailActionHandler { return inboxMailActionHandler }
        return InboxMailActionService(store: store)
    }

    /// When set, the runtime's Node mail writer (a real bridge's, `DeviceNodeMailBridge.writer`).
    public var nodeMailWriter: (any NodeHostMailWriting)?

    /// The tests' Node mail writes go through the store's DEBUG-only Swift writer unless one is set
    /// (the apps' runtime gets the core's, or the refusing one; R4-F4).
    public func nodeMailStoreWriter(store: SQLiteMailStore) -> any NodeHostMailWriting {
        nodeMailWriter ?? store
    }

    private func recordConstruction() {
        constructionLock.withLock {
            constructionCalls += 1
        }
    }
}

/// Sends nothing: Direct sends are the mail core's (P4-g); runtime tests that send use a core.
private final class InMemoryRuntimeDirectComposerSender: DirectComposerSending, @unchecked Sendable {
    init(store: SQLiteMailStore, credentials: InMemoryCredentialVault) {}

    func send(draft: Draft) async throws -> DirectComposerSendResult {
        throw LocalOperationRuntime.mailRunsInCore
    }
}
