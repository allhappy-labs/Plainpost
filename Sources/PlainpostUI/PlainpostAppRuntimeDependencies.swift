import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostLocalServer
import PlainpostNodeTransport
import PlainpostOperationRuntime
import PlainpostOperations

/// Abstracts runtime components that production UI does not construct itself.
/// Tests can provide local in-memory implementations without exposing
/// secret-storage types through the production UI surface.
public protocol PlainpostAppRuntimeDependencyProviding: Sendable {
    func makeDirectComposerSender(
        store: SQLiteMailStore
    ) throws -> any DirectComposerSending

    func makeOperationRuntime(
        store: SQLiteMailStore,
        allowedJobKinds: Set<PlainpostOperationKind>
    ) -> LocalOperationRuntime

    func makeAccountSetupHandler(
        store: SQLiteMailStore,
        inboxSyncOrchestrator: any AccountInboxSyncOrchestrating
    ) -> any AccountSetupHandling

    /// Optional native Google authorization for a Direct account. The
    /// default keeps fixture and Node runtimes independent of browser login.
    @MainActor func makeGoogleAuthorization() -> (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)?
    @MainActor func makeMicrosoftAuthorization() -> (@MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode)?

    /// New passwords for a password account: the core's `UpdateAccount` on `store`'s writer (CR-6).
    func saveAccountCredentials(
        accountID: AccountID,
        imapPassword: String,
        smtpPassword: String,
        store: SQLiteMailStore
    ) async throws

    /// The device's inbox actions: the core's `MailboxAction` (P4-f1).
    func makeInboxMailActionHandler(store: SQLiteMailStore) -> any InboxMailActionHandling

    func deleteLocalAccount(accountID: AccountID, store: SQLiteMailStore) async throws

    func recoverPendingLocalAccountDeletions(store: SQLiteMailStore) async throws

    /// The device's Sync Node mail, when it has a Sync Node: the device-wide runtime
    /// sends a Node account's changes, drafts and sends through it.
    var deviceNodeMail: (any DeviceNodeMailBridging)? { get }

    /// Where the device's Node mail writes the moved tables (the seen intent and its withdrawal,
    /// the Node bulk jobs) for the runtime over `store`: the iPhone's core-backed writer (P4-f1).
    /// A runtime without one (no Node bridge, or no writer core) gets `RefusingNodeHostMailWriter`:
    /// it makes no Node writes at all, and never falls back to the store's DEBUG-only Swift writer
    /// (R4-F4).
    func nodeMailStoreWriter(store: SQLiteMailStore) -> any NodeHostMailWriting

    /// The app's Node session sender with app-caller rules (iPhone: the bridge's broker, in
    /// process). Nil on the Mac, where the app goes through the service (`ServiceBrokeredNodeSender`).
    var nodeAppSender: (any NodeSessionRequestSending)? { get }

    /// The core's Node client (P6-h0: the iPhone's in-process writer core), which `NodeClientBridgeFactory` picks
    /// over `deviceNodeMail` and `nodeAppSender` once its flag is on. Nil until P6-h1 installs it.
    var nodeClient: NodeClientHandle? { get }

    /// Whether this device holds the account's own provider sign-in.
    func hasProviderSignIn(accountID: AccountID, store: SQLiteMailStore) async -> Bool

    /// The mail rule evaluator the composition injected (the Go core's, through
    /// PlainpostCoreBridge); nil uses the process's installed one (`MailRuleEvaluation`).
    var mailRuleEvaluator: (any MailRuleEvaluating)? { get }

    /// The device's mail engine when mail runs in the Go core (P4-f1: the iPhone's writer core).
    /// With one, the device-wide runtime syncs through it instead of the Swift inbox-sync jobs.
    var deviceMailEngine: (any DeviceMailEngine)? { get }
}

public extension PlainpostAppRuntimeDependencyProviding {
    func hasProviderSignIn(accountID: AccountID, store: SQLiteMailStore) async -> Bool { false }

    var mailRuleEvaluator: (any MailRuleEvaluating)? { nil }

    var deviceMailEngine: (any DeviceMailEngine)? { nil }

    @MainActor func makeGoogleAuthorization() -> (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)? {
        nil
    }
    @MainActor func makeMicrosoftAuthorization() -> (@MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode)? {
        nil
    }
    func deleteLocalAccount(accountID: AccountID, store: SQLiteMailStore) async throws {
        throw PlainpostError.permissionDenied("Local account deletion is unavailable for this runtime.")
    }

    func recoverPendingLocalAccountDeletions(store: SQLiteMailStore) async throws {}

    var deviceNodeMail: (any DeviceNodeMailBridging)? { nil }

    func nodeMailStoreWriter(store: SQLiteMailStore) -> any NodeHostMailWriting { RefusingNodeHostMailWriter() }

    var nodeAppSender: (any NodeSessionRequestSending)? { nil }

    var nodeClient: NodeClientHandle? { nil }
}
