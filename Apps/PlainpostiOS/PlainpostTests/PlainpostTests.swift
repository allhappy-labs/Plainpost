import Combine
import CryptoKit
import AuthenticationServices
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostAccounts
import PlainpostSecrets
import PlainpostAccountProtocol
import PlainpostAccountRuntime
@testable import PlainpostUI
@testable import PlainpostIOSRuntime
import SwiftUI
import UIKit
import UniformTypeIdentifiers
import XCTest
import PlainpostNodeTransport
import PlainpostNodeMailMode
import PlainpostCoreNodeStore
import PlainpostProtocolTypes
import SQLite3
@testable import Plainpost
@testable import PlainpostUI
import WebKit
import PlainpostNodeSeeding

private struct MobileSetupNoopSyncer: AccountInboxSyncOrchestrating {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}

private final class MobileSetupVerificationRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var message: String?
    func record(_ value: String) { lock.withLock { message = value } }
    func read() -> String? { lock.withLock { message } }
}

private final class MobileSetupSMTPClient: SMTPClientProtocol, @unchecked Sendable {
    private let recorder: MobileSetupVerificationRecorder
    init(recorder: MobileSetupVerificationRecorder) { self.recorder = recorder }
    func send(username: String, password: String, from: EmailAddress, to recipients: [EmailAddress], data: String) async throws {
        recorder.record(data)
    }
}

@MainActor
final class PlainpostTests: XCTestCase {
    override func setUp() {
        super.setUp()
        MobileRecordingComposerSender.log.reset()
    }

    func testGoogleSignInAcceptsDocumentedExtraCallbackParameters() throws {
        let redirect = "com.googleusercontent.apps.fixture:/oauth2redirect"
        let state = String(repeating: "s", count: 43)
        let callback = URL(string: "\(redirect)?state=\(state)&code=4%2Fcode&scope=https%3A%2F%2Fmail.google.com%2F&authuser=0&prompt=consent")!
        XCTAssertEqual(try IOSMailOAuthSession.validate(
            callback: callback, redirectURI: redirect, expectedState: state), "4/code")
        XCTAssertThrowsError(try IOSMailOAuthSession.validate(
            callback: URL(string: "\(redirect)?state=wrong&code=x&scope=y")!,
            redirectURI: redirect, expectedState: state))
    }


    func testDirectSyncPendingNoticeDoesNotClaimServerFailure() {
        XCTAssertNil(MobileDirectSyncRetryPolicy.message(isPending: true, elapsed: .seconds(11)))
        XCTAssertEqual(
            MobileDirectSyncRetryPolicy.message(isPending: true, elapsed: .seconds(12)),
            "Mail sync is still in progress."
        )
        XCTAssertNil(MobileDirectSyncRetryPolicy.message(isPending: false, elapsed: .seconds(90)))
    }

    func testProductionSetupTransitionsCleanLaunchToDirectComposerAfterRelaunch() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        defer { UserDefaults.standard.removeObject(forKey: "plainpost.ios.selected-provider-account") }
        let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
        try IOSLocalDatabaseProtection.prepare(url: url)
        let store = try SQLiteMailStore(path: url.path)
        // Split first, as the phone's store is before setup (setup's own migrate never splits): the source it
        // publishes is then the core's, where its reads look (P5-r5).
        try store.migrate()
        let credentials = InMemoryCredentialVault()
        let recorder = MobileSetupVerificationRecorder()
        let smtp = MobileSetupSMTPClient(recorder: recorder)
        // The IMAP check is the mail core's (`VerifyIMAP`); this stands in for it.
        let imapVerifier: AccountSetupIMAPVerifier = { _, _, _, authentication in
            guard authentication == .password("imap-secret") else {
                throw PlainpostError.validationFailed("bad IMAP login")
            }
            return 7
        }
        // The core's `AddAccount` (CR-6), standing in for it on this seeding store with the same IMAP check.
        let registry = MobileSetupRegistryStandIn(store: store, credentials: credentials, imapVerifier: imapVerifier)
        AccountRegistryStandIns.install(registry, forCoreFile: try XCTUnwrap(store.coreStorePath))
        defer { AccountRegistryStandIns.install(nil, forCoreFile: store.coreStorePath ?? "") }
        let handler = AccountSetupService(
            store: store,
            credentials: credentials,
            inboxSyncOrchestrator: MobileSetupNoopSyncer(),
            smtpClientFactory: { _, _ in smtp },
            publishDirectMailSource: true,
            imapVerifier: imapVerifier
        )
        let result = try await handler.addAccount(
            AccountSetupRequest(
                displayName: "Personal", email: EmailAddress("me@example.com"),
                imapHost: "imap.example.test", imapPort: 993,
                smtpHost: "smtp.example.test", smtpPort: 587,
                imapPassword: "imap-secret", smtpPassword: "smtp-secret"
            ), progress: { _ in }
        )
        try store.requireDirectMailSource(accountID: result.account.id)

        let launch = MobileLocalMailLaunchModel(databaseURL: url, credentials: credentials)
        try launch.selectAccountID(result.account.id)
        let reopened = MobileLocalMailLaunchModel(databaseURL: url, credentials: credentials)
        XCTAssertEqual(try reopened.selectedAccountID(), result.account.id)
        guard case .allDirect = try reopened.route(for: result.account.id) else {
            return XCTFail("Published account must relaunch as Direct")
        }
        let runtime = try reopened.makeLocalRuntime()
        let composer = runtime.makeComposerViewModel()
        composer.to = "friend@example.test"
        composer.subject = "Ready"
        composer.bodyMarkdown = "Hello"
        try await composer.saveDraft()
        XCTAssertNotNil(composer.lastDraftID)
        await runtime.shutdown()
    }

    func testLocalSetupRouteWaitsForUnsavedComposerBeforeOpeningDirectAccount() async throws {
        let controller = Self.fakeRuntimeController()
        await controller.prepare(readOnly: false, route: .localSetup)
        let setupRuntime = try XCTUnwrap(controller.runtime)
        setupRuntime.composerActivity.update(hasUnsavedOpenComposer: true)
        XCTAssertTrue(controller.hasUnsavedComposer)

        let transition = Task {
            await controller.prepare(readOnly: false, route: .allDirect)
        }
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertTrue(controller.runtime === setupRuntime, "Unsaved setup composer must remain mounted")
        setupRuntime.composerActivity.update(hasUnsavedOpenComposer: false)
        await transition.value
        XCTAssertFalse(controller.runtime === setupRuntime)
    }
    func testLocalLaunchRoutesCleanInstallToSetupWithoutCentral() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let model = MobileLocalMailLaunchModel(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory))
        guard case .localSetup = try model.route(for: nil) else { return XCTFail("Clean install must open local setup") }
        let runtime = try model.makeLocalRuntime()
        XCTAssertNotNil(runtime)
        await runtime.shutdown()
    }

    /// Every Direct account opens in one device-wide runtime.
    func testLocalLaunchOpensEveryDirectAccountInOneRuntime() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
        try IOSLocalDatabaseProtection.prepare(url: url)
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["direct-one", "direct-two"].map {
            Account(id: AccountID($0), displayName: $0, email: EmailAddress("\($0)@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        }
        for account in accounts {
            let inbox = Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
            let source = try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            try store.cacheAccountSetup(account: account, inbox: inbox, source: source)
        }
        let model = MobileLocalMailLaunchModel(databaseURL: url)
        for account in accounts {
            guard case .allDirect = try model.route(for: account.id) else { return XCTFail("Expected the all-Direct route") }
        }
        let runtime = try model.makeLocalRuntime()
        XCTAssertNil(runtime.configuration.selectedAccountID)
        XCTAssertEqual(Set(runtime.makeAccountSetupViewModel().accounts.map(\.id)), Set(accounts.map(\.id)))
        try IOSLocalDatabaseProtection.verify(url: url)
        await runtime.shutdown()
        XCTAssertThrowsError(try model.route(for: AccountID("missing")))
    }

    func testLocalAccountChoicesLabelSourcesAndPersistDirectAndNodeSelection() throws {
        let selectionKey = "plainpost.ios.selected-provider-account"
        let previousSelection = UserDefaults.standard.string(forKey: selectionKey)
        UserDefaults.standard.removeObject(forKey: selectionKey)
        defer {
            if let previousSelection { UserDefaults.standard.set(previousSelection, forKey: selectionKey) }
            else { UserDefaults.standard.removeObject(forKey: selectionKey) }
        }
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
        try IOSLocalDatabaseProtection.prepare(url: url)
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let first = Account(id: AccountID("a-direct"), displayName: "Personal", email: EmailAddress("a@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        let second = Account(id: AccountID("b-direct"), displayName: "Work", email: EmailAddress("b@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        let node = Account(id: AccountID("c-node"), displayName: "Archive", email: EmailAddress("c@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        for account in [first, second, node] {
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            )
        }
        let nodeSource = try AccountMailSource(accountID: node.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            .nodeBacked(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "c@example.test")
        try store.replaceMailSource(nodeSource, expectedGeneration: 1)

        let model = MobileLocalMailLaunchModel(databaseURL: url)
        let choices = try model.accountChoices()
        XCTAssertEqual(choices.map(\.title), [
            "Personal (a@example.test) · Direct",
            "Work (b@example.test) · Direct",
            "Archive (c@example.test) · Plainpost Sync"
        ])
        XCTAssertEqual(choices.map(\.id), [first.id, second.id, node.id])
        XCTAssertEqual(try model.selectedAccountID(), first.id)
        try model.selectAccountID(second.id)
        XCTAssertEqual(try model.selectedAccountID(), second.id)
        try model.selectAccountID(first.id)
        XCTAssertEqual(try model.selectedAccountID(), first.id)
        try model.selectAccountID(node.id)
        XCTAssertEqual(try model.selectedAccountID(), node.id)
        guard case .nodeUnavailable(node.id) = try model.route(for: node.id) else {
            return XCTFail("Cataloged Node account without matching authority must remain selectable but unavailable")
        }
        try model.selectAccountID(second.id)
        guard case .allDirect = try model.route(for: try model.selectedAccountID()) else {
            return XCTFail("Selecting a Direct account should restore the all-Direct route")
        }
    }

    func testASyncNodeAccountInFallbackOpensInTheDeviceRuntime() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
        try IOSLocalDatabaseProtection.prepare(url: url)
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let node = Account(id: AccountID("fallback-node"), displayName: "Archive", email: EmailAddress("c@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccountSetup(
            account: node,
            inbox: Mailbox(id: MailboxID("fallback-node-inbox"), accountID: node.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: node.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        let nodeSource = try AccountMailSource(accountID: node.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            .nodeBacked(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "c@example.test")
        try store.replaceMailSource(nodeSource, expectedGeneration: 1)
        // The Node was unreachable: the account moved to fallback.
        try store.replaceMailSource(nodeSource.withMode(.fallback), expectedGeneration: nodeSource.generation)

        let model = MobileLocalMailLaunchModel(databaseURL: url)
        // Without a Node client the account has nowhere to open (P6-h1: no one-account Node route).
        guard case .nodeUnavailable(node.id) = try model.route(for: node.id) else {
            return XCTFail("A Plainpost Sync account without the phone's Node client is unavailable")
        }
        model.nodeClient = Self.unattachedNodeClient()
        // Its runtime serves it directly and the core moves it back to its Node; it is never a dead end.
        guard case .allDirect = try model.route(for: node.id) else {
            return XCTFail("A Plainpost Sync account in fallback must open in the device-wide runtime")
        }
    }

    /// A Node client with no session yet (the phone before it joins a Node account).
    static func unattachedNodeClient() -> IOSCoreNodeClient {
        IOSCoreNodeClient(sessions: .init(
            host: CoreNodeSessionHost { _ in .none }, nodeAccountID: { nil }, refusal: { "noSession" }, trustedNode: { nil }))
    }

    /// The per-answer trust check on the iPhone (P6-h2's `NodeTrustSignal`): the core's lane answers reach the
    /// phone's trust monitor through the client, this device's Node only.
    func testTheLanesTrustSignalsReachTheIPhonesTrustMonitor() {
        let node = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
        let client = IOSCoreNodeClient(sessions: .init(
            host: CoreNodeSessionHost { _ in .none }, nodeAccountID: { nil }, refusal: { nil }, trustedNode: { nil },
            nodeID: { node }))
        let seen = MobileTrustActions()
        client.trustActionObserver = { seen.add($0) }
        client.observe(.nodeTrustSignal(.init(nodeID: node, reason: .deviceRemoved)))
        client.observe(.nodeTrustSignal(.init(nodeID: "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee", reason: .unauthorized)))
        client.observe(.nodeTrustSignal(.init(nodeID: node, reason: .statusHead, commitDigest: String(repeating: "A", count: 43),
                                              epoch: "1", revision: "2")))
        XCTAssertEqual(seen.all.count, 3)
        XCTAssertEqual(seen.all.first, .sync, "a removal syncs the chain at once")
        XCTAssertEqual(seen.all[1], .ignore, "another Node's answer")
        guard case .compare = seen.all[2] else { return XCTFail("a status head is compared: \(seen.all)") }
    }

    /// One sequence owner in the process (P6-h1, the plan's risk table): the phone's launch builds no
    /// `NodeSessionBroker`; its Node traffic goes through the core's lane (the Node client's app sender), and with
    /// no session the app's requests fail in the core without a broker to fall back to.
    func testTheLaunchModelHasNoBrokerAndTheAppSenderGoesThroughTheCore() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let model = MobileLocalMailLaunchModel(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory))
        let children = Mirror(reflecting: model).children.map { String(describing: type(of: $0.value)) }
        XCTAssertFalse(children.contains { $0.contains("NodeSessionBroker") || $0.contains("DeviceNodeMailBridge") }, "\(children)")
        let client = Self.unattachedNodeClient()
        do {
            _ = try await client.appSender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("no session, no answer")
        } catch {
            XCTAssertEqual(error as? NodeSessionError, .nodeUnreachable)
        }
        XCTAssertNil(try? client.hostSender, "no current client without a membership")
    }

    /// G3: a launch with mail to show leaves the Node client's start (and its first mirror pass) to the runtime's
    /// foreground start; setup, a failed or unavailable route, and any later attempt start it before.
    func testTheNodeClientStartsBeforeForegroundOnlyWithoutMailToShow() {
        typealias Model = MobileLocalMailLaunchModel
        XCTAssertFalse(Model.startsNodeClientBeforeForeground(attempt: 0, route: .success(.allDirect)))
        XCTAssertTrue(Model.startsNodeClientBeforeForeground(attempt: 0, route: .success(.localSetup)))
        XCTAssertTrue(Model.startsNodeClientBeforeForeground(attempt: 0, route: .success(.nodeUnavailable(AccountID("a")))))
        XCTAssertTrue(Model.startsNodeClientBeforeForeground(attempt: 0, route: .failure(PlainpostError.permissionDenied("x"))))
        XCTAssertTrue(Model.startsNodeClientBeforeForeground(attempt: 1, route: .success(.allDirect)))
    }

    func testLocalAccountSwitchIsBlockedWhileDraftOrSendIsActive() {
        XCTAssertFalse(MobileLocalAccountSwitchPolicy.isBlocked(
            hasUnsavedComposer: false, isSendPending: false
        ))
        XCTAssertTrue(MobileLocalAccountSwitchPolicy.isBlocked(
            hasUnsavedComposer: true, isSendPending: false
        ))
        XCTAssertTrue(MobileLocalAccountSwitchPolicy.isBlocked(
            hasUnsavedComposer: false, isSendPending: true
        ))
    }



    /// Use Sync Node finds the Node's copy of the account by address. A Node without it says
    /// so by name, instead of a generic "error 3".
    func testUseSyncNodeNamesAnAccountTheNodeDoesNotHave() async throws {
        let catalog = try await NodeMailAccountCatalog.load(NodeSyncClient(sender: MobileTwoAccountNodeSender()))
        let served = try XCTUnwrap(catalog.accounts.first)
        XCTAssertEqual(
            try MobileLocalMailLaunchModel.nodeAccount(for: EmailAddress(served.providerIdentity.uppercased()), in: catalog.accounts),
            served, "the address matches case-insensitively"
        )
        XCTAssertThrowsError(try MobileLocalMailLaunchModel.nodeAccount(for: EmailAddress("olga@example.test"), in: catalog.accounts)) { error in
            XCTAssertEqual(error as? MobileLocalMailLaunchModel.NodeAttachFailure, .accountNotOnNode(email: "olga@example.test"))
        }
        XCTAssertThrowsError(try MobileLocalMailLaunchModel.nodeAccount(for: EmailAddress(served.providerIdentity), in: [served, served])) { error in
            XCTAssertEqual(error as? MobileLocalMailLaunchModel.NodeAttachFailure, .ambiguousAccount(email: served.providerIdentity))
        }
    }

    /// The message above the mail after Use Sync Node fails is plain language, never an
    /// internal error name or number.
    func testUseSyncNodeFailureMessagesArePlain() {
        let missing = MobileLocalMailLaunchModel.attachFailureMessage(
            MobileLocalMailLaunchModel.NodeAttachFailure.accountNotOnNode(email: "olga@example.test")
        )
        XCTAssertTrue(missing.contains("olga@example.test"), missing)
        XCTAssertTrue(missing.contains("doesn’t have"), missing)
        for error: Error in [NodeSessionBrokerError.unavailable, NodeSessionBrokerError.notAdmitted, NodeSessionBrokerError.noEnrolledNode,
                             MobileLocalMailLaunchModel.NodeAttachFailure.ambiguousAccount(email: "a@example.test"), CocoaError(.fileNoSuchFile),
                             NodeAccountMove.Failure.passwordMissing, NodeAccountMove.Failure.separateSMTPPassword,
                             NodeAccountMove.Failure.unsupportedPort("IMAP"), NodeAccountMove.Failure.mailboxRoleMissing("Drafts"),
                             NodeAccountMove.Failure.invalidAccount, NodeAccountMove.Failure.googleSignInRequired,
                             NodeAccountMove.Failure.unsupportedProvider, NodeAccountMove.Failure.nodeCannotImport,
                             NodeAccountMove.Failure.identityMismatch(nodeIdentity: "b@example.test"),
                             NodeAccountMove.Failure.googleSignInRefused, NodeAccountMove.Failure.googleSignInCancelled,
                             NodeAccountMove.Failure.providerUnreachable, NodeAccountMove.Failure.nodeStillSyncing,
                             NodeAccountMove.Failure.nodeNeedsSignIn, NodeAccountMove.Failure.nodeAccountProblem,
                             NodeAccountMove.Failure.providerSignInRefused, NodeAccountMove.Failure.nodeRefusedAccount,
                             NodeAccountMove.Failure.nodeBusyWithAccount, NodeAccountMove.Failure.mailboxLimitReached(limit: 10),
                             NodeSyncClientError.problem(.unauthorized), NodeSyncClientError.transportAfterDispatch,
                             NodeSyncClientError.problem(.unknown), NodeSyncClientError.invalidResponse] {
            let message = MobileLocalMailLaunchModel.attachFailureMessage(error, email: "pat@example.test")
            XCTAssertFalse(message.contains("error") || message.contains("NodeSessionBroker") || message.contains("operation couldn")
                           || message.contains("Failure"), message)
            XCTAssertFalse(message.isEmpty)
        }
    }

    /// Every error the switch itself can throw has its own words instead of the generic
    /// "couldn't be switched", and one the words can't explain shows a code to report.
    func testUseSyncNodeSaysWhichSwitchCheckFailed() {
        let generic = MobileLocalMailLaunchModel.attachFailureMessage(Self.UnmappedSwitchError(), email: "pat@example.test")
        XCTAssertTrue(generic.contains("couldn’t be switched"), generic)
        let errors: [Error] = [
            AccountRuntimeError.untrustedResponse, AccountRuntimeError.corruptSecret, AccountRuntimeError.secretUnavailable,
            NodeAttachAdmission.Refusal.sourceChanged, NodeAttachAdmission.Refusal.nodeAccountNotReady, NodeAttachAdmission.Refusal.providerKind,
            NodeAttachAdmission.Refusal.identityMismatch, NodeAttachAdmission.Refusal.invalidMailboxes(.duplicateRole),
            NodeMailModeStoreError.generationConflict, NodeMailModeStoreError.directSendUnresolved,
            NodeMailModeStoreError.nodeSendUnresolved, NodeMailModeStoreError.operationUnresolved,
            NodeMailModeStoreError.schemaUnavailable, CocoaError(.fileReadNoPermission),
            PlainpostError.permissionDenied("Selected mail source changed."),
        ] + VerifiedNodeAttachContextLoader.Refusal.allCases
        for error in errors {
            let message = MobileLocalMailLaunchModel.attachFailureMessage(error, email: "pat@example.test")
            XCTAssertNotEqual(message, generic, "\(error)")
            XCTAssertFalse(message.contains("Selected mail source"), message)
        }
        XCTAssertEqual(MobileLocalMailLaunchModel.attachFailureCode(NodeAttachAdmission.Refusal.providerKind), "provider_kind")
        XCTAssertEqual(MobileLocalMailLaunchModel.attachFailureCode(AccountRuntimeError.untrustedResponse), "account_runtime.untrustedResponse")
        XCTAssertNil(MobileLocalMailLaunchModel.attachFailureCode(NodeAccountMove.Failure.passwordMissing), "the words say what to do")
        XCTAssertNil(MobileLocalMailLaunchModel.attachFailureCode(MobileLocalMailLaunchModel.NodeAttachFailure.accountNotOnNode(email: "a@example.test")))
    }

    private struct UnmappedSwitchError: Error {}

    /// Only a refused sign-in asks about the password; every other Node problem says what
    /// actually happened.
    func testUseSyncNodeNamesTheNodeProblemNotThePassword() {
        func message(_ error: Error) -> String { MobileLocalMailLaunchModel.attachFailureMessage(error, email: "pat@example.test") }
        XCTAssertTrue(message(NodeAccountMove.Failure.providerSignInRefused).contains("password"))
        let notPassword: [(Error, String)] = [
            (NodeAccountMove.Failure.nodeRefusedAccount, "hit a limit"),
            (NodeSyncClientError.problem(.invalidRequest), "needs an update"),
            (NodeSyncClientError.problem(.unavailable), "right now"),
            (NodeAccountMove.Failure.providerUnreachable, "couldn’t reach the mail server"),
            (NodeAccountMove.Failure.nodeBusyWithAccount, "already changing"),
            (NodeSyncClientError.conflict, "already changing"),
            (NodeSyncClientError.problem(.conflict), "already changing"),
            (NodeSyncClientError.transport, "connection to your own server dropped"),
            (NodeSyncClientError.problem(.unknown), "doesn’t recognize"),
            (NodeSyncClientError.invalidResponse, "can’t read"),
            (NodeSyncClientError.problem(.unauthorized), "didn’t accept this iPhone’s request"),
            (NodeSyncClientError.problem(.unauthorized), "still uses your server"),
            (NodeAccountMove.Failure.nodeAccountProblem, "Update Plainpost"),
            (NodeAccountMove.Failure.mailboxLimitReached(limit: 10), "holds up to 10 email accounts"),
        ]
        for (error, expected) in notPassword {
            let text = message(error)
            XCTAssertFalse(text.contains("password"), "\(error): \(text)")
            XCTAssertTrue(text.contains(expected), "\(error): \(text)")
            XCTAssertNotEqual(text, message(CocoaError(.fileNoSuchFile)), "\(error) falls back to the generic message")
        }
    }

    /// When the Node says why the mail server failed, Use Sync Node says that; a reason only
    /// a newer app knows falls back to what the problem's category means.
    func testUseSyncNodeSaysWhyTheMailServerFailed() throws {
        func message(_ error: Error) -> String { MobileLocalMailLaunchModel.attachFailureMessage(error, email: "pat@example.test") }
        for reason in NodeSyncProblemReason.allCases where reason != .unknown {
            // Hosted refusals have copy of their own where they're shown; here the category speaks.
            guard let expected = reason.plainMessage else {
                XCTAssertEqual(message(NodeSyncClientError.problem(.unavailable, reason: reason)), message(NodeSyncClientError.problem(.unavailable)))
                continue
            }
            XCTAssertEqual(message(NodeAccountMove.Failure.providerProblem(reason)), expected)
            XCTAssertEqual(message(NodeSyncClientError.problem(.unavailable, reason: reason)), expected)
        }
        XCTAssertTrue(message(NodeAccountMove.Failure.providerProblem(.providerDNS)).contains("find the mail server"))
        XCTAssertEqual(message(NodeSyncClientError.problem(.unavailable, reason: .unknown)), message(NodeSyncClientError.problem(.unavailable)))
    }


    func testMixedSourceCatalogKeepsSelectedDirectRuntimeInEitherInsertionOrder() async throws {
        for nodeFirst in [true, false] {
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            defer { try? FileManager.default.removeItem(at: directory) }
            let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
            try IOSLocalDatabaseProtection.prepare(url: url)
            let store = try SQLiteMailStore(path: url.path)
            try store.migrate()
            let direct = Account(id: AccountID("direct"), displayName: "Direct", email: EmailAddress("direct@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
            let node = Account(id: AccountID("node"), displayName: "Node", email: EmailAddress("node@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
            for account in (nodeFirst ? [node, direct] : [direct, node]) {
                try store.cacheAccountSetup(
                    account: account,
                    inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                    source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
                )
            }
            let nodeSource = try AccountMailSource(accountID: node.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
                .nodeBacked(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "node@example.test")
            try store.replaceMailSource(nodeSource, expectedGeneration: 1)
            let model = MobileLocalMailLaunchModel(databaseURL: url)
            guard case .allDirect = try model.route(for: direct.id) else { return XCTFail("Direct source lost") }
            guard case .nodeUnavailable(node.id) = try model.route(for: node.id) else { return XCTFail("Node must fail closed") }
            let runtime = try model.makeLocalRuntime()
            XCTAssertEqual(Set(runtime.makeAccountSetupViewModel().accounts.map(\.id)), [direct.id, node.id],
                           "the Node account's mirrored mail is in the one runtime")
            await runtime.shutdown()
        }
    }



    /// Every Direct account shares one runtime: preparing the route again keeps it.
    func testAllDirectRouteKeepsOneRuntimeAndNodeLossClosesIt() async throws {
        let controller = Self.fakeRuntimeController()
        await controller.prepare(readOnly: false, route: .allDirect)
        let first = try XCTUnwrap(controller.runtime)
        let firstGeneration = controller.runtimeGeneration
        await controller.prepare(readOnly: false, route: .allDirect)
        XCTAssertTrue(controller.runtime === first)
        XCTAssertEqual(controller.runtimeGeneration, firstGeneration)

        await controller.prepare(readOnly: false, route: .nodeUnavailable(AccountID("node")))
        XCTAssertNil(controller.runtime)
        XCTAssertNotNil(controller.failure)
    }
    /// A phone with no mail account yet: a push tap's open waits on the setup runtime, and the Sync Node's accounts
    /// arriving replace it. The open is resolved again on the runtime now on screen, within the first one's deadline,
    /// and published there, instead of falling back to All Inboxes.
    func testANotificationOpenOutlivesTheRuntimeItWaitedOn() async throws {
        let controller = Self.fakeRuntimeController()
        await controller.prepare(readOnly: false, route: .localSetup)
        let setup = try XCTUnwrap(controller.runtime)
        let token = controller.beginNotificationOpen()
        let deadline = ContinuousClock.now + .seconds(120)
        var asked: [ObjectIdentifier] = []
        var deadlines: [ContinuousClock.Instant] = []
        let resolved = await controller.resolveNotificationOpen(until: deadline) { runtime, until in
            asked.append(ObjectIdentifier(runtime))
            deadlines.append(until)
            if runtime === setup {
                // The accounts arrive while the open waits: the route changes and a new runtime takes over. The open's
                // first answer comes back while that is still under way (no runtime for a moment, or the new one).
                Task { await controller.prepare(readOnly: false, route: .allDirect) }
                for _ in 0..<100 where controller.runtime === setup { try? await Task.sleep(for: .milliseconds(10)) }
                return .messageUnavailable
            }
            return .message("msg_node_1")
        }
        let (destination, resolver) = try XCTUnwrap(resolved)
        let current = try XCTUnwrap(controller.runtime)
        XCTAssertFalse(current === setup, "the setup runtime was replaced")
        XCTAssertTrue(resolver === current)
        XCTAssertEqual(asked, [ObjectIdentifier(setup), ObjectIdentifier(current)])
        XCTAssertEqual(deadlines, [deadline, deadline], "one wait across the retries")
        XCTAssertEqual(destination, .message("msg_node_1"))
        controller.finishNotificationOpen(destination, token: token, resolvedBy: resolver)
        XCTAssertEqual(controller.notificationOpen?.destination, .message("msg_node_1"))
    }

    func testLocalDatabaseFileProtection() throws {
        let applicationSupport = try XCTUnwrap(
            FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
        )
        let directory = applicationSupport
            .appendingPathComponent("Plainpost-iOS-protection-\(UUID().uuidString)", isDirectory: true)
        let database = IOSLocalDatabaseProtection.databaseURL(in: directory)
        defer { try? FileManager.default.removeItem(at: directory) }

        try IOSLocalDatabaseProtection.prepare(url: database)
        var first: OpaquePointer?
        XCTAssertEqual(sqlite3_open(database.path, &first), SQLITE_OK)
        defer { sqlite3_close(first) }
        XCTAssertEqual(sqlite3_exec(first, "PRAGMA journal_mode=WAL; CREATE TABLE mail (id INTEGER); INSERT INTO mail VALUES (1);", nil, nil, nil), SQLITE_OK)

        try IOSLocalDatabaseProtection.prepare(url: database)
        var reopened: OpaquePointer?
        XCTAssertEqual(sqlite3_open(database.path, &reopened), SQLITE_OK)
        defer { sqlite3_close(reopened) }
        try IOSLocalDatabaseProtection.verify(url: database)

        for url in [directory, database, URL(fileURLWithPath: database.path + "-wal"), URL(fileURLWithPath: database.path + "-shm")] {
            XCTAssertTrue(FileManager.default.fileExists(atPath: url.path), "Expected \(url.lastPathComponent)")
            let protection = try url.resourceValues(forKeys: [.fileProtectionKey]).fileProtection
            XCTAssertEqual(protection, .completeUntilFirstUserAuthentication)
        }
    }

    func testServerSetupTypeIsExportedForTheFileImporter() throws {
        let declarations = try XCTUnwrap(Bundle(for: MobileNotificationTapGate.self).object(forInfoDictionaryKey: "UTExportedTypeDeclarations") as? [[String: Any]])
        let declaration = try XCTUnwrap(declarations.first { $0["UTTypeIdentifier"] as? String == "com.marynavdovenko.plainpost.server-setup" })
        XCTAssertEqual(declaration["UTTypeConformsTo"] as? [String], ["public.json"])
        let tags = try XCTUnwrap(declaration["UTTypeTagSpecification"] as? [String: Any])
        XCTAssertEqual(tags["public.filename-extension"] as? [String], ["plainpostserver"])
        XCTAssertEqual(UTType.plainpostServerSetup.preferredFilenameExtension, "plainpostserver")
    }

    // The profile is a bearer capability. It must live in the app's own
    // application-identifier Keychain group, not in the notifications group
    // that the Notification Service extension shares.
    func testServerSetupProfileStoreUsesTheAppOwnKeychainGroup() throws {
        let bundle = Bundle(for: MobileNotificationTapGate.self)
        let bundleIdentifier = try XCTUnwrap(bundle.bundleIdentifier)
        let store = MobileSyncNodeKeychain.bootstrapProfileStore()
        XCTAssertEqual(store.accessGroup, PlainpostIOSAppKeychain.accessGroup)
        XCTAssertEqual(PlainpostIOSAppKeychain.accessGroup, "9XN7WN8JN2.\(bundleIdentifier)")
        XCTAssertFalse(try XCTUnwrap(store.accessGroup).hasSuffix("com.marynavdovenko.Plainpost.notifications"))
        XCTAssertNotEqual(store.accessGroup, bundle.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String)
    }

    // The Node session and cached endpoint must stay out of the notifications
    // group the Notification Service extension shares. Constructing the store
    // records the group only and performs no Keychain I/O.
    func testSyncNodeEndpointStoreUsesTheAppOwnKeychainGroup() throws {
        let bundle = Bundle(for: MobileNotificationTapGate.self)
        let store = try MobileSyncNodeKeychain.endpointStore()
        XCTAssertEqual(store.accessGroup, PlainpostIOSAppKeychain.accessGroup)
        XCTAssertEqual(PlainpostIOSAppKeychain.notificationsAccessGroup, bundle.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String)
        XCTAssertNotEqual(store.accessGroup, PlainpostIOSAppKeychain.notificationsAccessGroup)
    }

    // MARK: - New-mail pushes

    func testANewMailPushSoundsInTheForegroundAndALocalAlertStaysQuiet() {
        XCTAssertEqual(MobilePushMailWake.presentationOptions(isPush: true), [.banner, .list, .sound])
        XCTAssertEqual(MobilePushMailWake.presentationOptions(isPush: false), [.banner, .list])
        XCTAssertTrue(MobilePushMailWake.isNewMailPush(["plainpost.envelope": "AAAA"]))
        XCTAssertTrue(MobilePushMailWake.isNewMailPush(["plainpost": ["envelope": "AAAA"]]))
        XCTAssertFalse(MobilePushMailWake.isNewMailPush(["aps": ["content-available": 1]]))
    }

    /// A background push runs the mirror once, bounded, and stops it again.
    @MainActor
    func testABackgroundPushRunsOneBoundedMirrorPass() async {
        var events: [String] = []
        let result = await MobilePushMailWake.backgroundPass(
            start: { events.append("start") },
            stop: { events.append("stop") },
            isActive: { false },
            subscribe: {
                events.append("subscribe")
                return { limit in
                    events.append("wait \(limit)")
                    return true
                }
            },
            limit: .seconds(3)
        )
        XCTAssertEqual(result, .newData)
        // Watching starts before the mirror, so a pass that commits at once is seen.
        XCTAssertEqual(events, ["subscribe", "start", "wait 3.0 seconds", "stop"])
    }

    /// A push wake reports new data when the core said a pass committed mail during it (`NodeMirrorCommitted`), even
    /// when the pass then ran past its deadline or the event trails the pass's answer; otherwise no data.
    func testAPushWakeReportsNewDataWhenTheCoreCommittedMail() async {
        let client = IOSCoreNodeClient(sessions: .init(
            host: CoreNodeSessionHost { _ in .none }, nodeAccountID: { nil }, refusal: { nil }, trustedNode: { nil }))
        let before = client.mirrorCommits
        client.observe(.nodeMirrorCommitted(.init(nodeID: "node", accountIDs: ["a"])))
        XCTAssertEqual(client.mirrorCommits, before + 1)

        let quiet = { MobileMirroredMailWatch(center: NotificationCenter()) }
        // Committed, though the pass didn't finish before the deadline.
        var got = await MobilePushMailWake.passCommitted(pass: { false }, committed: { client.mirrorCommits > before }, watch: quiet())
        XCTAssertTrue(got)
        // The event arrives a moment after the pass answered.
        let late = LateCommit()
        got = await MobilePushMailWake.passCommitted(
            pass: { late.arm(); return true }, committed: { late.landed }, watch: quiet(), grace: .seconds(2))
        XCTAssertTrue(got)
        // Nothing committed: no data, and the wait is bounded.
        let started = Date()
        got = await MobilePushMailWake.passCommitted(pass: { true }, committed: { false }, watch: quiet(), grace: .milliseconds(200))
        XCTAssertFalse(got)
        XCTAssertLessThan(Date().timeIntervalSince(started), 2)
        got = await MobilePushMailWake.passCommitted(pass: { false }, committed: { false }, watch: quiet())
        XCTAssertFalse(got)
    }

    /// Mail mirrored between subscribing and waiting still counts; without any, the wait ends
    /// at its limit.
    func testMirroredMailWatchSeesACommitBeforeTheWait() async {
        let center = NotificationCenter()
        let watch = MobileMirroredMailWatch(center: center)
        center.post(name: MailStoreChangeSignal.notificationName, object: nil, userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue])
        let seen = await watch.wait(limit: .seconds(5))
        XCTAssertTrue(seen)

        let quiet = MobileMirroredMailWatch(center: NotificationCenter())
        let started = Date()
        let timedOut = await quiet.wait(limit: .milliseconds(50))
        XCTAssertFalse(timedOut)
        XCTAssertLessThan(Date().timeIntervalSince(started), 2)
    }

    /// The app opened during the pass: the mail screen's mirror keeps running.
    @MainActor
    func testABackgroundPushLeavesTheMirrorRunningWhenTheAppOpened() async {
        var active = false
        var stopped = false
        let result = await MobilePushMailWake.backgroundPass(
            start: {}, stop: { stopped = true }, isActive: { active },
            subscribe: { { _ in active = true; return false } }
        )
        XCTAssertEqual(result, .noData)
        XCTAssertFalse(stopped)
    }

    // MARK: Notification opens and pending sends across account switches

    @MainActor
    func testMobilePendingUndoSendSurvivesAccountSwitchAndIsDeliveredOnceByItsOwner() async throws {
        let ada = MobileTwoAccountNodeSender.adaLogicalMailboxID
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(recorder: recorder, undoSendSleep: { _ in try await gate.wait() })
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        // No strong reference to the runtime is kept here: only the controller owns it.
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        XCTAssertTrue(controller.isSendPending)
        await gate.waitUntilWaiting()

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task { await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true) }
        try await Self.waitUntil { controller.isDeferringForPendingSend }
        // The runtime that scheduled the send, and its Undo, stay until it settles.
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === adaAuthority as AnyObject)
        XCTAssertTrue(controller.isSendPending)
        XCTAssertTrue(recorder.shutdownAuthorities.isEmpty)

        await gate.release()
        await switching.value

        let sends = try await Self.sendOperations(base)
        XCTAssertEqual(sends, [ada], "delivered exactly once, by the account that scheduled it")
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertFalse(controller.isSendPending)
        XCTAssertFalse(controller.isDeferringForPendingSend)
        XCTAssertEqual(recorder.shutdownAuthorities, [ObjectIdentifier(adaAuthority as AnyObject)])
    }

    @MainActor
    func testMobilePendingUndoSendCanStillBeUndoneWhileAccountSwitchWaits() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let controller = Self.fakeRuntimeController(undoSendSleep: { _ in try await gate.wait() })
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        await gate.waitUntilWaiting()

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task { await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true) }
        try await Self.waitUntil { controller.isDeferringForPendingSend }

        XCTAssertEqual(controller.runtime?.undoSend.undoLatestSend(), Self.restoreSnapshot)
        await switching.value
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertFalse(controller.isSendPending)

        // The undone delivery wakes cancelled and never reaches the Node.
        await gate.release()
        try await Self.waitUntilAsync { await gate.cancelledWakeups == 1 }
        let sends = try await Self.sendOperations(base)
        XCTAssertTrue(sends.isEmpty)
    }

    /// Task 10 ledger: an archive the user starts while a switch waits on a send must commit
    /// with the runtime that shows it, so the host's commit runs after the wait, right before
    /// the swap, not before the wait begins.
    ///
    /// This passes its own `beforeReplacing` closure to `controller.prepare`, so it proves the
    /// controller calls that hook at the right point in the sequence. It doesn't prove that
    /// `MobileMailRootView`'s `.task` actually passes `{ await mobileEnvironment
    /// .commitPendingActions() }` as that argument (`MobileMailRootView.swift:187`), or that no
    /// other call there commits before `prepare` runs. That's a SwiftUI view's own wiring, which
    /// needs a hosted view to exercise and has no simulator-free way to test here (task-3-review
    /// Minor 7, Ruling 8 — the same limit as the deleted source-text check this task's commit
    /// history replaced elsewhere).
    @MainActor
    func testMobileSwitchCommitsMailActionsAfterItsWaitAndBeforeTheSwap() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let controller = Self.fakeRuntimeController(undoSendSleep: { _ in try await gate.wait() })
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        await gate.waitUntilWaiting()

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let commits = MobileCommitRecorder()
        let switching = Task {
            await controller.prepare(
                readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true,
                beforeReplacing: { commits.record(controller.runtime?.mailAuthority) }
            )
        }
        try await Self.waitUntil { controller.isDeferringForPendingSend }
        XCTAssertTrue(commits.authorities.isEmpty, "nothing commits while the switch waits; Undo still works")

        XCTAssertEqual(controller.runtime?.undoSend.undoLatestSend(), Self.restoreSnapshot)
        await switching.value
        XCTAssertEqual(commits.authorities, [ObjectIdentifier(adaAuthority as AnyObject)], "once, with the old runtime still current")
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        await gate.release()
    }

    @MainActor
    func testMobileFirstPreparationHasNothingToCommit() async throws {
        let commits = MobileCommitRecorder()
        let controller = Self.fakeRuntimeController()
        await controller.prepare(
            readOnly: false, mailAuthority: nil, requiresMailAuthority: false,
            beforeReplacing: { commits.record(controller.runtime?.mailAuthority) }
        )
        XCTAssertNotNil(controller.runtime)
        XCTAssertTrue(commits.authorities.isEmpty, "no runtime was replaced")
    }

    @MainActor
    func testMobileFailedSendKeepsDeferredSwitchAndItsNoticeUntilDismissed() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(
            recorder: recorder, undoSendSleep: { _ in try await gate.wait() }, sender: MobileFailingComposerSender()
        )
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        await gate.waitUntilWaiting()

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task { await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(graceAuthority)) }
        try await Self.waitUntil { controller.switchHold == .finishingSend }

        // The delivery fails during the wait: the runtime, and its failure
        // notice with the draft restore, stay until the user acts on it.
        await gate.release()
        try await Self.waitUntil { controller.switchHold == .sendFailed }
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(controller.switchHold, .sendFailed)
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === adaAuthority as AnyObject)
        XCTAssertEqual(controller.runtime?.undoSend.snackbarState, .failed(snapshot: Self.restoreSnapshot))
        XCTAssertTrue(recorder.shutdownAuthorities.isEmpty)

        controller.dismissFailedSend()
        await switching.value
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertNil(controller.switchHold)
        XCTAssertEqual(recorder.shutdownAuthorities, [ObjectIdentifier(adaAuthority as AnyObject)])
        let sends = try await Self.sendOperations(base)
        XCTAssertTrue(sends.isEmpty)
    }

    @MainActor
    func testMobileEarlierFailedSendHoldsSwitchUntilItsDraftIsReopened() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let controller = Self.fakeRuntimeController(undoSendSleep: { _ in }, sender: MobileFailingComposerSender())
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntil { controller.runtime?.hasFailedSend == true }
        XCTAssertNil(controller.switchHold, "a failure alone holds nothing until a replacement is requested")

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task { await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(graceAuthority)) }
        try await Self.waitUntil { controller.switchHold == .sendFailed }
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === adaAuthority as AnyObject)

        // Reopening the draft (the notice's restore) is the user's other answer.
        XCTAssertEqual(controller.runtime?.undoSend.restoreFailedSend(), Self.restoreSnapshot)
        await switching.value
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertNil(controller.switchHold)
    }

    /// A failed send's draft is already saved on the Node. Only the user's own
    /// account switch waits for the failure to be acknowledged; a read-only
    /// flip, a lost authority or a refreshed session replaces the runtime.
    @MainActor
    func testMobileFailedSendReleasesHoldForReplacementsThatAreNotAUserSwitch() async throws {
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        XCTAssertFalse(model.isUserSelectedMailAuthority(adaAuthority), "the initial binding is not a user switch")
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(recorder: recorder, undoSendSleep: { _ in }, sender: MobileFailingComposerSender())
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)

        func failSend() async throws -> MobileFakeMailRuntime {
            let runtime = try XCTUnwrap(controller.runtime)
            XCTAssertEqual(runtime.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
            try await Self.waitUntil { runtime.hasFailedSend }
            return runtime
        }

        // A read-only flip on the same account.
        var failed = try await failSend()
        let flip = Task { await controller.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(adaAuthority)) }
        try await Self.waitUntil { controller.runtime !== failed && controller.runtime != nil }
        await flip.value
        XCTAssertNil(controller.switchHold)

        // A session refresh: another authority for the same account that no
        // user switch bound.
        let refreshed = MobileScopedTestAuthority(accountID: MobileTestNodeAuthorities.accountID, mailAccount: try XCTUnwrap(model.mailAccounts.first))
        failed = try await failSend()
        let refresh = Task { await controller.prepare(readOnly: false, mailAuthority: refreshed, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(refreshed)) }
        try await Self.waitUntil { controller.runtime !== failed && controller.runtime != nil }
        await refresh.value
        XCTAssertNil(controller.switchHold)

        // The authority is lost.
        failed = try await failSend()
        let lost = Task { await controller.prepare(readOnly: false, mailAuthority: nil, requiresMailAuthority: true) }
        try await Self.waitUntil { controller.runtime == nil && controller.failure != nil }
        await lost.value
        XCTAssertNil(controller.switchHold)
        XCTAssertEqual(recorder.shutdownAuthorities.count, 3, "every replaced runtime was shut down")
    }

    /// A failed send released by a replacement that is not the user's switch
    /// loses its runtime and its "Couldn't send" notice. The controller keeps
    /// a notice above the new runtime until it is dismissed, whether the send
    /// had already failed or failed while the replacement waited on it.
    @MainActor
    func testMobileFailedSendReleasedByAReplacementLeavesANoticeUntilDismissed() async throws {
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(
            recorder: recorder, undoSendSleep: { _ in try await gate.wait() }, sender: MobileFailingComposerSender()
        )
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertFalse(controller.showsReleasedFailedSendNotice)

        // Already failed when the read-only flip arrives: released at once.
        await gate.release()
        var failed = try XCTUnwrap(controller.runtime)
        XCTAssertEqual(failed.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntil { failed.hasFailedSend }
        XCTAssertFalse(controller.showsReleasedFailedSendNotice, "a failure alone publishes nothing while its runtime shows it")
        await controller.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true, isUserAccountSwitch: false)
        XCTAssertTrue(controller.runtime != nil && controller.runtime !== failed)
        XCTAssertNil(controller.switchHold)
        XCTAssertTrue(controller.showsReleasedFailedSendNotice)
        XCTAssertEqual(controller.releasedFailedSend?.providerIdentity, "ada@example.test")
        controller.dismissReleasedFailedSendNotice()
        XCTAssertFalse(controller.showsReleasedFailedSendNotice)

        // Still in its undo window when a lost authority arrives: the
        // replacement waits, the delivery fails, and the replacement proceeds.
        let heldGate = MobileUndoSendGate()
        let heldController = Self.fakeRuntimeController(
            recorder: recorder, undoSendSleep: { _ in try await heldGate.wait() }, sender: MobileFailingComposerSender()
        )
        await heldController.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        failed = try XCTUnwrap(heldController.runtime)
        XCTAssertEqual(failed.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        await heldGate.waitUntilWaiting()
        let lost = Task { await heldController.prepare(readOnly: false, mailAuthority: nil, requiresMailAuthority: true) }
        try await Self.waitUntil { heldController.switchHold == .finishingSend }
        XCTAssertFalse(heldController.showsReleasedFailedSendNotice)
        await heldGate.release()
        await lost.value
        XCTAssertNil(heldController.runtime)
        XCTAssertNil(heldController.switchHold)
        XCTAssertTrue(heldController.showsReleasedFailedSendNotice)
        heldController.dismissReleasedFailedSendNotice()
        XCTAssertFalse(heldController.showsReleasedFailedSendNotice)
    }

    /// A failed-send hold keeps the old runtime alive and writable while the
    /// user's switch waits. Once the Node stops listing that runtime's
    /// account, holding it serves an account that no longer exists: release it
    /// like a lost authority, leave the notice, and build the new runtime.
    @MainActor
    func testMobileFailedSendHoldIsReleasedWhenTheNodeStopsListingItsAccount() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let listed = MobileListedAccountsBox([
            MobileTwoAccountNodeSender.adaLogicalMailboxID, grace,
        ])
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(recorder: recorder, undoSendSleep: { _ in }, sender: MobileFailingComposerSender())
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        let failed = try XCTUnwrap(controller.runtime)
        XCTAssertEqual(failed.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntil { failed.hasFailedSend }

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task {
            await controller.prepare(
                readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true,
                isUserAccountSwitch: model.isUserSelectedMailAuthority(graceAuthority),
                isAccountListed: { listed.contains($0) }
            )
        }
        // Bounded: a hold that never releases must fail, not hang the suite.
        defer { switching.cancel() }
        try await Self.waitUntil { controller.switchHold == .sendFailed }
        XCTAssertTrue(controller.runtime === failed, "the held runtime is still ada's")

        // Ada is removed on the Mac and disappears from the Node's catalog.
        listed.remove(MobileTwoAccountNodeSender.adaLogicalMailboxID)
        try await Self.waitUntil { controller.switchHold == nil }
        await switching.value

        XCTAssertNil(controller.switchHold)
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertEqual(recorder.shutdownAuthorities, [ObjectIdentifier(adaAuthority as AnyObject)])
        XCTAssertTrue(controller.showsReleasedFailedSendNotice, "the released failure still needs its notice")
    }

    /// The notice names the account whose send failed, so "It's in Drafts"
    /// points at the right Drafts after a switch, and it is announced once
    /// when it appears rather than on every reappearance.
    @MainActor
    func testMobileReleasedFailedSendNoticeNamesTheAccountAndAnnouncesOnce() async throws {
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let announcer = MobileAccessibilityAnnouncementRecorder()
        let controller = Self.fakeRuntimeController(
            undoSendSleep: { _ in }, sender: MobileFailingComposerSender(), announce: { announcer.append($0) })
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        let failed = try XCTUnwrap(controller.runtime)
        XCTAssertEqual(failed.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntil { failed.hasFailedSend }
        XCTAssertTrue(announcer.messages.isEmpty)

        // A read-only flip releases the runtime and its own notice.
        await controller.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true)
        let notice = try XCTUnwrap(controller.releasedFailedSend)
        XCTAssertEqual(notice.providerIdentity, "ada@example.test")
        XCTAssertTrue(notice.statusText.contains("ada@example.test"), notice.statusText)
        XCTAssertTrue(notice.statusText.contains("Drafts"), notice.statusText)
        XCTAssertEqual(announcer.messages, [notice.statusText])

        // The notice survives later replacements, which rebuild the view it
        // sits above. Only the release announces, so it is never repeated.
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertTrue(controller.showsReleasedFailedSendNotice)
        XCTAssertEqual(announcer.messages, [notice.statusText], "the notice is announced when it appears, not on every rebuild")

        controller.dismissReleasedFailedSendNotice()
        XCTAssertNil(controller.releasedFailedSend)
        XCTAssertEqual(announcer.messages.count, 1)
    }

    /// A delivered send, and a failure the user's own switch waited on and
    /// the user acknowledged, leave no released-send notice.
    @MainActor
    func testMobileReleasedFailedSendNoticeIsNotShownForUserSwitchesOrDeliveredSends() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)

        // Delivered, then a read-only flip.
        let delivered = Self.fakeRuntimeController(undoSendSleep: { _ in })
        await delivered.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        let deliveredRuntime = try XCTUnwrap(delivered.runtime)
        XCTAssertEqual(deliveredRuntime.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntilAsync { !deliveredRuntime.isSendPending }
        await delivered.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertTrue(delivered.runtime !== deliveredRuntime)
        XCTAssertFalse(deliveredRuntime.hasFailedSend)
        XCTAssertFalse(delivered.showsReleasedFailedSendNotice)

        // Failed, then the user's switch holds until the failure is dismissed.
        let controller = Self.fakeRuntimeController(undoSendSleep: { _ in }, sender: MobileFailingComposerSender())
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        try await Self.waitUntil { controller.runtime?.hasFailedSend == true }
        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        let switching = Task { await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(graceAuthority)) }
        try await Self.waitUntil { controller.switchHold == .sendFailed }
        XCTAssertFalse(controller.showsReleasedFailedSendNotice)
        controller.dismissFailedSend()
        await switching.value
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)
        XCTAssertFalse(controller.showsReleasedFailedSendNotice)
    }

    /// A user switch is a transition to another account. Once the user has
    /// switched to grace, rebuilding grace's runtime (a read-only flip on the
    /// same authority, or a refreshed grace authority) is not a user switch
    /// even though the authority is still the one the user selected.
    @MainActor
    func testMobileRebuildingTheSwitchedToAccountsRuntimeIsNotAUserSwitch() async throws {
        let grace = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let recorder = MobileFakeRuntimeRecorder()
        let controller = Self.fakeRuntimeController(recorder: recorder, undoSendSleep: { _ in }, sender: MobileFailingComposerSender())
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)

        await model.selectMailAccount(grace)
        let graceAuthority = try XCTUnwrap(model.mailAuthority)
        XCTAssertTrue(model.isUserSelectedMailAuthority(graceAuthority))
        await controller.prepare(readOnly: false, mailAuthority: graceAuthority, requiresMailAuthority: true, isUserAccountSwitch: true)
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === graceAuthority as AnyObject)

        func failSend() async throws -> MobileFakeMailRuntime {
            let runtime = try XCTUnwrap(controller.runtime)
            XCTAssertEqual(runtime.undoSend.schedule(draft: Self.draft(from: "grace@example.test"), restoring: Self.restoreSnapshot), true)
            try await Self.waitUntil { runtime.hasFailedSend }
            return runtime
        }

        // A read-only flip on the switched-to authority, which the model
        // still reports as the user's selection.
        var failed = try await failSend()
        XCTAssertTrue(model.isUserSelectedMailAuthority(graceAuthority))
        let flip = Task { await controller.prepare(readOnly: true, mailAuthority: graceAuthority, requiresMailAuthority: true, isUserAccountSwitch: model.isUserSelectedMailAuthority(graceAuthority)) }
        try await Self.waitUntil { controller.runtime !== failed && controller.runtime != nil }
        await flip.value
        XCTAssertNil(controller.switchHold)

        // A refreshed grace authority, even if flagged as the user's switch.
        let refreshed = MobileScopedTestAuthority(accountID: MobileTestNodeAuthorities.accountID, mailAccount: try XCTUnwrap(model.mailAccounts.first { $0.logicalMailboxID == grace }))
        failed = try await failSend()
        let refresh = Task { await controller.prepare(readOnly: false, mailAuthority: refreshed, requiresMailAuthority: true, isUserAccountSwitch: true) }
        try await Self.waitUntil { controller.runtime !== failed && controller.runtime != nil }
        await refresh.value
        XCTAssertNil(controller.switchHold)
        XCTAssertEqual(recorder.shutdownAuthorities.count, 3, "ada's runtime and both of grace's failed runtimes were shut down")

        // A user switch back to ada, another account, still holds.
        failed = try await failSend()
        let back = Task { await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true, isUserAccountSwitch: true) }
        try await Self.waitUntil { controller.switchHold == .sendFailed }
        XCTAssertTrue(controller.runtime === failed)
        controller.dismissFailedSend()
        await back.value
        XCTAssertTrue(controller.runtime?.mailAuthority as AnyObject === adaAuthority as AnyObject)
    }

    @MainActor
    func testMobileControllerPublishesTheCurrentRuntimesUnsavedComposer() async throws {
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let controller = Self.fakeRuntimeController()
        XCTAssertFalse(controller.hasUnsavedComposer)
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        let ada = try XCTUnwrap(controller.runtime)

        ada.composerActivity.update(hasUnsavedOpenComposer: true)
        XCTAssertTrue(controller.hasUnsavedComposer)
        ada.composerActivity.update(hasUnsavedOpenComposer: false)
        XCTAssertFalse(controller.hasUnsavedComposer)

        // A replacement follows the new runtime, never the old one.
        ada.composerActivity.update(hasUnsavedOpenComposer: true)
        await model.selectMailAccount(MobileTwoAccountNodeSender.graceLogicalMailboxID)
        await controller.prepare(readOnly: false, mailAuthority: model.mailAuthority, requiresMailAuthority: true)
        XCTAssertFalse(controller.hasUnsavedComposer)
        ada.composerActivity.update(hasUnsavedOpenComposer: false)
        ada.composerActivity.update(hasUnsavedOpenComposer: true)
        XCTAssertFalse(controller.hasUnsavedComposer)
        controller.runtime?.composerActivity.update(hasUnsavedOpenComposer: true)
        XCTAssertTrue(controller.hasUnsavedComposer)
        await controller.shutdown()
        XCTAssertFalse(controller.hasUnsavedComposer)
    }

    /// A notification tap waits until an unsaved composer is saved or closed, and then
    /// opens once; a newer tap replaces the waiting one.
    @MainActor
    func testMobileNotificationTapWaitsUntilTheUnsavedComposerIsSavedOrClosed() async throws {
        var opened: [MobileNotificationOpenRequest] = []
        let gate = MobileNotificationTapGate { opened.append($0) }
        let request = MobileNotificationOpenRequest(token: "token-1", logicalMailboxID: MobileTwoAccountNodeSender.graceLogicalMailboxID)

        gate.setComposerHasUnsavedChanges(true)
        gate.handle(request)
        XCTAssertTrue(opened.isEmpty)
        XCTAssertTrue(gate.hasDeferredOpen)

        // A newer tap replaces the waiting one.
        let newer = MobileNotificationOpenRequest(token: "token-2", logicalMailboxID: nil)
        gate.handle(newer)
        gate.setComposerHasUnsavedChanges(false)
        XCTAssertEqual(opened, [newer])
        XCTAssertFalse(gate.hasDeferredOpen)

        gate.setComposerHasUnsavedChanges(true)
        gate.setComposerHasUnsavedChanges(false)
        XCTAssertEqual(opened, [newer], "a waiting tap opens once")
        // With no unsaved composer a tap opens at once; a malformed token never does.
        gate.handle(request)
        gate.handle(MobileNotificationOpenRequest(token: "bad\ntoken", logicalMailboxID: nil))
        XCTAssertEqual(opened, [newer, request])
    }

    func testMobileSwitchHoldStatusNamesTheWaitAndOffersDismissOnlyForFailure() {
        XCTAssertEqual(MobileMailRuntimeSwitchHold.finishingSend.statusText, "Finishing send…")
        XCTAssertFalse(MobileMailRuntimeSwitchHold.finishingSend.canDismiss)
        XCTAssertEqual(MobileMailRuntimeSwitchHold.sendFailed.statusText, "Couldn’t send. Open the draft or dismiss to switch.")
        XCTAssertTrue(MobileMailRuntimeSwitchHold.sendFailed.canDismiss)
        XCTAssertEqual(MobileMailRuntimeSwitchHold.statusIdentifier, "mail-account.switch-hold")
        XCTAssertEqual(MobileMailRuntimeSwitchHold.dismissIdentifier, "mail-account.switch-hold.dismiss")
    }

    @MainActor
    func testMobilePendingSendSwitchHoldIsPublishedUntilTheSendSettles() async throws {
        let base = MobileTwoAccountNodeSender()
        let model = MobileTestNodeAuthorities(sender: base)
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let gate = MobileUndoSendGate()
        let controller = Self.fakeRuntimeController(undoSendSleep: { _ in try await gate.wait() })
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertNil(controller.switchHold)
        XCTAssertEqual(controller.runtime?.undoSend.schedule(draft: Self.draft(from: "ada@example.test"), restoring: Self.restoreSnapshot), true)
        await gate.waitUntilWaiting()

        // A readOnly flip on the same account waits too, and says so.
        let flipping = Task { await controller.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true) }
        try await Self.waitUntil { controller.switchHold == .finishingSend }
        XCTAssertTrue(controller.isDeferringForPendingSend)
        await gate.release()
        await flipping.value
        XCTAssertNil(controller.switchHold)
        XCTAssertFalse(controller.isDeferringForPendingSend)
    }

    @MainActor
    func testMobileRuntimeGenerationAdvancesWheneverThePublishedRuntimeChanges() async throws {
        let model = MobileTestNodeAuthorities(sender: MobileTwoAccountNodeSender())
        await model.refreshMailAccounts()
        let adaAuthority = try XCTUnwrap(model.mailAuthority)
        let controller = Self.fakeRuntimeController()
        var generations: [UInt64] = [controller.runtimeGeneration]

        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        generations.append(controller.runtimeGeneration)
        // The same inputs keep the runtime and its view identity.
        await controller.prepare(readOnly: false, mailAuthority: adaAuthority, requiresMailAuthority: true)
        XCTAssertEqual(controller.runtimeGeneration, generations.last)
        // The same authority rebuilt read-only is a new runtime: a new identity.
        await controller.prepare(readOnly: true, mailAuthority: adaAuthority, requiresMailAuthority: true)
        generations.append(controller.runtimeGeneration)
        await model.selectMailAccount(MobileTwoAccountNodeSender.graceLogicalMailboxID)
        await controller.prepare(readOnly: true, mailAuthority: model.mailAuthority, requiresMailAuthority: true)
        generations.append(controller.runtimeGeneration)
        await controller.shutdown()
        generations.append(controller.runtimeGeneration)

        XCTAssertEqual(generations, generations.sorted())
        XCTAssertEqual(Set(generations).count, generations.count, "every published runtime has its own identity")
    }

    @MainActor
    func testMobileRuntimeScopedContentDropsStateObjectsOfThePreviousRuntime() async throws {
        let host = MobileScopedHost()
        let hosting = UIHostingController(rootView: MobileScopedHostView(host: host))
        let window: UIWindow
        if let scene = UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first {
            window = UIWindow(windowScene: scene)
        } else {
            window = UIWindow(frame: CGRect(x: 0, y: 0, width: 320, height: 480))
        }
        window.rootViewController = hosting
        window.isHidden = false
        defer { window.isHidden = true }
        func render() async throws {
            let before = host.renderedTags.count
            try await Self.waitUntil {
                hosting.view.setNeedsLayout()
                hosting.view.layoutIfNeeded()
                return host.renderedTags.count > before
            }
        }
        try await render()
        XCTAssertEqual(host.renderedTags.last, 1)

        // A new runtime under the same identity keeps the old state objects:
        // the failure the identity exists to prevent.
        host.runtimeTag = 2
        try await render()
        XCTAssertEqual(host.renderedTags.last, 1)

        // A new generation rebuilds them from the new runtime, with no
        // intermediate empty render.
        host.runtimeTag = 3
        host.generation = 2
        try await render()
        XCTAssertEqual(host.renderedTags.last, 3)
    }

    func testMobileAuthorityReferenceNeverMatchesAReleasedAuthorityAtAReusedAddress() {
        let reference: MobileMailAuthorityReference
        let releasedAddress: ObjectIdentifier
        do {
            let authority = MobileAuthorityStandIn()
            reference = MobileMailAuthorityReference(object: authority)
            releasedAddress = ObjectIdentifier(authority)
            XCTAssertTrue(reference.refers(toObject: authority))
            XCTAssertFalse(reference.refers(toObject: MobileAuthorityStandIn()))
            XCTAssertFalse(reference.refers(toObject: nil))
        }
        // Allocate until an object lands on the released address (usually at once).
        var sawReuse = false
        for _ in 0..<1_000 {
            let candidate = MobileAuthorityStandIn()
            XCTAssertFalse(reference.refers(toObject: candidate))
            if ObjectIdentifier(candidate) == releasedAddress {
                sawReuse = true
                break
            }
        }
        if !sawReuse { print("note: allocator did not reuse the released address") }

        let unbound = MobileMailAuthorityReference(object: nil)
        XCTAssertTrue(unbound.refers(toObject: nil))
        XCTAssertFalse(unbound.refers(toObject: MobileAuthorityStandIn()))
    }

    func testMobileNotificationOpenRequestReadsLogicalMailboxFromEnvelope() throws {
        let mailbox = MobileTwoAccountNodeSender.graceLogicalMailboxID
        let producer = P256.Signing.PrivateKey()
        let recipient = P256.KeyAgreement.PrivateKey()
        let digest = Data(repeating: 0x5A, count: 32)
        let wire = try RichNotificationEnvelope.seal(
            recipientRoutingHandle: Data(repeating: 0x11, count: 32),
            recipientAgreementPublicKey: recipient.publicKey.x963Representation,
            recipientDeviceID: try AccountDeviceID("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"),
            producerDeviceID: try AccountDeviceID("11111111-2222-4333-8444-555555555555"),
            logicalMailboxID: mailbox.rawValue,
            trustEpoch: 1, trustRevision: 1, producerAssignmentGeneration: 1,
            trustHead: digest, policyVersion: 1, messageDigest: digest,
            replayID: Data(repeating: 0x6B, count: 32), collapseDigest: digest,
            mailboxToken: "mailbox", threadToken: "thread", messageToken: "message",
            sender: "Grace", subject: "Hello", preview: "", badge: 1,
            producerSigningPublicKey: producer.publicKey.x963Representation,
            sign: { try producer.signature(for: $0).rawRepresentation }
        )
        let request = try XCTUnwrap(MobileNotificationOpenRequest(userInfo: [
            "plainpost.deepLinkToken": "token-1",
            "plainpost.envelope": AccountWireCodec.encodeBase64URL(wire),
        ]))
        XCTAssertEqual(request.token, "token-1")
        XCTAssertEqual(request.logicalMailboxID, mailbox)

        let withoutEnvelope = try XCTUnwrap(MobileNotificationOpenRequest(userInfo: ["plainpost.deepLinkToken": "token-2"]))
        XCTAssertNil(withoutEnvelope.logicalMailboxID)
        let malformed = try XCTUnwrap(MobileNotificationOpenRequest(userInfo: ["plainpost.deepLinkToken": "token-3", "plainpost.envelope": "not-an-envelope"]))
        XCTAssertNil(malformed.logicalMailboxID)
        XCTAssertNil(MobileNotificationOpenRequest(userInfo: [:]))
    }

    private static let restoreSnapshot = ComposerRestoreSnapshot(
        to: "recipient@example.test", cc: "", bcc: "", subject: "Pending", bodyMarkdown: "body",
        presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: false
    )

    private static func draft(from: String) -> Draft {
        Draft(
            id: DraftID("pending-send"), accountID: AccountID("plainpost-account"),
            from: EmailAddress(from), to: [EmailAddress("recipient@example.test")],
            cc: [], bcc: [], subject: "Pending", bodyPlain: "body", createdBy: "test",
            aiGenerated: false, sourceThreadID: nil
        )
    }

    private static func fakeRuntimeController(
        recorder: MobileFakeRuntimeRecorder = MobileFakeRuntimeRecorder(),
        undoSendSleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) },
        sender: (any DirectComposerSending)? = nil,
        announce: @escaping @MainActor (String) -> Void = { _ in }
    ) -> MobileMailRuntimeController<MobileFakeMailRuntime> {
        MobileMailRuntimeController(
            makeRuntime: { _, authority in
                MobileFakeMailRuntime(mailAuthority: authority, recorder: recorder, undoSendSleep: undoSendSleep, sender: sender)
            },
            pollInterval: .milliseconds(10),
            announce: announce
        )
    }

    /// The logical mailbox of every delivery the stand-in runtimes made, in order (`MobileRecordingComposerSender`).
    private static func sendOperations(_ sender: MobileTwoAccountNodeSender) async throws -> [LogicalMailboxID] {
        _ = sender
        return MobileRecordingComposerSender.log.sends
    }

    /// Logical mailboxes of every scoped snapshot read, in request order.
    private static func snapshotReads(_ sender: MobileTwoAccountNodeSender) async throws -> [LogicalMailboxID] {
        try await sender.requests().filter { $0.path == "/v1/mail/snapshot" }.map {
            try NodeSyncMailModeCodec.decodeAccountSnapshotRequest($0.body).logicalMailboxID
        }
    }

    private static func waitUntilAsync(timeout: Duration = .seconds(3), _ condition: @MainActor () async -> Bool) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: timeout)
        while !(await condition()) {
            guard clock.now < deadline else {
                XCTFail("condition not met before timeout")
                throw CancellationError()
            }
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    private static func waitUntil(timeout: Duration = .seconds(3), _ condition: @MainActor () -> Bool) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: timeout)
        while !condition() {
            guard clock.now < deadline else {
                XCTFail("condition not met before timeout")
                throw CancellationError()
            }
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    static func nodeMessage(id: String) -> NodeSyncMessage {
        NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: [],
            from: [NodeSyncAddress(displayName: "Sender", mailbox: "sender@example.com")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: id,
            inReplyTo: [], labels: ["inbox"], receivedAt: "2026-09-14T10:00:00Z", references: [],
            replyTo: [], sentAt: "2026-09-14T10:00:00Z", subject: "Subject \(id)",
            textBody: NodeSyncBody(state: .complete, value: "Body"), threadID: "thread-\(id)",
            to: [NodeSyncAddress(displayName: "Recipient", mailbox: "recipient@example.com")]
        )
    }
}

/// Wraps the C7 copy without changing it: serves per-account snapshot
/// messages (after the copy has enforced ownership) and can hold the first
/// account-catalog read or the first scoped snapshot read open to exercise
/// fencing.
private actor MobileScriptedNodeSender: NodeSessionRequestSending, NodeMutationOperationSigning, NodeAuthorityEpochUpdating {
    private let base: MobileTwoAccountNodeSender
    private let messages: [LogicalMailboxID: [NodeSyncMessage]]
    private var gatedPath: String?
    private var gateStarted = false
    private var gateReleased = false
    private var gate: CheckedContinuation<Void, Never>?

    init(
        base: MobileTwoAccountNodeSender,
        messages: [LogicalMailboxID: [NodeSyncMessage]] = [:],
        gateFirstAccountsRead: Bool = false,
        gateFirstSnapshotRead: Bool = false
    ) {
        self.base = base
        self.messages = messages
        gatedPath = gateFirstAccountsRead ? "/v1/mail/accounts" : (gateFirstSnapshotRead ? "/v1/mail/snapshot" : nil)
    }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        if path == gatedPath {
            gatedPath = nil
            gateStarted = true
            if !gateReleased { await withCheckedContinuation { gate = $0 } }
        }
        let response = try await base.send(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
        guard path == "/v1/mail/snapshot", response.statusCode == 200 else { return response }
        let request = try NodeSyncMailModeCodec.decodeAccountSnapshotRequest(body)
        let page = try NodeSyncSnapshotPage(messages: messages[request.logicalMailboxID] ?? [], nextCursor: "", revision: "1")
        return NodeHTTPResponse(statusCode: 200, url: response.url, headers: [:], body: try NodeSyncCodec.encodeSnapshotPage(page))
    }

    nonisolated func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {
        try base.setAuthorityEpoch(epoch, for: logicalMailboxID)
    }

    nonisolated func signMutation(variant: NodeSyncOperationVariant, logicalMailboxID: LogicalMailboxID, idempotencyKey: String, issuedAt: String) throws -> Data {
        try base.signMutation(variant: variant, logicalMailboxID: logicalMailboxID, idempotencyKey: idempotencyKey, issuedAt: issuedAt)
    }

    /// Bounded, so a regression that never reaches the gate fails instead of hanging.
    func waitUntilGateStarted(timeout: Duration = .seconds(3)) async {
        await mobileWaitOrFail("gated Node request never arrived", timeout: timeout) { gateStarted }
    }

    func releaseGate() {
        gateReleased = true
        gate?.resume()
        gate = nil
    }
}

/// The Node's current account catalog, as the mail root reads it while a
/// runtime replacement waits.
@MainActor
private final class MobileListedAccountsBox {
    private var listed: Set<LogicalMailboxID>

    init(_ listed: Set<LogicalMailboxID>) { self.listed = listed }

    func contains(_ id: LogicalMailboxID) -> Bool { listed.contains(id) }

    func remove(_ id: LogicalMailboxID) { listed.remove(id) }
}

/// VoiceOver announcements the runtime controller posted.
@MainActor
private final class MobileAccessibilityAnnouncementRecorder {
    private(set) var messages: [String] = []

    func append(_ message: String) { messages.append(message) }
}

/// Records what the runtime model builds and shuts down; can hold the next
/// shutdown open to exercise preparation fencing.
@MainActor
private final class MobileFakeRuntimeRecorder {
    private(set) var madeAuthorities: [ObjectIdentifier?] = []
    private(set) var shutdownAuthorities: [ObjectIdentifier?] = []
    var nextShutdownGate: MobileLaunchShutdownGate?

    func made(_ authority: (any PlainpostMailAuthority)?) {
        madeAuthorities.append(authority.map { ObjectIdentifier($0 as AnyObject) })
    }

    func shutdown(_ authority: (any PlainpostMailAuthority)?) async {
        shutdownAuthorities.append(authority.map { ObjectIdentifier($0 as AnyObject) })
        if let gate = nextShutdownGate {
            nextShutdownGate = nil
            await gate.drain()
        }
    }
}

/// A mail runtime stand-in that owns a real `UndoSendCoordinator` delivering
/// through its authority, exactly as `PlainpostAppRuntime` does, without
/// opening a mail store.
@MainActor
private final class MobileFakeMailRuntime: MobileMailRuntime {
    let mailAuthority: (any PlainpostMailAuthority)?
    let undoSend: UndoSendCoordinator
    private let recorder: MobileFakeRuntimeRecorder

    init(
        mailAuthority: (any PlainpostMailAuthority)?,
        recorder: MobileFakeRuntimeRecorder,
        undoSendSleep: @escaping @Sendable (Duration) async throws -> Void,
        sender: (any DirectComposerSending)? = nil
    ) {
        self.mailAuthority = mailAuthority
        self.recorder = recorder
        undoSend = UndoSendCoordinator(
            // A Node authority signs no mail of its own since P6-h1 (the core's client sends): the stand-in
            // records which account's runtime delivered.
            sender: sender ?? MobileRecordingComposerSender(
                logicalMailboxID: MobileMailAuthorityReference.scopedAccount(of: mailAuthority)?.logicalMailboxID),
            sleep: undoSendSleep
        )
        recorder.made(mailAuthority)
    }

    var isSendPending: Bool { undoSend.isSendPending }
    var sendPendingPublisher: AnyPublisher<Bool, Never> { undoSend.sendPendingPublisher }
    var hasFailedSend: Bool { undoSend.hasFailedSend }
    func dismissFailedSend() { undoSend.dismissFailedSend() }
    let composerActivity = PlainpostComposerActivity()
    var unsavedOpenComposerPublisher: AnyPublisher<Bool, Never> { composerActivity.unsavedOpenComposerPublisher }
    func shutdown() async { await recorder.shutdown(mailAuthority) }
}

/// Records the authority of the runtime that was current each time a switch committed.
@MainActor
private final class MobileCommitRecorder {
    private(set) var authorities: [ObjectIdentifier?] = []
    func record(_ authority: (any PlainpostMailAuthority)?) {
        authorities.append(authority.map { ObjectIdentifier($0 as AnyObject) })
    }
}

/// Stands in for the undo window: holds every sleep until released and counts
/// deliveries that wake up cancelled (undone).
private actor MobileUndoSendGate {
    private var released = false
    private var waiting = 0
    private var continuations: [CheckedContinuation<Void, Never>] = []
    private(set) var cancelledWakeups = 0

    func wait() async throws {
        if !released {
            waiting += 1
            await withCheckedContinuation { continuations.append($0) }
        }
        if Task.isCancelled {
            cancelledWakeups += 1
            throw CancellationError()
        }
    }

    func waitUntilWaiting(timeout: Duration = .seconds(3)) async {
        await mobileWaitOrFail("undo window never started", timeout: timeout) { waiting > 0 }
    }

    func release() {
        released = true
        continuations.forEach { $0.resume() }
        continuations.removeAll()
    }
}

/// Waits for `condition` up to `timeout`, then records a test failure.
private func mobileWaitOrFail(
    _ message: String,
    timeout: Duration,
    isolation: isolated (any _Concurrency.Actor)? = #isolation,
    file: StaticString = #filePath,
    line: UInt = #line,
    _ condition: () -> Bool
) async {
    let clock = ContinuousClock()
    let deadline = clock.now.advanced(by: timeout)
    while !condition() {
        guard clock.now < deadline else {
            XCTFail("timed out: \(message)", file: file, line: line)
            return
        }
        try? await Task.sleep(for: .milliseconds(10))
    }
}

/// A delivery that always fails, as a Node rejecting the send would.
/// Records the account (logical mailbox) of the runtime that delivered each send.
private struct MobileRecordingComposerSender: DirectComposerSending {
    final class Log: @unchecked Sendable {
        private let lock = NSLock()
        private var recorded: [LogicalMailboxID] = []
        var sends: [LogicalMailboxID] { lock.withLock { recorded } }
        func record(_ id: LogicalMailboxID) { lock.withLock { recorded.append(id) } }
        func reset() { lock.withLock { recorded = [] } }
    }
    static let log = Log()

    let logicalMailboxID: LogicalMailboxID?

    func send(draft: Draft) async throws -> DirectComposerSendResult {
        if let logicalMailboxID { Self.log.record(logicalMailboxID) }
        return DirectComposerSendResult(messageID: "sent-\(draft.id.rawValue)", remoteSentCopyAppended: true)
    }
}

private struct MobileFailingComposerSender: DirectComposerSending {
    func send(draft: Draft) async throws -> DirectComposerSendResult {
        throw PlainpostError.validationFailed("delivery rejected")
    }
}

@MainActor
private final class MobileScopedProbe: ObservableObject {
    let runtimeTag: Int
    init(runtimeTag: Int) { self.runtimeTag = runtimeTag }
}

/// Stands in for the mail root: `runtimeTag` is the runtime a view is built
/// from, `generation` the identity the root gives that runtime's content.
@MainActor
private final class MobileScopedHost: ObservableObject {
    @Published var generation: UInt64 = 1
    @Published var runtimeTag = 1
    var renderedTags: [Int] = []
}

/// Like `PlainpostRootView`, it takes its state objects from the runtime it
/// was built with; SwiftUI keeps the first ones for as long as its identity lasts.
private struct MobileScopedProbeView: View {
    @StateObject private var probe: MobileScopedProbe
    private let host: MobileScopedHost

    init(runtimeTag: Int, host: MobileScopedHost) {
        _probe = StateObject(wrappedValue: MobileScopedProbe(runtimeTag: runtimeTag))
        self.host = host
    }

    var body: some View {
        host.renderedTags.append(probe.runtimeTag)
        return Text("runtime \(probe.runtimeTag) of \(host.runtimeTag)")
    }
}

private struct MobileScopedHostView: View {
    @ObservedObject var host: MobileScopedHost

    var body: some View {
        MobileMailRuntimeScoped(generation: host.generation) {
            MobileScopedProbeView(runtimeTag: host.runtimeTag, host: host)
        }
    }
}

private final class MobileAuthorityStandIn {}

/// A scoped Node authority (`NodeScopedMailAuthority`) as the account switch binds one: its account, nothing behind it
/// (P6-n2 deleted `PlainpostNodeMailAuthority`, which no production route built any more).
private final class MobileScopedTestAuthority: NodeScopedMailAuthority, @unchecked Sendable {
    let accountID: AccountID?
    let mailAccount: NodeMailAccount?
    var senderAddress: EmailAddress? { mailAccount.map { EmailAddress($0.providerIdentity) } }
    let snapshots: any MailSnapshotServing = Unused()
    let search: any MailSearchService = Unused()
    let messages: any MailMessageServing = Unused()
    let mutations: any MailMutationServing = Unused()
    let attachments: any MailAttachmentServing = Unused()

    init(accountID: AccountID, mailAccount: NodeMailAccount) {
        self.accountID = accountID
        self.mailAccount = mailAccount
    }

    private struct Unused: MailSnapshotServing, MailSearchService, MailMessageServing, MailMutationServing, MailAttachmentServing {
        func snapshot(after cursor: MailSearchCursor?, limit: Int) async throws -> MailSnapshotPage {
            MailSnapshotPage(messages: [], nextCursor: nil, revision: "0")
        }
        func search(_ request: MailSearchRequest) async throws -> MailSearchResponse { throw MailSearchError.unavailable }
        func suggestions(_ request: MailSearchSuggestionRequest) async throws -> [MailSearchSuggestionSection] { [] }
        func indexState() async -> MailSearchIndexState { .unavailable }
        func rebuildIndex() async throws {}
        func performMaintenanceIfDue(now: Date) async throws {}
        func message(id: MessageID) async throws -> MessageSummary { throw PlainpostError.notFound("none") }
        func apply(canonicalOperation: Data) async throws -> MailMutationResult { throw PlainpostError.notFound("none") }
        func attachment(id: String) async throws -> MailAttachmentStream { throw PlainpostError.notFound("none") }
    }
}

private actor MobileLaunchShutdownGate {
    private var started = false
    private var continuation: CheckedContinuation<Void, Never>?
    func drain() async { started = true; await withCheckedContinuation { continuation = $0 } }
    /// Bounded, so a regression that never drains fails instead of hanging.
    func waitUntilStarted(timeout: Duration = .seconds(3)) async {
        await mobileWaitOrFail("runtime shutdown never started", timeout: timeout) { started }
    }
    func finish() { continuation?.resume(); continuation = nil }
}

private actor MobileNoopNodeSender: NodeSessionRequestSending {
    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        NodeHTTPResponse(
            statusCode: 503,
            url: URL(string: "https://node.example.ts.net:443")!,
            headers: [:],
            body: Data()
        )
    }
}

/// The fixture Node's accounts as the Node path binds them: one scoped authority per
/// account (the primary until another is selected), kept while its account stays selected.
@MainActor
private final class MobileTestNodeAuthorities {
    static let accountID = AccountID("00112233-4455-6677-8899-aabbccddeeff")
    private let client: NodeSyncClient
    private(set) var mailAccounts: [NodeMailAccount] = []
    private var multiAccount = false
    private var selectedID: LogicalMailboxID?
    private var bound: [LogicalMailboxID: any PlainpostMailAuthority] = [:]
    /// The authority bound by the user's own account switch.
    private var userSelected = MobileMailAuthorityReference(nil)

    init(sender: any NodeSessionRequestSending) {
        client = NodeSyncClient(sender: sender)
    }

    /// The selected account's authority, nil before the catalog loads.
    var mailAuthority: (any PlainpostMailAuthority)? {
        guard let selected = mailAccounts.first(where: { $0.logicalMailboxID == selectedID })
            ?? mailAccounts.first(where: \.isPrimary) ?? mailAccounts.first else { return nil }
        if let authority = bound[selected.logicalMailboxID] { return authority }
        let authority: any PlainpostMailAuthority = MobileScopedTestAuthority(accountID: Self.accountID, mailAccount: selected)
        bound[selected.logicalMailboxID] = authority
        return authority
    }

    func refreshMailAccounts() async {
        guard let catalog = try? await NodeMailAccountCatalog.load(client) else { return }
        mailAccounts = catalog.accounts
        multiAccount = catalog.multiAccount
    }

    /// The user's own account switch: only a newly bound authority counts as one.
    func selectMailAccount(_ id: LogicalMailboxID) async {
        guard mailAccounts.contains(where: { $0.logicalMailboxID == id }) else { return }
        let previous = MobileMailAuthorityReference(mailAuthority)
        selectedID = id
        if let current = mailAuthority, !previous.refers(to: current) {
            userSelected = MobileMailAuthorityReference(current)
        }
    }

    func isUserSelectedMailAuthority(_ authority: (any PlainpostMailAuthority)?) -> Bool {
        authority != nil && userSelected.refers(to: authority)
    }
}

@MainActor
final class MobileMailHostTests: XCTestCase {
    /// An iPhone Pro Max is regular width in landscape; the shell must not depend on it.
    func testIPhoneUsesTheMobileShellInEveryOrientation() {
        XCTAssertTrue(MobileMailRootView.usesMobileShell(idiom: .phone))
        XCTAssertFalse(MobileMailRootView.usesMobileShell(idiom: .pad))
    }

    /// Pull to refresh is rebuilt when first-run setup turns into a Direct account, when the
    /// account turns read-only, and when the app returns to the foreground.
    func testPullToRefreshIsRebuiltWhenItsInputsChange() {
        let direct = MobileMailRoute.allDirect
        let setup = MobileMailRootView.mobileSyncActionKey(route: .localSetup, readOnly: false, scenePhase: .active)
        let active = MobileMailRootView.mobileSyncActionKey(route: direct, readOnly: false, scenePhase: .active)
        let readOnly = MobileMailRootView.mobileSyncActionKey(route: direct, readOnly: true, scenePhase: .active)
        let background = MobileMailRootView.mobileSyncActionKey(route: direct, readOnly: false, scenePhase: .background)
        XCTAssertEqual(Set([setup, active, readOnly, background]).count, 4)
        XCTAssertEqual(active, MobileMailRootView.mobileSyncActionKey(route: direct, readOnly: false, scenePhase: .active))
    }

    /// Compose's From names the selected account, so switching between two accounts, with
    /// the count unchanged, changes it.
    func testFromAddressFollowsTheSelectedAccount() {
        let first = Account(id: AccountID("a-direct"), displayName: "Personal", email: EmailAddress("a@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        let second = Account(id: AccountID("b-direct"), displayName: "Work", email: EmailAddress("b@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        XCTAssertEqual(MobileMailRootView.fromAddress(accountCount: 2, selectedAccountID: first.id, accounts: [first, second]), "a@example.test")
        XCTAssertEqual(MobileMailRootView.fromAddress(accountCount: 2, selectedAccountID: second.id, accounts: [first, second]), "b@example.test")
        XCTAssertNil(MobileMailRootView.fromAddress(accountCount: 1, selectedAccountID: first.id, accounts: [first]))
        XCTAssertNil(MobileMailRootView.fromAddress(accountCount: 2, selectedAccountID: nil, accounts: [first, second]))
    }

    /// Retry goes to the host's retry, which restarts a sync still running; pull to refresh
    /// joins it. A host that sets no retry retries through its sync.
    @MainActor
    func testRetryUsesTheHostsRetryAndPullToRefreshItsSync() async {
        let environment = MobileMailEnvironment()
        var calls: [String] = []
        environment.syncAction = { calls.append("sync") }
        await environment.retrySync()
        environment.retryAction = { calls.append("retry") }
        await environment.retrySync()
        await environment.sync()
        XCTAssertEqual(calls, ["sync", "retry", "sync"])
    }

    func testHostActivitiesDescribeTheDirectSync() {
        XCTAssertEqual(
            MobileMailRootView.hostActivities(accountTitle: "me@x.example", isSyncing: false, failure: "Mail sync failed.",
                                              historyMailbox: nil, downloaded: 0, total: nil),
            [MobileHostActivity(kind: .failed, accountTitle: "me@x.example", detail: "Mail sync failed.")]
        )
        XCTAssertEqual(
            MobileMailRootView.hostActivities(accountTitle: "me@x.example", isSyncing: true, failure: nil,
                                              historyMailbox: "INBOX", downloaded: 10, total: 40),
            [MobileHostActivity(kind: .syncing, accountTitle: "me@x.example", detail: "Inbox · 10 of 40", fraction: 0.25)]
        )
        XCTAssertEqual(
            MobileMailRootView.hostActivities(accountTitle: "me@x.example", isSyncing: false, failure: nil,
                                              historyMailbox: nil, downloaded: 0, total: nil),
            []
        )
    }

    /// Ledger Task 7: any line to show gives a different key than `noMobileBannerKey`.
    /// (`noMobileBannerKey` is itself defined as `mobileBannerKey(nil, false, false)`, so
    /// comparing that same call's result to it would be a tautology — task-3-review Minor 7,
    /// Ruling 8 — hence no separate "empty" case here.)
    func testTheBannerIsEmptyOnlyWithNothingToShow() {
        for key in [
            MobileMailRootView.mobileBannerKey(switchHold: .finishingSend, hasReleasedFailedSend: false, hasDeferredNotificationOpen: false),
            MobileMailRootView.mobileBannerKey(switchHold: nil, hasReleasedFailedSend: true, hasDeferredNotificationOpen: false),
            MobileMailRootView.mobileBannerKey(switchHold: nil, hasReleasedFailedSend: false, hasDeferredNotificationOpen: true),
        ] {
            XCTAssertNotEqual(key, MobileMailRootView.noMobileBannerKey)
        }
    }

    /// Ledger Task 7: the stalled-sync line shows on iPhone, under the running sync.
    func testHostActivitiesCarryTheStalledSyncNotice() {
        XCTAssertEqual(
            MobileMailRootView.hostActivities(accountTitle: "me@x.example", isSyncing: true, failure: nil,
                                              historyMailbox: nil, downloaded: 0, total: nil,
                                              notice: "Mail sync is still in progress."),
            [MobileHostActivity(kind: .syncing, accountTitle: "me@x.example", detail: "Mail sync is still in progress.")]
        )
        XCTAssertEqual(
            MobileMailRootView.hostActivities(accountTitle: "me@x.example", isSyncing: false, failure: "Mail sync failed.",
                                              historyMailbox: nil, downloaded: 0, total: nil,
                                              notice: "Mail sync is still in progress."),
            [MobileHostActivity(kind: .failed, accountTitle: "me@x.example", detail: "Mail sync failed.")],
            "a failure replaces the notice"
        )
    }
}

@MainActor
private final class ReaderFoldHeight: ObservableObject {
    @Published var value: CGFloat = 180
}

/// The reader as the conversation lays it out: as tall as the page last asked to be.
private struct ReaderFoldHost: View {
    let html: String
    var allowsRemoteContent = false
    @ObservedObject var height: ReaderFoldHeight

    var body: some View {
        ScrollView {
            HTMLMessageView(
                html: html,
                allowsRemoteContent: allowsRemoteContent,
                foldsQuotedHistory: true,
                contentHeight: $height.value
            )
                .frame(maxWidth: .infinity)
                .frame(height: height.value)
        }
    }
}

final class ReaderQuotedHistoryFoldTests: XCTestCase {
    /// Showing a message's quoted history and folding it again leaves the message as short as
    /// it was, whether the mail lays out in standards mode or, with its own `<html>` and no
    /// doctype, in quirks mode, where the page is always as tall as its view.
    @MainActor
    func testFoldingTheQuotedHistoryAgainGivesItsSpaceBack() async throws {
        let reply = "<p>Guten Tag, der Termin ist gebucht.</p><hr><p><b>Von:</b> Oleh<br><b>Gesendet:</b> Mittwoch</p>"
            + String(repeating: "<p>Earlier message line</p>", count: 60)
        for html in [reply, "<html><body>\(reply)</body></html>"] {
            let height = ReaderFoldHeight()
            let hosting = UIHostingController(rootView: ReaderFoldHost(html: html, height: height))
            let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
            let window = UIWindow(windowScene: scene)
            window.rootViewController = hosting
            window.makeKeyAndVisible()
            defer { window.isHidden = true }

            func webView(in view: UIView) -> WKWebView? {
                (view as? WKWebView) ?? view.subviews.lazy.compactMap(webView(in:)).first
            }
            func settledHeight() async throws -> CGFloat {
                var last = CGFloat.nan
                for _ in 0..<40 {
                    try await Task.sleep(for: .milliseconds(250))
                    if height.value == last { return last }
                    last = height.value
                }
                return last
            }
            let toggle = "document.querySelector('[data-plainpost-quoted-history]')"
            var loaded: WKWebView?
            for _ in 0..<100 where loaded == nil {
                try await Task.sleep(for: .milliseconds(100))
                guard let candidate = webView(in: hosting.view),
                      (try? await candidate.evaluateJavaScript("\(toggle) !== null") as? Bool) == true else { continue }
                loaded = candidate
            }
            let reader = try XCTUnwrap(loaded, "the message never loaded with a fold")

            let folded = try await settledHeight()
            XCTAssertLessThan(folded, 400, html)
            _ = try await reader.evaluateJavaScript("\(toggle).click(); true")
            let shown = try await settledHeight()
            XCTAssertGreaterThan(shown, folded + 1_000, html)
            _ = try await reader.evaluateJavaScript("\(toggle).click(); true")
            let refolded = try await settledHeight()
            XCTAssertEqual(refolded, folded, accuracy: 2, html)
        }
    }
}

final class ReaderProcessEndTests: XCTestCase {
    /// iOS ends a suspended app's web content process. Back in the app, the open message shows
    /// again instead of an empty reader at its old height.
    @MainActor
    func testTheOpenMessageShowsAgainAfterItsWebContentProcessEnds() async throws {
        let hosting = UIHostingController(rootView: ReaderFoldHost(html: "<p>Quick question about the API</p>", height: ReaderFoldHeight()))
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
        let window = UIWindow(windowScene: scene)
        window.rootViewController = hosting
        window.makeKeyAndVisible()
        defer { window.isHidden = true }

        func webView(in view: UIView) -> WKWebView? {
            (view as? WKWebView) ?? view.subviews.lazy.compactMap(webView(in:)).first
        }
        func shows(_ reader: WKWebView) async -> Bool {
            let text = try? await reader.evaluateJavaScript("document.body?.innerText || ''") as? String
            return text?.contains("Quick question") == true
        }
        var loaded: WKWebView?
        for _ in 0..<100 where loaded == nil {
            try await Task.sleep(for: .milliseconds(100))
            if let candidate = webView(in: hosting.view), await shows(candidate) { loaded = candidate }
        }
        let reader = try XCTUnwrap(loaded, "the message never loaded")

        let pid = try XCTUnwrap(reader.value(forKey: "_webProcessIdentifier") as? pid_t)
        XCTAssertGreaterThan(pid, 0)
        kill(pid, SIGKILL)
        // A script sent before WebKit reports the ended process never answers.
        try await Task.sleep(for: .milliseconds(500))
        var shownAgain = false
        for _ in 0..<50 where !shownAgain {
            shownAgain = await shows(reader)
            if !shownAgain { try await Task.sleep(for: .milliseconds(100)) }
        }
        XCTAssertTrue(shownAgain, "the reader stayed empty after its web content process ended")
    }
}

final class ReaderBrokenImageTests: XCTestCase {
    /// A shown image that fails to load leaves no broken-image glyph: the reader hides it, as
    /// it does Kaffeemacher's logo, whose address is the shop's home page.
    @MainActor
    func testAShownImageThatFailsToLoadIsHidden() async throws {
        for html in ["<img class=\"logo\" src=\"https://plainpost-test.invalid/\" width=\"160\"><p>Wie zufrieden bist du?</p>"] {
            let hosting = UIHostingController(rootView: ReaderFoldHost(html: html, allowsRemoteContent: true, height: ReaderFoldHeight()))
            let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
            let window = UIWindow(windowScene: scene)
            window.rootViewController = hosting
            window.makeKeyAndVisible()
            defer { window.isHidden = true }

            func webView(in view: UIView) -> WKWebView? {
                (view as? WKWebView) ?? view.subviews.lazy.compactMap(webView(in:)).first
            }
            let logo = "document.querySelector('img.logo')"
            var settled: WKWebView?
            for _ in 0..<150 where settled == nil {
                try await Task.sleep(for: .milliseconds(100))
                guard let candidate = webView(in: hosting.view),
                      (try? await candidate.evaluateJavaScript("\(logo) !== null && \(logo).complete") as? Bool) == true
                else { continue }
                settled = candidate
            }
            let reader = try XCTUnwrap(settled, "the logo never finished loading")
            // `complete` turns true before the error handler has run.
            var display: String?
            for _ in 0..<50 where display != "none" {
                display = try await reader.evaluateJavaScript("getComputedStyle(\(logo)).display") as? String
                if display != "none" { try await Task.sleep(for: .milliseconds(100)) }
            }
            XCTAssertEqual(display, "none", "the reader drew a broken-image glyph for the logo")
        }
    }

    /// However an image fails, and whether it fails before the reader's script runs or after:
    /// through the app's own fetch, through WebKit, undecodable, or a name that means nothing.
    @MainActor
    func testEveryKindOfFailedImageIsHidden() async throws {
        func webView(in view: UIView) -> WKWebView? {
            (view as? WKWebView) ?? view.subviews.lazy.compactMap(webView(in:)).first
        }
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
        let sources = ["https://plainpost-test.invalid/", "http://plainpost-test.invalid/", "data:image/png;base64,AAAA", "cid:nothing@here",
                       "plainpost-image:notaurl", "https://127.0.0.1:1/x.png"]
        for source in sources + sources {
            let html = "<img class=\"logo\" src=\"\(source)\" width=\"160\"><p>Wie zufrieden bist du?</p>"
            let hosting = UIHostingController(rootView: ReaderFoldHost(html: html, allowsRemoteContent: true, height: ReaderFoldHeight()))
            let window = UIWindow(windowScene: scene)
            window.rootViewController = hosting
            window.makeKeyAndVisible()
            defer { window.isHidden = true }
            var display: String?
            for _ in 0..<100 where display != "none" {
                try await Task.sleep(for: .milliseconds(50))
                guard let reader = webView(in: hosting.view) else { continue }
                display = (try? await reader.evaluateJavaScript("getComputedStyle(document.querySelector('img.logo')).display")) as? String
            }
            XCTAssertEqual(display, "none", source)
        }
    }
}

@MainActor
private final class ReaderFitWidth: ObservableObject {
    @Published var value: CGFloat
    @Published var height: CGFloat = 180
    init(_ value: CGFloat) { self.value = value }
}

/// The reader in a column whose width can change after the message has loaded.
private struct ReaderFitHost: View {
    let html: String
    @ObservedObject var width: ReaderFitWidth

    var body: some View {
        ScrollView {
            HTMLMessageView(html: html, allowsRemoteContent: false, contentHeight: $width.height)
                .frame(width: width.value, height: width.height)
        }
    }
}

final class HeldSendRowTests: XCTestCase {
    /// A send a pause held, as iPhone's row gets it: not sent, with the Node's words and Send Now.
    @MainActor
    func testAHeldSendReadsNotSentOnTheRow() throws {
        let content = ScheduledMailContent.send(ScheduledSendPayload(draftID: "drf_a", to: ["a@x.test"], subject: "S"))
        let job = ScheduledMailJob(jobID: "1", dueAt: Date(timeIntervalSince1970: 1_800_000_000), content: content,
                                   state: "failed", lastError: "Plainpost Sync was paused.")
        let problem = try XCTUnwrap(ScheduledMailModel.sendOutcomes([job])[DraftID("drf_a")]?.problem)
        XCTAssertEqual(problem, .notSent(reason: "Plainpost Sync was paused."))
        XCTAssertEqual("\(problem.title). \(problem.detail)", "Not sent. Plainpost Sync was paused.")
        XCTAssertTrue(problem.offersSendNow)
    }
}

/// The banner's Erase on iPhone: it sets `.confirming`, pushes Settings, and the real section's
/// dialog is what a person sees. Going back or closing the dialog leaves nothing confirming.
final class PlainpostSyncBannerEraseHostedTests: XCTestCase {
    @MainActor
    private final class Route: ObservableObject { @Published var path: [Int] = [] }

    private struct Shell: View {
        @ObservedObject var route: Route
        let sync: PlainpostSyncModel

        var body: some View {
            NavigationStack(path: $route.path) {
                Text("Mail").navigationDestination(for: Int.self) { _ in
                    Form { PlainpostSyncSettingsPanel(sync: sync, nodeAccounts: [], nodeFeatures: nil) }
                }
            }
        }
    }

    @MainActor
    private func spin(until done: () -> Bool, _ seconds: TimeInterval = 8) {
        let end = Date().addingTimeInterval(seconds)
        while !done(), Date() < end { RunLoop.main.run(until: Date().addingTimeInterval(0.05)) }
    }

    @MainActor
    private func presented(over root: UIViewController) -> UIViewController? {
        var found = root.presentedViewController
        for child in root.children where found == nil { found = presented(over: child) }
        return found
    }

    @MainActor
    func testTheBannersEraseShowsTheDialogAndNothingStaysConfirming() throws {
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, platform: .ios, turnOnOffered: true)
        let route = Route()
        sync.openSettings = { route.path = [1] }
        let hosting = UIHostingController(rootView: Shell(route: route, sync: sync))
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
        let window = UIWindow(windowScene: scene)
        window.rootViewController = hosting
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        spin(until: { false }, 0.3)

        sync.eraseFromBanner()
        XCTAssertEqual(sync.settingsModel().erase, .confirming)
        spin { presented(over: hosting) != nil }
        let dialog = try XCTUnwrap(presented(over: hosting), "the dialog appears on arriving at Settings")

        // The dialog's own Cancel.
        let alert = try XCTUnwrap(dialog as? UIAlertController, "\(type(of: dialog))")
        XCTAssertEqual(alert.title, PlainpostSyncCopy.eraseTitle)
        let cancel = try XCTUnwrap(alert.actions.first { $0.style == .cancel })
        typealias Handler = @convention(block) (UIAlertAction) -> Void
        let handler = unsafeBitCast(cancel.value(forKey: "handler") as AnyObject, to: Handler.self)
        alert.dismiss(animated: false) { handler(cancel) }
        spin { presented(over: hosting) == nil && sync.settingsModel().erase == .idle }
        XCTAssertNil(presented(over: hosting))
        XCTAssertEqual(sync.settingsModel().erase, .idle, "Cancel leaves nothing confirming")

        // Arrived, then back out of Settings: a later visit must not open an erase nobody asked for.
        sync.eraseFromBanner()
        spin(until: { false }, 0.1)
        route.path = []
        spin { sync.settingsModel().erase == .idle }
        XCTAssertEqual(sync.settingsModel().erase, .idle, "leaving Settings leaves nothing confirming")
        // iOS keeps a dialog already up when its page is taken away. Its Erase then does nothing.
        var finished = false
        let task = sync.settingsModel().requestErase()
        Task { await task.value; finished = true }
        spin { finished }
        XCTAssertEqual(sync.settingsModel().erase, .idle)
        presented(over: hosting)?.dismiss(animated: false)
    }
}

final class ReaderFitToWidthTests: XCTestCase {
    /// A wide email that loads before the reader has its final width (no width yet, or a
    /// wider one mid-transition) is fitted to the width it ends up with, nothing cut off.
    @MainActor
    func testAWideEmailRefitsWhenTheReaderWidthChangesAfterLoading() async throws {
        let html = "<table width=\"600\"><tr><td style=\"height:600px\">Wide newsletter</td></tr></table>"
        for initialWidth: CGFloat in [0, 1, 700] {
            let width = ReaderFitWidth(initialWidth)
            let hosting = UIHostingController(rootView: ReaderFitHost(html: html, width: width))
            let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
            let window = UIWindow(windowScene: scene)
            window.rootViewController = hosting
            window.makeKeyAndVisible()
            defer { window.isHidden = true }

            func webView(in view: UIView) -> WKWebView? {
                (view as? WKWebView) ?? view.subviews.lazy.compactMap(webView(in:)).first
            }
            var loaded: WKWebView?
            for _ in 0..<100 where loaded == nil {
                try await Task.sleep(for: .milliseconds(100))
                guard let candidate = webView(in: hosting.view),
                      (try? await candidate.evaluateJavaScript("document.readyState === 'complete' && document.querySelector('table') !== null") as? Bool) == true else { continue }
                loaded = candidate
            }
            let reader = try XCTUnwrap(loaded, "the message never loaded")
            try await Task.sleep(for: .milliseconds(300))

            width.value = 390
            try await Task.sleep(for: .milliseconds(800))
            let fitted = try await reader.evaluateJavaScript(
                "document.querySelector('table').getBoundingClientRect().right <= window.innerWidth + 1"
            ) as? Bool
            let detail = try await reader.evaluateJavaScript(
                "JSON.stringify({inner: window.innerWidth, right: document.querySelector('table').getBoundingClientRect().right, fit: document.body.style.transform})"
            ) as? String
            XCTAssertEqual(fitted, true, "loaded at width \(initialWidth): \(detail ?? "")")
            XCTAssertLessThan(width.height, 600, "loaded at width \(initialWidth): the reported height is the scaled email's")
        }
    }
}

/// Answers like the device Keychain before first unlock while `isLocked` is set.
private final class LockableAccountSecretStore: AccountSecretStoring, @unchecked Sendable {
    private let backing = InMemoryAccountSecretStore()
    var isLocked = false
    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? {
        if isLocked { throw AccountRuntimeError.secretUnavailable }
        return try backing.load(key)
    }
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws {
        if isLocked { throw AccountRuntimeError.secretUnavailable }
        try backing.replace(value, key: key, attributes: attributes)
    }
    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        if isLocked { throw AccountRuntimeError.secretUnavailable }
        return try backing.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes)
    }
    func delete(_ key: AccountSecretKey) throws {
        if isLocked { throw AccountRuntimeError.secretUnavailable }
        try backing.delete(key)
    }
}

/// A Sync Node account next to a Direct one on the iPhone: read state shows at once and an
/// HTML-only newsletter translates, as the Direct account's mail does.
@MainActor
final class SyncNodeAccountReadAndTranslateTests: XCTestCase {
    /// A device Sync Node whose answer to each change waits until `answer` is called.
    private actor HeldNodeMail: DeviceNodeMailBridging {
        private(set) var performed: [MailIntentKind] = []
        private var outcome: DeviceNodeMailOutcome = .confirmed
        private var waiter: CheckedContinuation<Void, Never>?
        private var holds = false

        func hold() { holds = true }
        func setOutcome(_ outcome: DeviceNodeMailOutcome) { self.outcome = outcome }
        func answer() { holds = false; waiter?.resume(); waiter = nil }

        func start() async {}
        func stop() async {}
        func wake() async {}
        func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> DeviceNodeMailOutcome {
            performed.append(kind)
            if holds { await withCheckedContinuation { waiter = $0 } }
            return outcome
        }
        func saveDraft(_ draft: Draft) async throws -> DeviceNodeMailOutcome { outcome }
        func send(_ draft: Draft) async throws -> DeviceNodeMailOutcome { outcome }
        func downloadCompleteHistory(for accountID: AccountID) async throws {}
        func accountStates() async -> [AccountID: DeviceNodeAccountState] { [:] }
    }

    private static let html = """
        <html><head><style>body{margin:0}</style></head><body><table width="600">
        \(String(repeating: "<tr><td><img src=\"https://img.example.com/schuh.jpg\"><h2>Neue Sneaker für den Herbst</h2><p>Entdecke jetzt die neuesten Modelle und sichere dir zehn Prozent Rabatt.</p></td></tr>", count: 60))
        </table></body></html>
        """

    private func fixture() throws -> URL {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("node-read-\(UUID().uuidString).sqlite")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        for (id, kind) in [("acc_direct", AccountMailSourceKind.direct), ("acc_node", .nodeBacked)] {
            let account = Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"),
                                  imapHost: "imap.example.com", smtpHost: "smtp.example.com")
            let source = try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                               logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("mb_\(id)"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: source
            )
            // An HTML-only newsletter: no text part.
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID("msg_\(id)"), threadID: ThreadID("thr_\(id)"),
                               from: EmailAddress("club@example.com"), subject: "Ochsner Shoes Club",
                               preview: "Neue Sneaker für den Herbst", smartCategory: .newsletter, labels: [],
                               isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "", bodyHTML: Self.html,
                               sentAt: Date(timeIntervalSince1970: 1_800_000_000)),
                metadata: IncomingMessageSearchMetadata(to: [account.email], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
            )
            if kind == .nodeBacked {
                // Moved to Sync Node, as an attach does.
                _ = try store.replaceMailSource(source.nodeBacked(
                    nodeID: "00112233-4455-6677-8899-aabbccddeeff",
                    logicalMailboxID: String(repeating: "A", count: 43),
                    providerIdentity: account.email.rawValue
                ), expectedGeneration: source.generation)
            }
        }
        return url
    }

    private func runtime(_ url: URL, _ bridge: HeldNodeMail) throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: url,
                // A test double for the bridge: the Node writes go through the store's DEBUG-only Swift
                // writer (the app's runtime gets the bridge's core writer, R4-F4).
                runtimeDependencies: IOSLocalMailRuntimeDependencies(
                    credentials: InMemoryCredentialVault(), deviceNodeMail: bridge, nodeMailWriter: { $0 }
                )
            ),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
    }

    /// Opening a Sync Node message is the person's `mail.mark_read` on the phone's writer core (which shows it read at
    /// once and holds it in its journal until the Node takes it), never a change through the device's Node session: a
    /// Node this iPhone has no session for alerted "Unable to mark as read" on every open. This runtime has no core,
    /// so the open fails as "Mail can't start" does, and nothing reaches the Node session.
    func testOpeningASyncNodeMessageGoesToTheCoreNotTheNodeSession() async throws {
        let url = try fixture()
        let bridge = HeldNodeMail()
        let runtime = try runtime(url, bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)

        do {
            try await runtime.openOwnedDirectMessage(MessageID("msg_acc_node"))
            XCTFail("opened without a core")
        } catch {
            // "Mail can't start" (`LocalOperationRuntime.mailRunsInCore`), in its own words.
            XCTAssertNotNil(error as? PlainpostError, "\(error)")
            XCTAssertNotEqual(MailSessionLog.readFailureMessage(for: error), "Plainpost couldn’t mark this message as read.")
        }
        let performed = await bridge.performed
        XCTAssertEqual(performed, [], "the open never goes through the device's Node session")
    }

    func testARefusedReadOnASyncNodeMessageShowsItUnreadAgain() async throws {
        let url = try fixture()
        let bridge = HeldNodeMail()
        await bridge.setOutcome(.failed("Your server refused this change."))
        let runtime = try runtime(url, bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.markRead, messageID: "msg_acc_node")
        guard case .failed = outcome else { return XCTFail("\(outcome)") }
        let store = try SQLiteMailStore(path: url.path)
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_acc_node"))?.isSeen, false)
        XCTAssertNil(try store.desiredSeenState(messageID: MessageID("msg_acc_node")))
    }

    func testASyncNodeNewsletterTranslatesLikeADirectOne() async throws {
        let url = try fixture()
        let previous = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_AI_PROVIDER"]
        setenv("PLAINPOST_UI_TEST_AI_PROVIDER", "deterministic", 1)
        defer {
            if let previous { setenv("PLAINPOST_UI_TEST_AI_PROVIDER", previous, 1) } else { unsetenv("PLAINPOST_UI_TEST_AI_PROVIDER") }
        }
        let runtime = try runtime(url, HeldNodeMail())
        defer { Task { await runtime.shutdown() } }
        let service = runtime.makeThreadTranslationService()
        for id in ["msg_acc_direct", "msg_acc_node"] {
            let start = Date()
            do {
                let result = try await service.translate(messageID: MessageID(id), targetLanguageID: "en", targetLanguageName: "English")
                XCTAssertTrue(result.isComplete, id)
            } catch {
                XCTFail("\(id) after \(Date().timeIntervalSince(start))s: \(error)")
                continue
            }
            XCTAssertLessThan(Date().timeIntervalSince(start), 10, id)
            XCTAssertNotNil(try service.cachedTranslation(messageID: MessageID(id), targetLanguageID: "en"), id)
        }
    }
}

private final class LockedFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Bool
    init(_ value: Bool) { stored = value }
    var value: Bool {
        get { lock.withLock { stored } }
        set { lock.withLock { stored = newValue } }
    }
}

/// "Badge doesn't update after I read mail or delete what was unread": only a Sync Node push
/// ever set the iPhone's badge. The app's badge reader over its own database follows reading
/// and moving unread inbox mail, with a windowed Sync Node account counting the Node's unread
/// conversations (its Inbox scrolls to all of them).
@MainActor
final class MobileAppIconBadgeTests: XCTestCase {
    private let actor = PlainpostCore.Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    func testTheBadgeFollowsReadingAndMovingUnreadInboxMail() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = IOSLocalDatabaseProtection.databaseURL(in: directory)
        try IOSLocalDatabaseProtection.prepare(url: url)
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let direct = Account(id: AccountID("badge-direct"), displayName: "Personal", email: EmailAddress("a@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        let node = Account(id: AccountID("badge-node"), displayName: "Purelymail", email: EmailAddress("p@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        for account in [direct, node] {
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            )
        }
        for (uid, seed) in [(direct, "badge_direct_1"), (direct, "badge_direct_2"), (node, "badge_node_1")].enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(seed.1), threadID: ThreadID("thr_\(seed.1)"), from: EmailAddress("sender@example.test"),
                               subject: "Hello", preview: "Hello", smartCategory: .personal, sentAt: Date(timeIntervalSince1970: Double(uid))),
                metadata: IncomingMessageSearchMetadata(to: [seed.0.email], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: seed.0.id, mailboxPath: "INBOX", uidValidity: 1, uid: uid + 1, notificationEligible: false
            )
        }
        let nodeID = "a5be1f45-6473-4d29-bc58-18b63f13b1ea"
        let logicalMailboxID = String(repeating: "A", count: 43)
        let nodeSource = try store.mailSource(accountID: node.id)
        try store.replaceMailSource(nodeSource.nodeBacked(nodeID: nodeID, logicalMailboxID: logicalMailboxID, providerIdentity: node.email.rawValue),
                                    expectedGeneration: nodeSource.generation)
        // The phone keeps 1 of the 40 unread inbox messages (30 conversations) the Node counts.
        try store.saveNodeMirrorUnreadCounts([NodeMirrorUnreadCount(mailboxPath: "INBOX", unread: 40, inbox: true, conversations: 30)],
                                             scope: NodeMirrorScope(accountID: node.id, nodeID: nodeID, logicalMailboxID: logicalMailboxID))

        let reader = MobileAppIconBadgeCount(databaseURL: url)
        var set: [Int] = []
        let controller = AppIconBadgeController(count: { reader.read() }, isAuthorized: { true }, setBadge: { set.append($0); return true })
        await controller.refresh()
        // Read here before the Node confirms, then archived.
        _ = try store.markSeen(MessageID("badge_node_1"), seen: true, actor: actor, schedulesDirectFlag: false)
        await controller.refresh()
        _ = try store.moveMessage(MessageID("badge_direct_1"), toMailboxPath: "Archive", actor: actor)
        await controller.refresh()
        await controller.refresh()

        // Every Inbox's unread conversations, as the Inbox lists them now that it scrolls to all of
        // the mail: 2 Direct and the Node's 30, then one read here, then one archived.
        XCTAssertEqual(set, [32, 31, 30])
    }

    func testNoDatabaseYetReadsNoCount() {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        XCTAssertNil(MobileAppIconBadgeCount(databaseURL: IOSLocalDatabaseProtection.databaseURL(in: directory)).read())
    }
}


final class MobileAttachmentStagingTests: XCTestCase {
    func testACameraPhotoAttachesAsAJPEGNamedForWhenItWasTaken() throws {
        let image = UIGraphicsImageRenderer(size: CGSize(width: 4, height: 4)).image { context in
            UIColor.red.setFill()
            context.fill(CGRect(x: 0, y: 0, width: 4, height: 4))
        }
        var components = DateComponents()
        (components.year, components.month, components.day) = (2026, 10, 23)
        (components.hour, components.minute, components.second) = (14, 5, 9)
        let date = try XCTUnwrap(Calendar.current.date(from: components))

        let url = try MobileAttachmentStaging.photo(image, takenAt: date)
        let attachment = try AttachmentImport.attachment(from: url)
        MobileAttachmentStaging.remove([url])

        XCTAssertEqual(attachment.filename, "Photo 2026-10-23 at 14.05.09.jpg")
        XCTAssertEqual(attachment.mimeType, "image/jpeg")
        XCTAssertFalse(attachment.data.isEmpty)
        XCTAssertFalse(FileManager.default.fileExists(atPath: url.deletingLastPathComponent().path))
    }

    func testCopiesKeepTheirNameInSeparateFolders() throws {
        let source = FileManager.default.temporaryDirectory.appendingPathComponent("IMG_0001.jpeg")
        try Data("x".utf8).write(to: source)
        addTeardownBlock { try? FileManager.default.removeItem(at: source) }

        let first = try MobileAttachmentStaging.copy(source)
        let second = try MobileAttachmentStaging.copy(source)
        addTeardownBlock { MobileAttachmentStaging.remove([first, second]) }

        XCTAssertEqual(first.lastPathComponent, "IMG_0001.jpeg")
        XCTAssertEqual(second.lastPathComponent, "IMG_0001.jpeg")
        XCTAssertNotEqual(first, second)
    }
}

/// The iPhone body editor's Undo (shake, the keyboard's undo, ⌘Z) after the composer replaces
/// the body wholesale: a template or kept AI text is one step Undo takes back; nothing can be
/// undone while AI ghost text shows; another draft starts the history afresh.
@MainActor
final class ComposeEditorUndoHostedTests: XCTestCase {
    private var windows: [UIWindow] = []

    override func tearDown() {
        windows.forEach { $0.isHidden = true }
        windows.removeAll()
        super.tearDown()
    }

    func testATemplateIsOneUndoableStep() throws {
        let (composer, controller, textView) = makeEditor()
        type("Hello", into: textView)
        XCTAssertEqual(composer.bodyMarkdown, "Hello")

        composer.applyTemplate(MailTemplate(id: "tpl_thanks", name: "Thanks", bodyMarkdown: "Thanks!",
                                            createdAt: Date(timeIntervalSince1970: 0)))
        controller.sync()
        XCTAssertTrue(textView.text.contains("Thanks!"))
        endEvent()

        let undo = try XCTUnwrap(textView.undoManager)
        XCTAssertTrue(undo.canUndo)
        undo.undo()
        XCTAssertEqual(textView.text, "Hello", "one Undo takes the template back, and only it")
        XCTAssertEqual(composer.bodyMarkdown, "Hello")
    }

    func testKeepingAIGhostTextIsOneUndoableStepAndUndoIsOffWhileItShows() throws {
        let (composer, controller, textView) = makeEditor()
        type("Draft", into: textView)
        let proposed = "Draft, finished by AI."
        composer.body.ghost = ComposeGhost(source: "Draft", proposed: proposed, range: NSRange(location: 5, length: 17),
                                           selectionAfterKeep: nil, keptMessage: "Finished")
        controller.sync()
        XCTAssertEqual(textView.text, proposed)
        XCTAssertNil(textView.undoManager, "no Undo while the ghost shows")

        composer.body.ghost = nil
        XCTAssertTrue(composer.applyAIDraftBody(proposed))
        controller.sync()
        endEvent()
        XCTAssertEqual(textView.text, proposed)
        let undo = try XCTUnwrap(textView.undoManager)
        undo.undo()
        XCTAssertEqual(textView.text, "Draft", "Undo takes the AI's text back in one step")
        XCTAssertEqual(composer.bodyMarkdown, "Draft")
    }

    func testAnotherDraftStartsTheHistoryAfresh() throws {
        let (composer, controller, textView) = makeEditor()
        type("Typed into the first draft", into: textView)
        composer.restore(from: ComposerRestoreSnapshot(
            to: "", cc: "", bcc: "", subject: "", bodyMarkdown: "Another draft", presentationMode: .newMessage,
            replyContext: nil, includesQuotedHistory: true))
        controller.sync()
        XCTAssertEqual(textView.text, "Another draft")
        XCTAssertEqual(textView.undoManager?.canUndo, false, "nothing recorded against the old text can be undone")
    }

    private func makeEditor() -> (ComposerViewModel, ComposeEditorController, ComposeUITextView) {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = ""
        let controller = ComposeEditorController()
        let textView = ComposeUITextView(usingTextLayoutManager: true)
        textView.frame = CGRect(x: 0, y: 0, width: 320, height: 200)
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 320, height: 480))
        let host = UIViewController()
        host.view.addSubview(textView)
        window.rootViewController = host
        window.isHidden = false
        windows.append(window)
        controller.attach(textView, composer: composer)
        XCTAssertTrue(textView.becomeFirstResponder())
        return (composer, controller, textView)
    }

    /// Typing, as the keyboard does it: through the text view, which records Undo.
    private func type(_ text: String, into textView: UITextView) {
        for character in text { textView.insertText(String(character)) }
        endEvent()
    }

    /// Ends the current event, as the run loop does between key presses and taps: the undo
    /// manager closes its group for it.
    private func endEvent() {
        RunLoop.current.run(mode: .default, before: Date().addingTimeInterval(0.05))
    }
}

/// Compose's hardware-keyboard shortcuts on the real iPhone/iPad compose sheet: the hidden
/// buttons are key commands iPadOS lists by name in the ⌘-hold overlay, and running them sends
/// (⌘↩) or reveals Bcc and moves to it (⇧⌘B). XCUITest can't press them: UI tests run with the
/// software keyboard, which types a synthesized ⇧⌘B as "b", so the key commands are run here.
@MainActor
final class ComposeKeyboardShortcutsHostedTests: XCTestCase {
    private var windows: [UIWindow] = []

    override func tearDown() {
        windows.forEach { $0.isHidden = true }
        windows.removeAll()
        super.tearDown()
    }

    func testTheShortcutsAreListedOnlyForWhatCanBeDone() throws {
        let (host, _, _) = makeSheet()
        let commands = keyCommands(in: host)
        func title(_ input: String, _ flags: UIKeyModifierFlags) -> String? {
            commands.first { $0.input == input && $0.modifierFlags == flags }.map { $0.discoverabilityTitle ?? $0.title }
        }
        XCTAssertEqual(title("\r", .command), "Send")
        XCTAssertEqual(title("b", [.command, .shift]), "Add Bcc")
        XCTAssertEqual(title("c", [.command, .shift]), "Add Cc")
        XCTAssertEqual(title("a", [.command, .shift]), "Attach Files")
        XCTAssertEqual(title("k", .command), "Compose Commands")
        XCTAssertEqual(title(UIKeyCommand.inputEscape, []), "Close")
        XCTAssertNil(title("l", [.command, .shift]), "no Send Later without your own server")
        XCTAssertNil(title("h", [.command, .shift]), "no Remind Me without your own server")
        XCTAssertNil(title("f", [.command, .shift]), "no Change From with one account")
        XCTAssertNil(title("j", .command), "no AI when AI is off")
        XCTAssertNil(title(";", .command), "no snippets without templates")
    }

    func testCommandReturnSends() throws {
        let (host, composer, scheduler) = makeSheet()
        try run("\r", .command, in: host)
        XCTAssertTrue(waitUntil { scheduler.drafts.count == 1 }, "⌘↩ sent")
        XCTAssertEqual(scheduler.drafts.first?.to.map(\.rawValue), ["ada@example.test"])
        XCTAssertTrue(composer.isSendScheduled)
    }

    /// ⇧⌘B runs Add Bcc (the sheet then shows Bcc and moves to it, as the palette's Add Bcc
    /// does). A test window doesn't build SwiftUI's text fields until one is edited, so the
    /// command is checked at the shortcut layer the sheet uses.
    func testShiftCommandBRunsAddBcc() throws {
        var ran: [String] = []
        let shortcuts = ComposeKeyboardShortcuts(
            available: [.addBcc, .addCc], canSend: false,
            run: { ran.append($0.rawValue) }, send: { ran.append("send") },
            togglePalette: { ran.append("palette") }, escape: { ran.append("escape") }
        )
        let host = UIHostingController(rootView: Color.clear.background { shortcuts })
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 320, height: 480))
        window.rootViewController = host
        window.makeKeyAndVisible()
        windows.append(window)
        _ = waitUntil(timeout: 0.5) { false }
        try run("b", [.command, .shift], in: host)
        XCTAssertTrue(waitUntil { ran == ["addBcc"] }, "ran \(ran)")
    }

    // MARK: Helpers

    private func makeSheet() -> (UIViewController, ComposerViewModel, RecordingSendScheduler) {
        let scheduler = RecordingSendScheduler()
        let composer = ComposerViewModel(
            composer: OneDraftHandler(), sendScheduler: scheduler,
            to: "ada@example.test", subject: "Plans", bodyPlain: "See you there")
        let sheet = MobileComposeSheet(
            composer: composer, suggestions: RecipientSuggestionProvider(contacts: nil, history: { .empty }),
            fromAddress: nil, aiMenu: ComposeAIMenuModel(composer: composer, services: .unavailable),
            readOnlyReason: nil, banner: nil, close: {}
        )
        let host = UIHostingController(rootView: sheet)
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 402, height: 874))
        window.rootViewController = host
        window.makeKeyAndVisible()
        windows.append(window)
        _ = waitUntil(timeout: 1) { false }
        return (host, composer, scheduler)
    }

    private func run(_ input: String, _ flags: UIKeyModifierFlags, in host: UIViewController) throws {
        let command = try XCTUnwrap(keyCommands(in: host).first { $0.input == input && $0.modifierFlags == flags })
        let action = try XCTUnwrap(command.action)
        let target = host.target(forAction: action, withSender: command)
        XCTAssertTrue(UIApplication.shared.sendAction(action, to: target, from: command, for: nil))
    }

    /// Every key command in the hosting controller's views and up its responder chain.
    private func keyCommands(in host: UIViewController) -> [UIKeyCommand] {
        var found: [UIKeyCommand] = []
        var stack: [UIView] = [host.view]
        while let view = stack.popLast() {
            found += view.keyCommands ?? []
            stack += view.subviews
        }
        var responder: UIResponder? = host
        while let current = responder {
            found += current.keyCommands ?? []
            responder = current.next
        }
        return found
    }

    private func waitUntil(timeout: TimeInterval = 3, _ condition: () -> Bool) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if condition() { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.05))
        }
        return condition()
    }
}

/// The responder that has the keyboard, found by sending an action to the first responder.
private enum KeyboardFocusProbe {
    @MainActor static func current() -> UIResponder? {
        UIResponder.probedFirstResponder = nil
        UIApplication.shared.sendAction(#selector(UIResponder.probeFirstResponder), to: nil, from: nil, for: nil)
        return UIResponder.probedFirstResponder
    }
}

private extension UIResponder {
    @MainActor static weak var probedFirstResponder: UIResponder?
    @objc func probeFirstResponder() { UIResponder.probedFirstResponder = self }
}

private final class RecordingSendScheduler: ComposerSendScheduling {
    var isSendPending = false
    private(set) var drafts: [Draft] = []

    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        drafts.append(draft)
        return true
    }
}

private struct OneDraftHandler: ComposerHandling {
    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        try ComposerDraftBuilder.makeDraft(
            input: input, id: DraftID("drf_keyboard"), accountID: AccountID("acc"), from: EmailAddress("me@example.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }
}

/// P2-5: an Outlook move on iPhone signs in against the Node's own client, and the checklist row
/// follows.
@MainActor
final class PlainpostOutlookMoveTests: XCTestCase {
    private let nodeClient = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"
    private let appClient = MicrosoftOAuthPublicClient(
        clientID: "00000000-0000-0000-0000-000000000000", redirectURI: "msauth.plainpost-test://auth",
        registeredSchemes: ["msauth.plainpost-test"], supportsPersonalAccounts: true)

    func testTheSignInUsesTheNodesClientAndScopesWithThisAppsRedirect() async throws {
        let session = IOSMailOAuthSession { url, scheme in
            XCTAssertEqual(scheme, "msauth.plainpost-test")
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            func value(_ name: String) -> String? { query.first { $0.name == name }?.value }
            XCTAssertEqual(value("client_id"), self.nodeClient)
            XCTAssertEqual(value("scope"), NodeSyncMicrosoftProviderCapabilities.consentScopes.joined(separator: " "))
            XCTAssertEqual(value("login_hint"), "ada@contoso.example")
            return URL(string: "msauth.plainpost-test://auth?state=\(try XCTUnwrap(value("state")))&code=opaque-code")!
        }
        let code = try await IOSNodeMicrosoftSignIn(session: session, appClient: appClient).authorize(
            clientID: nodeClient, loginHint: "ada@contoso.example", scopes: NodeSyncMicrosoftProviderCapabilities.consentScopes)
        XCTAssertEqual(code.code, "opaque-code")
        XCTAssertEqual(code.redirectURI, "msauth.plainpost-test://auth")
        XCTAssertNoThrow(try NodeSyncMicrosoftAuthorizeRequest(
            authorizationCode: code.code, codeVerifier: code.verifier, expectedProviderIdentity: "ada@contoso.example",
            logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 7, count: 32))!, redirectURI: code.redirectURI))
    }

    func testABlockedConsentIsTheOrganizationsApproval() async throws {
        let session = IOSMailOAuthSession { url, _ in
            let query = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems)
            let state = try XCTUnwrap(query.first { $0.name == "state" }?.value)
            return URL(string: "msauth.plainpost-test://auth?state=\(state)&error=consent_required&error_description=AADSTS65001")!
        }
        do {
            _ = try await IOSNodeMicrosoftSignIn(session: session, appClient: appClient).authorize(
                clientID: nodeClient, loginHint: "ada@contoso.example", scopes: NodeSyncMicrosoftProviderCapabilities.consentScopes)
            XCTFail("a blocked consent returned a code")
        } catch {
            XCTAssertEqual(error as? MicrosoftConsentBlocked, MicrosoftConsentBlocked(tenant: nil))
        }
    }

    func testTheChecklistRowMovesAndAsksTheAdminWhenBlocked() async throws {
        let outlook = SyncNodeAccountMoveModel.Account(id: AccountID("oli"), email: "oli@contoso.example", kind: .outlook)
        var answer = SyncNodeAccountMoveModel.Outcome.adminConsentRequired(tenant: "contoso.example", clientID: nodeClient)
        let moves = SyncNodeAccountMoveModel { _ in answer }
        moves.refresh(directAccounts: [outlook])
        let model = PlainpostSyncChecklistModel(moves: moves, connectCalendar: nil, journal: PlainpostOutlookMoveJournal())
        XCTAssertEqual(model.rows.first?.isEnabled, true)
        await model.connectSelected()
        guard case let .needsAdminConsent(link)? = model.rows.first?.state else { return XCTFail("\(String(describing: model.rows.first?.state))") }
        XCTAssertEqual(link.absoluteString, "https://login.microsoftonline.com/contoso.example/adminconsent?client_id=\(nodeClient)")
        answer = .moved
        await model.connectSelected()
        XCTAssertEqual(model.rows.first?.state, .connected)
    }
}

private final class PlainpostOutlookMoveJournal: PlainpostSyncJournalStoring, @unchecked Sendable {
    private var value = PlainpostSyncJournal()
    func load() -> PlainpostSyncJournal { value }
    func save(_ journal: PlainpostSyncJournal) { value = journal }
}

/// P2-13: the warning email's Settings rows and form lay out on iPhone, in each state, and the model
/// reaches the code step through a stand-in Central. Sent nowhere.
@MainActor
final class PlainpostSyncWarningEmailIOSTests: XCTestCase {
    private final class Central: HostedCentralServing, @unchecked Sendable {
        var email: HostedEmail?
        init(email: HostedEmail?) { self.email = email }
        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.untrusted }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession { throw HostedCentralError.untrusted }
        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
        func status() async throws -> HostedStatus { HostedStatus(account: .trial, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, email: email) }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func tenant(id: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}
        func beginEmail(address: String) async throws -> HostedEmail { HostedEmail(state: .pending, address: nil, pendingAddress: address) }
    }

    private func hosted(_ model: PlainpostSyncWarningEmailModel) -> CGSize {
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 390, height: 844))
        let controller = UIHostingController(rootView: List { PlainpostSyncWarningEmailRows(model: model) })
        window.rootViewController = controller
        window.isHidden = false
        controller.view.layoutIfNeeded()
        RunLoop.main.run(until: Date().addingTimeInterval(0.05))
        defer { window.isHidden = true }
        return controller.view.bounds.size
    }

    func testEveryStateLaysOutAndTheFlowReachesTheCode() async {
        for email in [HostedEmail(state: .none, address: nil, pendingAddress: nil),
                      HostedEmail(state: .pending, address: nil, pendingAddress: "a@example.test"),
                      HostedEmail(state: .verified, address: "a@example.test", pendingAddress: nil),
                      HostedEmail(state: .undeliverable, address: "a@example.test", pendingAddress: nil)] {
            let central = Central(email: email)
            let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { ["a@example.test", "b@example.test"] })
            await model.load()
            XCTAssertTrue(model.isOffered)
            XCTAssertEqual(hosted(model).width, 390)
        }
        let central = Central(email: HostedEmail(state: .none, address: nil, pendingAddress: nil))
        let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { ["a@example.test"] })
        await model.load()
        XCTAssertEqual(model.address, "a@example.test")
        await model.sendCode()
        XCTAssertEqual(model.phase, .code)
        XCTAssertEqual(hosted(model).width, 390)
    }
}

/// Hosted Sync P3-4, on iPhone: on or off, with no price and no way to buy (§8.3).
final class OwnServerNotificationsCopyTests: XCTestCase {
    func testIPhoneNeverOffersAPurchase() {
        XCTAssertFalse(PlainpostSyncCopy.ownServerOffersTurnOn(platform: .iPhone, offered: true))
        XCTAssertEqual(PlainpostSyncCopy.ownServerNotifications(on: true), "Notifications for your own server are on")
        XCTAssertEqual(PlainpostSyncCopy.ownServerNotifications(on: false), "Notifications for your own server are off")
    }
}

/// The iPhone's row, hosted on iOS: a macOS pass proves nothing about a `#if os(iOS)` view.
@MainActor
final class MobileMessageRowHostedTests: XCTestCase {
    private func row(returned: Date? = nil, labels: [String] = [], preview: String = "Good catch, updated.") -> MessageRowModel {
        MessageRowModel.threadedRows(from: [MailboxListMessage(
            id: MessageID("m"), threadID: ThreadID("t"), from: EmailAddress("maria@example.test"), subject: "Plan", preview: preview,
            smartCategory: .personal, labels: labels, sentAt: Date(timeIntervalSince1970: 1_800_000_000), returnedReminderAt: returned
        )])[0]
    }

    /// The height at an accessibility size, where the row's lines stack, so anything added shows.
    private func height(_ row: MessageRowModel, replyDraftKeys: Set<String> = [], autoDraftKeys: Set<String> = []) -> CGFloat {
        let hosting = UIHostingController(rootView: MobileMessageRow(row: row)
            .environment(\.mailReplyDraftKeys, replyDraftKeys)
            .environment(\.mailAutoDraftKeys, autoDraftKeys)
            .environment(\.dynamicTypeSize, .accessibility3))
        return hosting.sizeThatFits(in: CGSize(width: 390, height: CGFloat.greatestFiniteMagnitude)).height
    }

    /// Done on every platform: the Mac's word used to stop at the Mac.
    func testArchiveStatusIsDoneOnIOS() {
        XCTAssertEqual(InboxMailAction.archive.statusMessage, "Done")
        XCTAssertEqual(MailRemovalPolicy.title(for: .archive), "Done")
        XCTAssertEqual(PlainpostDestination.archive.title, "Done")
    }

    func testRowShowsReminderChip() {
        XCTAssertGreaterThan(height(row(returned: Date())), height(row()), "the Reminder chip shows at every text size")
    }

    func testRowShowsDraftMarker() {
        XCTAssertGreaterThan(height(row(), replyDraftKeys: ["t"]), height(row()))
        XCTAssertGreaterThan(height(row(), autoDraftKeys: ["t"]), height(row()))
    }

    func testRowShowsLabelChips() {
        XCTAssertGreaterThan(height(row(labels: ["Work"])), height(row()))
        XCTAssertEqual(height(row(labels: ["Pinned"])), height(row()), "Pinned is a state, not a label to show")
    }

    /// A long preview takes at most two lines at the standard size (ed3e3a2ad: previews run to
    /// two lines; they took one before).
    func testPreviewIsAtMostTwoLinesAtTheStandardSize() {
        func height(preview: String) -> CGFloat {
            let hosting = UIHostingController(rootView: MobileMessageRow(row: row(preview: preview)).environment(\.dynamicTypeSize, .large))
            return hosting.sizeThatFits(in: CGSize(width: 390, height: CGFloat.greatestFiniteMagnitude)).height
        }
        let oneLine = height(preview: "Short preview.")
        let long = height(preview: String(repeating: "A long preview that would wrap. ", count: 8))
        let longer = height(preview: String(repeating: "A long preview that would wrap. ", count: 16))
        XCTAssertGreaterThan(long, oneLine, "a long preview runs on to a second line")
        XCTAssertEqual(long, longer, accuracy: 0.5, "and stops there, however long it is")
    }
}

@MainActor
private final class MidPushReaderModel: ObservableObject {
    @Published var path: [Int] = []
    @Published var html: String?
    @Published var height: CGFloat = 180
}

/// The iPhone's way into a message: a list pushes the conversation, whose HTML body arrives
/// whenever it has been read, often while the push is still under way.
private struct MidPushReaderShell: View {
    @ObservedObject var model: MidPushReaderModel

    var body: some View {
        NavigationStack(path: $model.path) {
            List { Text("Inbox") }
                .navigationDestination(for: Int.self) { _ in
                    ScrollView {
                        VStack(alignment: .leading, spacing: 6) {
                            Text("Delivered: Parcel from Digitec Galaxus AG").font(.title2.bold())
                            if let html = model.html {
                                HTMLMessageView(html: html, allowsRemoteContent: false, foldsQuotedHistory: true, contentHeight: $model.height)
                                    .frame(maxWidth: .infinity)
                                    .frame(height: model.height)
                            } else {
                                ProgressView().frame(maxWidth: .infinity, minHeight: 120)
                            }
                        }
                        .padding(.horizontal, 16)
                    }
                }
        }
    }
}

final class ReaderMidPushFitTests: XCTestCase {
    /// A wide delivery notice: fixed-width tables around paragraphs, one that doesn't wrap.
    private static func wideNotice(bodyStyle: String) -> String {
        """
        <!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Transitional//EN" "http://www.w3.org/TR/xhtml1/DTD/xhtml1-transitional.dtd">
        <html><head><meta name="viewport" content="width=device-width, initial-scale=1.0"></head>
        <body style="\(bodyStyle)">
        <table width="100%" cellpadding="0" cellspacing="0"><tr><td align="center">
        <table width="680" cellpadding="0" cellspacing="0" style="width:680px"><tr><td width="80">&nbsp;</td><td width="600">
          <table width="600" bgcolor="#FFCC00"><tr><td style="padding:20px;font-size:40px">Your consignment <b>has arrived</b></td></tr></table>
          <p style="font-size:16px;padding:0 20px">Hello Oleh Vdovenko</p>
          <p style="font-size:16px;padding:0 20px;white-space:nowrap">We have delivered the following consignment to you.</p>
          <p style="font-size:16px;height:1200px">Delivered on Tuesday</p>
        </td></tr></table>
        </td></tr></table></body></html>
        """
    }

    private func webView(in view: UIView) -> WKWebView? {
        (view as? WKWebView) ?? view.subviews.lazy.compactMap { self.webView(in: $0) }.first
    }

    /// The page reads 980 px wide while an image's load fits it, then its own width again, with
    /// no resize event in between (the macOS twin is `HTMLMessageViewTests.fitAtAPassingWidth`).
    private static let fitAtAPassingWidth = """
        (() => {
          const root = document.documentElement;
          for (const [target, name] of [[window, 'innerWidth'], [root, 'clientWidth']]) {
            Object.defineProperty(target, name, { get: () => 980, configurable: true });
          }
          window.dispatchEvent(new Event('load'));
          delete window.innerWidth;
          delete root.clientWidth;
          return document.body.style.transform === '';
        })()
        """

    /// WebKit lays a page out at a passing width (980 px before the view has its size, or a
    /// moment's zoom) and is back at the reader's width by the next frame, without a resize
    /// event. A fit taken then (as an image loads) took the scaling off, and Swiss Post's
    /// delivery notice stayed cut off on the right until it was opened again. Here the page
    /// reads 980 px wide for the length of one fit.
    @MainActor
    func testAFitTakenAtAPassingWidthIsFittedAgainToTheReader() async throws {
        let model = MidPushReaderModel()
        model.html = Self.wideNotice(bodyStyle: "width:100% !important;min-width:100%;margin:0")
        let hosting = UIHostingController(rootView: MidPushReaderShell(model: model))
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
        let window = UIWindow(windowScene: scene)
        window.rootViewController = hosting
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        try await Task.sleep(for: .milliseconds(300))
        model.path = [1]
        try await Task.sleep(for: .milliseconds(1500))
        let reader = try XCTUnwrap(webView(in: hosting.view), "no reader")
        let state = """
            JSON.stringify({width: document.documentElement.clientWidth, fit: document.body.style.transform,
              right: Math.max(...[...document.querySelectorAll('body *')].map(e => e.getBoundingClientRect().right))})
            """
        let fitsReader = "[...document.querySelectorAll('body *')].every(e => e.getBoundingClientRect().right <= document.documentElement.clientWidth + 1)"
        let before = try await reader.evaluateJavaScript(state) as? String ?? ""
        let fittedBefore = try await reader.evaluateJavaScript(fitsReader) as? Bool
        XCTAssertEqual(fittedBefore, true, before)

        let unfitted = try await reader.evaluateJavaScript(Self.fitAtAPassingWidth) as? Bool
        XCTAssertEqual(unfitted, true, "the fit at 980 px takes the scaling off")
        try await Task.sleep(for: .milliseconds(500))
        let after = try await reader.evaluateJavaScript(state) as? String ?? ""
        let fitted = try await reader.evaluateJavaScript(fitsReader) as? Bool
        XCTAssertEqual(fitted, true, "before \(before); after \(after)")
        XCTAssertLessThan(model.height, 1_000, "the reported height is the fitted email's")
    }

    /// iOS text autosizing enlarged a fitted email's text after the reader had fitted it, at
    /// a moment no event reports, and text under a sender's -webkit-text-size-adjust ignored
    /// the fit's scale altogether, so a body that arrived mid-push stayed wider than the reader,
    /// cut off on the right, until the message was opened again. The email keeps the text sizes
    /// its sender gave it and is drawn inside the reader.
    @MainActor
    func testAnEmailThatArrivesMidPushKeepsItsTextSizesAndFitsTheReader() async throws {
        for bodyStyle in ["margin:0", "margin:0;-webkit-text-size-adjust:100%"] {
            for delay in [0, 300] {
                let html = Self.wideNotice(bodyStyle: bodyStyle)
                let model = MidPushReaderModel()
                if delay == 0 { model.html = html }
                let hosting = UIHostingController(rootView: MidPushReaderShell(model: model))
                let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }).first)
                let window = UIWindow(windowScene: scene)
                window.rootViewController = hosting
                window.makeKeyAndVisible()
                defer { window.isHidden = true }
                try await Task.sleep(for: .milliseconds(300))

                model.path = [1]
                if delay > 0 {
                    try await Task.sleep(for: .milliseconds(delay))
                    model.html = html
                }
                try await Task.sleep(for: .milliseconds(2500))
                let label = "body \(bodyStyle), arriving \(delay) ms into the push"
                let reader = try XCTUnwrap(webView(in: hosting.view), "\(label): no reader")
                let detail = try await reader.evaluateJavaScript("""
                    JSON.stringify({inner: window.innerWidth, fit: document.body.style.transform,
                      sizes: [...document.querySelectorAll('[style*="font-size"]')].map(e => e.style.fontSize + '→' + getComputedStyle(e).fontSize),
                      right: Math.max(...[...document.querySelectorAll('body *')].map(e => e.getBoundingClientRect().right))})
                    """) as? String ?? ""
                let keepsSizes = try await reader.evaluateJavaScript(
                    "[...document.querySelectorAll('[style*=\"font-size\"]')].every(e => getComputedStyle(e).fontSize === e.style.fontSize)"
                ) as? Bool
                XCTAssertEqual(keepsSizes, true, "\(label): \(detail)")
                let fitted = try await reader.evaluateJavaScript(
                    "[...document.querySelectorAll('body *')].every(e => e.getBoundingClientRect().right <= window.innerWidth + 1)"
                ) as? Bool
                XCTAssertEqual(fitted, true, "\(label): \(detail)")
            }
        }
    }
}

private final class MobileTrustActions: @unchecked Sendable {
    private let lock = NSLock()
    private var actions: [CoreNodeTrustSignals.Action] = []
    var all: [CoreNodeTrustSignals.Action] { lock.withLock { actions } }
    func add(_ action: CoreNodeTrustSignals.Action) { lock.withLock { actions.append(action) } }
}

/// A commit event that lands 100 ms after `arm`.
private final class LateCommit: @unchecked Sendable {
    private let lock = NSLock()
    private var at: Date?
    func arm() { lock.withLock { at = Date().addingTimeInterval(0.1) } }
    var landed: Bool { lock.withLock { at.map { Date() >= $0 } ?? false } }
}

/// The core's `AddAccount` on a seeding store (CR-6): `imapVerifier` checks the login, the credentials go into the
/// vault and the account is seeded as the core's transaction would write it.
private final class MobileSetupRegistryStandIn: AccountRegistryWriting, @unchecked Sendable {
    let store: SQLiteMailStore
    let credentials: any CredentialVault
    let imapVerifier: AccountSetupIMAPVerifier

    init(store: SQLiteMailStore, credentials: any CredentialVault, imapVerifier: @escaping AccountSetupIMAPVerifier) {
        self.store = store
        self.credentials = credentials
        self.imapVerifier = imapVerifier
    }

    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded {
        let profile = request.profile
        guard case .password(let password) = request.credentials else { throw PlainpostError.validationFailed("not a password") }
        _ = try await imapVerifier(profile.servers.imap.host, UInt16(profile.servers.imap.port), profile.username,
                                   .password(password.imapPassword))
        let id = AccountID.stableAccountID(email: EmailAddress(profile.email), scope: .personal)
        try await credentials.store(Data(password.imapPassword.utf8), for: MailCredentialKeys.imapPassword(id))
        try await credentials.store(Data((password.smtpPassword ?? password.imapPassword).utf8), for: MailCredentialKeys.smtpPassword(id))
        let account = Account(
            id: id, displayName: profile.displayName ?? "", email: EmailAddress(profile.email), username: profile.username,
            imapHost: profile.servers.imap.host, imapPort: UInt16(profile.servers.imap.port),
            smtpHost: profile.servers.smtp.host, smtpPort: profile.servers.smtp.port)
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(id.rawValue)_inbox"), accountID: id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                                          providerIdentity: nil, generation: 1))
        return .init(accountID: id.rawValue, outcome: .added)
    }

    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws {
        throw PlainpostError.validationFailed("not in this test")
    }

    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        throw PlainpostError.validationFailed("not in this test")
    }
}

