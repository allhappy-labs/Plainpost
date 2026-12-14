import Combine
import GRDB
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostAI
import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import XCTest
import PlainpostNodeSeeding
import PlainpostOperations
import PlainpostProtocolTypes

/// The iPhone runtime with a Sync Node account next to two Direct ones: the Node account's
/// mirrored mail is in the same lists, and its changes go through the device's Sync Node.
@MainActor
final class DeviceWideNodeRuntimeTests: XCTestCase {
    private var savedLastFrom: String?

    override func setUp() async throws {
        savedLastFrom = UserDefaults.standard.string(forKey: ComposerFromAccountPreference.key)
        UserDefaults.standard.removeObject(forKey: ComposerFromAccountPreference.key)
    }

    override func tearDown() async throws {
        UserDefaults.standard.set(savedLastFrom, forKey: ComposerFromAccountPreference.key)
    }

    private func fixture() throws -> (TwoDirectAccountsFixture, Account) {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        return (fixture, try XCTUnwrap(fixture.node))
    }

    /// Mail the mirror brings in gets a Direct sync's follow-up work (Smart Inbox among it),
    /// so the runtime gives the bridge that work when it starts the device's Sync Node mail.
    func testStartingSyncNodeMailHandsTheMirrorThePostSyncWork() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let before = await bridge.afterMirroring
        XCTAssertNil(before)

        await runtime.startDeviceNodeMail()

        let after = await bridge.afterMirroring
        XCTAssertNotNil(after)
        await bridge.mirrored([node.id])
    }

    func testAllInboxesListsTheSyncNodeAccountsMail() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let model = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        XCTAssertEqual(model.classicRows.map(\.id), ["msg_node_1", "msg_first_2", "msg_second_1", "msg_first_1"])
        XCTAssertEqual(model.classicRows.first?.accountID, node.id)
    }

    /// The device-wide runtime has no mail authority even with a Sync Node account in it, so
    /// its Smart Inbox has split tabs, counting the Node account's Inbox mail too.
    func testSplitTabsShowWithASyncNodeAccount() async throws {
        let (fixture, _) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        // The Settings window can open before any mail session; it watches for the splits.
        let source = runtime.settingsInboxSplitsSource
        XCTAssertNil(source.model)
        var published: [InboxSplitsModel?] = []
        let watch = source.$model.dropFirst().sink { published.append($0) }
        defer { watch.cancel() }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .smartInbox, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        session.mailbox.applySmartInboxEnabled(true)
        session.mailbox.setDestination(.smartInbox)
        XCTAssertTrue(session.splits.isConnected, "the splits read this runtime's store")
        XCTAssertTrue(session.mailbox.showsSplitTabs)
        XCTAssertTrue(runtime.settingsInboxSplits === session.splits, "Settings › Inbox edits the same splits")
        XCTAssertTrue(source.model === session.splits)
        XCTAssertEqual(published.count, 1, "a Settings window already open sees them arrive")
        session.reloadSplits()
        await session.splits.settled()
        XCTAssertEqual(session.splits.tabs.map(\.id).first, .important)
        XCTAssertEqual(session.splits.tabs.map(\.id).dropFirst().map(\.rawValue), ["all", "notifications", "newsletters", "updates"])
        XCTAssertEqual(session.splits.tabs.first?.unreadCount, 4, "Important counts your server account's mail with the Direct ones'")
    }

    func testTheSyncNodeAccountHasItsOwnMailboxesSection() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let sections = await runtime.mailboxDirectorySections()
        XCTAssertEqual(Set(sections.map(\.id)), [fixture.first.id, fixture.second.id, node.id])
        let rows = try await runtime.folderRows(accountID: node.id, path: "INBOX", limit: 10)
        XCTAssertEqual(rows.map(\.id), ["msg_node_1"])
    }

    func testAnActionOnASyncNodeMessageGoesToTheSyncNode() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let actions = runtime.makeInboxMailActionViewModel()
        let outcome = await actions.perform(.archive, messageID: "msg_node_1", shownIn: "INBOX")
        guard case .succeeded = outcome else { return XCTFail("\(outcome)") }
        let performed = await bridge.performedKinds
        let messages = await bridge.performedMessageIDs
        XCTAssertEqual(performed, [.archive])
        XCTAssertEqual(messages, [MessageID("msg_node_1")])
    }

    func testFlagAndMoveOnASyncNodeMessageGoToTheSyncNode() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let actions = runtime.makeInboxMailActionViewModel()
        guard case .succeeded = await actions.perform(.flag, messageID: "msg_node_1") else { return XCTFail("flag") }
        guard case let .succeeded(moved) = await actions.perform(.move(to: "Receipts"), messageID: "msg_node_1") else {
            return XCTFail("move")
        }
        XCTAssertEqual(moved.mailboxPath, "Receipts")
        let kinds = await bridge.performedKinds
        let folders = await bridge.performedFolders
        XCTAssertEqual(kinds, [.flag, .move])
        XCTAssertEqual(folders, [nil, "Receipts"])
    }

    /// While its Node is away the account is in fallback: its mail stays listed where it was,
    /// and its changes still go through the device's Node journal, which picks the provider.
    func testAnAccountInFallbackStaysListedAndItsChangesGoThroughTheJournal() async throws {
        let (fixture, node) = try fixture()
        let store = try fixture.store()
        let source = try store.mailSource(accountID: node.id)
        _ = try store.replaceMailSource(source.withMode(.fallback), expectedGeneration: source.generation)
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let model = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        XCTAssertTrue(model.classicRows.map(\.id).contains("msg_node_1"))
        let sections = await runtime.mailboxDirectorySections()
        XCTAssertTrue(sections.map(\.id).contains(node.id))
        guard case .succeeded = await runtime.makeInboxMailActionViewModel().perform(.archive, messageID: "msg_node_1", shownIn: "INBOX")
        else { return XCTFail("archive") }
        let performed = await bridge.performedKinds
        XCTAssertEqual(performed, [.archive])
    }

    func testAnOlderSyncNodeRefusingAMoveSaysToUpdateIt() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setOutcome(.failed(MailIntentRouterRefusal.genericMessage))
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.move(to: "Receipts"), messageID: "msg_node_1")
        XCTAssertEqual(outcome, .failed(message: "Update your server to move messages."))
    }

    func testMoveDestinationsAreTheMessagesOwnAccountsOtherFolders() async throws {
        let (fixture, _) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        await session.directory.refresh()
        let folders = session.moveDestinations(forMessageID: "msg_second_1", excluding: "INBOX")
        XCTAssertEqual(folders.map(\.path), ["Archive"])
        XCTAssertTrue(folders.allSatisfy { $0.accountID == fixture.second.id })
    }

    func testPermanentDeleteOfASyncNodeMessageIsRefused() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.deletePermanently, messageID: "msg_node_1")
        guard case .failed = outcome else { return XCTFail("\(outcome)") }
        let performed = await bridge.performedKinds
        XCTAssertTrue(performed.isEmpty)
    }

    func testARefusalFromTheSyncNodeIsShown() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setOutcome(.failed(MailIntentRouterRefusal.genericMessage))
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.markRead, messageID: "msg_node_1")
        XCTAssertEqual(outcome, .failed(message: MailIntentRouterRefusal.genericMessage))
    }

    func testAnActionAfterTheAccountLeftSyncNodeIsRefused() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        try fixture.switchToDirect(node)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.archive, messageID: "msg_node_1")
        guard case .failed = outcome else { return XCTFail("\(outcome)") }
        let performed = await bridge.performedKinds
        XCTAssertTrue(performed.isEmpty, "never sent to the Node, nor to the provider")
    }

    func testWithoutASyncNodeOnThisDeviceAnActionSaysSo() async throws {
        let (fixture, _) = try fixture()
        let runtime = try fixture.deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.archive, messageID: "msg_node_1")
        guard case let .failed(message, _) = outcome else { return XCTFail("\(outcome)") }
        XCTAssertTrue(message.contains("your own server"), message)
    }

    func testOpeningASyncNodeMessageMarksItReadThroughTheSyncNode() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        try await runtime.openOwnedDirectMessage(MessageID("msg_node_1"))
        let performed = await bridge.performedKinds
        XCTAssertEqual(performed, [.markRead])
    }

    /// Opening a Sync Node message is the person's `mail.mark_read` on the writer core, as on the Mac, fenced at the
    /// generation the list read the account at (#75): it needs no session for the account's Node on this device. A
    /// device with none (a second Node's accounts the seed brought, a membership not set up here) used to alert
    /// "Unable to mark as read" on every open, though the core's journal holds the read until the Node is reachable.
    func testOpeningASyncNodeMessageWithNoSessionForItsNodeIsThePersonsMarkReadOnTheCore() async throws {
        let (fixture, node) = try fixture()
        let core = FakeMailIntentCore()
        let runtime = try fixture.deviceWideRuntime(inboxMailActionHandler: OpenTestStoreFirstHandler(core: core))
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let generation = try fixture.store().mailSource(accountID: node.id).generation

        let changed = try await runtime.openOwnedDirectMessage(MessageID("msg_node_1"))

        XCTAssertTrue(changed)
        XCTAssertEqual(core.performs.count, 1)
        let perform = try XCTUnwrap(core.performs.first)
        XCTAssertEqual(perform.action, .mailMarkRead(.init(messageIDs: ["msg_node_1"])))
        XCTAssertEqual(perform.actor, CoreAPIV1.ActionActor(origin: .human, surface: .ui))
        XCTAssertNil(perform.undoTitle, "opening isn't an action to take back")
        XCTAssertEqual(perform.expectedSources, [.init(accountID: node.id.rawValue, generation: Int(generation))])
    }

    /// A Direct message opens the same way, and an already-read one sends nothing.
    func testOpeningADirectMessageIsThePersonsMarkReadOnTheCore() async throws {
        let (fixture, _) = try fixture()
        let core = FakeMailIntentCore()
        let runtime = try fixture.deviceWideRuntime(inboxMailActionHandler: OpenTestStoreFirstHandler(core: core))
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let read = try await runtime.openOwnedDirectMessage(MessageID("msg_second_1"))
        XCTAssertTrue(read)
        XCTAssertEqual(core.performs.map(\.action), [.mailMarkRead(.init(messageIDs: ["msg_second_1"]))])
        _ = try fixture.store().markSeen(MessageID("msg_first_1"), seen: true, actor: Self.user, schedulesDirectFlag: false)
        let again = try await runtime.openOwnedDirectMessage(MessageID("msg_first_1"))
        XCTAssertFalse(again)
        XCTAssertEqual(core.performs.count, 1, "an already-read message sends nothing")
    }

    /// The core refusing the open (the account switched source since the list read it, #75) fails it, with the
    /// words the person reads rather than "open it again to retry".
    func testAnOpenTheCoreRefusesSaysWhy() async throws {
        let (fixture, node) = try fixture()
        let core = FakeMailIntentCore()
        core.sourceGenerations = [node.id.rawValue: 99]
        let runtime = try fixture.deviceWideRuntime(inboxMailActionHandler: OpenTestStoreFirstHandler(core: core))
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        do {
            try await runtime.openOwnedDirectMessage(MessageID("msg_node_1"))
            XCTFail("expected the core's refusal")
        } catch {
            let refusal = MailCoreRefusal(code: .storeRefused, message: "The account changed how it syncs.")
            XCTAssertEqual(MailSessionLog.readFailureMessage(for: error), MailActionFailure.message(for: refusal))
            XCTAssertNotNil(MailActionFailure.kind(of: refusal), "a known kind, worded as one")
        }
    }

    /// Opening a Sync Node message shows it read at once, in the store and the list, as a
    /// Direct one does, while the change is still on its way to the Node.
    func testOpeningASyncNodeMessageShowsItReadBeforeTheSyncNodeAnswers() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let answer = AsyncStream<Void>.makeStream()
        await bridge.setOnPerform { for await _ in answer.stream { return } }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)

        let opening = Task { try await runtime.openOwnedDirectMessage(MessageID("msg_node_1")) }
        for _ in 0..<500 where await bridge.performedKinds.isEmpty { try await Task.sleep(for: .milliseconds(10)) }
        let performed = await bridge.performedKinds
        XCTAssertEqual(performed, [.markRead], "the change is on its way and the Node hasn't answered")
        XCTAssertEqual(try fixture.store().messageSummary(id: MessageID("msg_node_1"))?.isSeen, true)
        runtime.invalidateInboxSnapshot()
        let model = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        XCTAssertEqual(model.classicRows.first { $0.id == "msg_node_1" }?.isUnread, false)

        answer.continuation.yield()
        _ = try await opening.value
        XCTAssertEqual(try fixture.store().messageSummary(id: MessageID("msg_node_1"))?.isSeen, true)
    }

    /// Mark as Unread shows at once too.
    func testMarkingASyncNodeMessageUnreadShowsAtOnce() async throws {
        let (fixture, _) = try fixture()
        _ = try fixture.store().markSeen(MessageID("msg_node_1"), seen: true, actor: Self.user, schedulesDirectFlag: false)
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setOutcome(.waitingForNode)
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.markUnread, messageID: "msg_node_1")
        guard case .succeeded = outcome else { return XCTFail("\(outcome)") }
        XCTAssertEqual(try fixture.store().messageSummary(id: MessageID("msg_node_1"))?.isSeen, false,
                       "waiting for the Node keeps what the user chose")
    }

    /// The Sync Node refusing the read puts the message back to unread, and says why.
    func testARefusedReadOnASyncNodeMessageShowsItUnreadAgain() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setOutcome(.failed(MailIntentRouterRefusal.genericMessage))
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let outcome = await runtime.makeInboxMailActionViewModel().perform(.markRead, messageID: "msg_node_1")
        XCTAssertEqual(outcome, .failed(message: MailIntentRouterRefusal.genericMessage))
        let store = try fixture.store()
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_node_1"))?.isSeen, false)
        XCTAssertNil(try store.desiredSeenState(messageID: MessageID("msg_node_1")))
    }

    private static let user = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    /// A Sync Node message translates as a Direct one does: a large HTML newsletter (the
    /// reported case) used to translate in full, fail to save under the Node account's
    /// generation, and run again, five times, before failing.
    func testASyncNodeNewsletterTranslatesLikeADirectOne() async throws {
        let (fixture, _) = try fixture()
        let html = Self.newsletterHTML()
        let seeded = try fixture.store()
        try await seeded.databasePool.write { (database: Database) in
            try database.executeAppMail(sql: "UPDATE messages SET body_html = ?, body_text = '' WHERE id IN ('msg_node_1', 'msg_first_1')",
                                 arguments: [html])
        }
        let previous = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_AI_PROVIDER"]
        setenv("PLAINPOST_UI_TEST_AI_PROVIDER", "deterministic", 1)
        defer {
            if let previous { setenv("PLAINPOST_UI_TEST_AI_PROVIDER", previous, 1) } else { unsetenv("PLAINPOST_UI_TEST_AI_PROVIDER") }
        }
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let service = runtime.makeThreadTranslationService()

        var elapsed: [String: TimeInterval] = [:]
        for id in ["msg_first_1", "msg_node_1"] {
            let start = Date()
            let result: MessageTranslationResult
            do {
                result = try await service.translate(messageID: MessageID(id), targetLanguageID: "en", targetLanguageName: "English")
            } catch {
                return XCTFail("\(id): \(error)")
            }
            elapsed[id] = Date().timeIntervalSince(start)
            XCTAssertTrue(result.isComplete, id)
            XCTAssertEqual(result.renderedBody.kind, .html, id)
            let cached = try service.cachedTranslation(messageID: MessageID(id), targetLanguageID: "en")
            XCTAssertNotNil(cached, "\(id): the translation is kept, so opening it again is instant")
        }
        let direct = try XCTUnwrap(elapsed["msg_first_1"]), node = try XCTUnwrap(elapsed["msg_node_1"])
        XCTAssertLessThan(node, max(2, direct * 10), "your server message takes about as long as the Direct one")
    }

    /// The reader's other AI actions read only the mirrored message and keep only local results
    /// (an answer, a summary, a local reply draft), so a Sync Node message's run as a Direct
    /// one's do. Each used to finish its work, be refused under the Node account's generation,
    /// and run again, five times, before failing.
    func testTheReadersAIActionsWorkOnASyncNodeMessage() async throws {
        let (fixture, node) = try fixture()
        let previous = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_AI_PROVIDER"]
        setenv("PLAINPOST_UI_TEST_AI_PROVIDER", "deterministic", 1)
        defer {
            if let previous { setenv("PLAINPOST_UI_TEST_AI_PROVIDER", previous, 1) } else { unsetenv("PLAINPOST_UI_TEST_AI_PROVIDER") }
        }
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let provider = try LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: "deterministic"))
        let assistant = runtime.makeThreadAIAssistant(providerID: "deterministic", provider: provider)
        let message = MessageID("msg_node_1")

        func timed<T>(_ name: String, _ work: () async throws -> T) async -> T? {
            let start = Date()
            do {
                let value = try await work()
                XCTAssertLessThan(Date().timeIntervalSince(start), 5, "\(name) ran once, not again and again")
                return value
            } catch {
                XCTFail("\(name): \(error)")
                return nil
            }
        }
        let summary = await timed("summary") { try await assistant.summarize(messageID: message) }
        XCTAssertFalse(summary?.summaryText.isEmpty ?? true)
        let answer = await timed("question") {
            try await assistant.answerQuestion(messageID: message, question: "What is this about?", priorTurns: [])
        }
        XCTAssertFalse(answer?.answer.isEmpty ?? true)
        let draft = await timed("reply draft") {
            try await assistant.draftReply(messageID: message, tone: .neutral, instructions: "")
        }
        XCTAssertEqual(draft?.accountID, node.id, "the reply is your server account's own local draft")
    }

    /// An Ochsner Shoes Club–style German HTML newsletter: nested layout tables, a style
    /// block, remote images and about 60 KB of markup around a few hundred words.
    static func newsletterHTML() -> String {
        let block = """
            <tr><td style="padding:12px 24px;font-family:Arial,sans-serif;font-size:14px;color:#333333">
            <table role="presentation" width="100%" cellpadding="0" cellspacing="0"><tr>
            <td width="40%"><a href="https://example.com/p?utm_source=newsletter"><img src="https://img.example.com/schuh.jpg" width="220" alt="Sneaker"></a></td>
            <td style="padding-left:16px"><h2 style="margin:0;font-size:18px">Neue Sneaker für den Herbst</h2>
            <p style="margin:8px 0">Entdecke jetzt die neuesten Modelle und sichere dir als Clubmitglied zehn Prozent Rabatt auf deine nächste Bestellung.</p>
            <a href="https://example.com/shop" style="background:#e30613;color:#ffffff;padding:8px 16px;text-decoration:none">Jetzt entdecken</a></td>
            </tr></table></td></tr>
            """
        return """
            <!DOCTYPE html><html><head><meta charset="utf-8"><style>
            body{margin:0;padding:0}.wrapper{width:100%}@media only screen and (max-width:600px){.col{display:block!important}}
            </style></head><body><table class="wrapper" role="presentation" width="100%"><tr><td align="center">
            <table width="600" role="presentation"><tr><td><img src="https://img.example.com/logo.png" alt="Ochsner Shoes Club"></td></tr>
            \(String(repeating: block, count: 60))
            <tr><td style="font-size:11px;color:#999999">Du erhältst diese E-Mail, weil du Mitglied im Club bist. Abmelden</td></tr>
            </table></td></tr></table></body></html>
            """
    }

    func testFromOffersTheSyncNodeAccountAndItsSendGoesToTheSyncNode() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: fixture.databaseURL,
                runtimeDependencies: InMemoryAppRuntimeDependencies(credentials: InMemoryCredentialVault(), deviceNodeMail: bridge)
            ),
            notificationScheduler: NoopLocalNotificationScheduler(),
            undoSendSleep: { _ in }
        )
        defer { Task { await runtime.shutdown() } }
        let composer = runtime.makeComposerViewModel()
        composer.prepareNewMessage()
        XCTAssertEqual(Set(composer.fromAccounts.map(\.id)), [fixture.first.id, fixture.second.id, node.id])
        composer.selectFromAccount(node.id)
        composer.to = "someone@example.com"
        composer.subject = "From the Node"
        composer.bodyMarkdown = "Body"
        let scheduled = try await composer.send()
        XCTAssertTrue(scheduled)
        for _ in 0..<200 where await bridge.sentDrafts.isEmpty {
            try await Task.sleep(for: .milliseconds(10))
        }
        let sent = await bridge.sentDrafts
        XCTAssertEqual(sent.map(\.accountID), [node.id])
        XCTAssertEqual(sent.first?.subject, "From the Node")
    }

    /// Unsubscribe's "Also mark their existing mail Done" finds the sender's Inbox mail in
    /// every account, the Sync Node account's mirrored mail too.
    func testUnsubscribeFindsTheSendersInboxMailInEveryAccountIncludingTheSyncNodes() async throws {
        let (fixture, _) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let ids = runtime.unsubscribeInboxMessageIDs(from: "SENDER@example.com")
        XCTAssertEqual(Set(ids), ["msg_node_1", "msg_first_2", "msg_second_1", "msg_first_1"])
        XCTAssertEqual(ids.first, "msg_node_1", "newest first")
        XCTAssertTrue(runtime.unsubscribeInboxMessageIDs(from: "nobody@example.com").isEmpty)
        // Their Done goes to the Node like any Done on a Sync Node message.
        let bridge = RecordingDeviceNodeMailBridge()
        let withBridge = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await withBridge.shutdown() } }
        XCTAssertTrue(withBridge.unsubscribeInboxMessageIDs(from: "sender@example.com").contains("msg_node_1"))
        guard case .succeeded = await withBridge.makeInboxMailActionViewModel().perform(.archive, messageID: "msg_node_1", shownIn: nil)
        else { return XCTFail("archive") }
        let performed = await bridge.performedKinds
        XCTAssertEqual(performed, [.archive])
    }

    /// Unsubscribe's email from a Sync Node account goes out through the Node, at once and to
    /// the one address.
    func testAnUnsubscribeEmailFromASyncNodeAccountGoesThroughTheNode() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let outcome = try await runtime.sendUnsubscribeEmail(
            UnsubscribeEmail(to: "unsub@list.example.com", subject: "Unsubscribe", body: ""), accountID: node.id
        )
        XCTAssertEqual(outcome, .sent)
        let sent = await bridge.sentDrafts
        XCTAssertEqual(sent.map(\.accountID), [node.id])
        XCTAssertEqual(sent.first?.to, [EmailAddress("unsub@list.example.com")])
        XCTAssertEqual(sent.first?.cc, [])
        XCTAssertEqual(sent.first?.bcc, [])
        XCTAssertEqual(sent.first?.from, node.email)
        XCTAssertEqual(sent.first?.subject, "Unsubscribe")
    }

    /// A send the Node refuses leaves no draft behind.
    func testARefusedUnsubscribeEmailLeavesNoDraft() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setOutcome(.failed("No"))
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        do {
            _ = try await runtime.sendUnsubscribeEmail(
                UnsubscribeEmail(to: "unsub@list.example.com", subject: "Unsubscribe", body: ""), accountID: node.id
            )
            XCTFail("the refusal is thrown")
        } catch {}
        let drafts = try fixture.store().drafts(requiredIDPrefix: "drf_", requiredCreatorID: "local-user", accountID: node.id, limit: 100)
        XCTAssertTrue(drafts.isEmpty, "\(drafts.map(\.id))")
    }

    func testAReplyToASyncNodeMessageComesFromThatAccount() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let composer = runtime.makeComposerViewModel(sourceMessageID: "msg_node_1")
        XCTAssertEqual(composer.fromAccountID, node.id)
    }

    func testLabelsApplyToASyncNodeMessage() async throws {
        let (fixture, _) = try fixture()
        let store = try fixture.store()
        try store.saveMailLabel(try .validated(
            id: "travel", title: "Travel", description: "",
            isSmartInboxEnabled: false, scope: .allAccounts
        ))
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let actions = runtime.makeMessageLabelActions()
        actions.transitionMailboxSurface(to: "smartInbox")
        _ = actions.beginAppearance(messageID: "msg_node_1")
        await actions.refresh(messageID: "msg_node_1")
        await actions.setLabel("travel", on: "msg_node_1", selected: true)
        XCTAssertEqual(try store.labelAssignments(for: MessageID("msg_node_1")).map(\.labelID), ["travel"])
    }

    func testSearchFindsSyncNodeMail() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let accounts = runtime.makeMailSearchViewModel().accounts.map(\.id)
        XCTAssertTrue(accounts.contains(node.id))
    }

    func testCompleteHistoryForASyncNodeAccountAsksTheMirror() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        try runtime.enableCompleteHistory(for: node.id)
        try await runtime.syncDirectMailHistoryNow(for: node.id)
        XCTAssertTrue(try fixture.store().syncPreferences(accountID: node.id).downloadCompleteHistory)
        let requests = await bridge.completeHistoryRequests
        XCTAssertEqual(requests, [node.id])
    }

    /// Settings knows each Sync Node account's sign-in on the phone; Direct accounts have
    /// none to show. The fixture's Node account isn't Gmail, so no sign-in can be added.
    func testSettingsKnowWhetherTheSyncNodeAccountCanKeepSyncingHere() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let settings = runtime.makeAccountSetupViewModel()
        await settings.refreshSyncNodeSignIns()
        XCTAssertEqual(settings.syncNodeSignIns, [node.id: .unavailable])
        let rows = SettingsAccountRow.rows(accountSetup: settings, host: PlainpostSettingsHost())
        XCTAssertEqual(rows.first { $0.destination == .account(node.id) }?.subtitle, "Via Plainpost Sync")
        XCTAssertNotEqual(rows.first { $0.destination == .account(fixture.first.id) }?.subtitle, "Via Plainpost Sync")
        XCTAssertEqual(AccountSettingsPage.syncNodeFooter(.unavailable),
                       "Your own server syncs this account. When it can't be reached, your changes wait on this \(ThisDevice.name) and go once it's back.")
    }

    func testAnUnreachableSectionOffersItsAccountSettings() {
        XCTAssertEqual(AccountSyncStatus.syncNodeUnreachable.settingsTitle, "Account Settings")
        XCTAssertEqual(AccountSyncStatus.noLongerOnSyncNode.message, "No longer on your own server")
        XCTAssertEqual(AccountSyncStatus.noLongerOnSyncNode.settingsTitle, "Account Settings")
        XCTAssertEqual(AccountSyncStatus.needsSignIn.settingsTitle, "Sign In Again")
        XCTAssertNil(AccountSyncStatus.failed.settingsTitle)
        XCTAssertNil(AccountSyncStatus.ok.settingsTitle)
    }

    // MARK: - A notification tap opens in place

    /// Links the fixture's Node message to the Node's own ID, as the mirror does.
    private func linkNodeMessage(_ fixture: TwoDirectAccountsFixture, _ node: Account, nodeMessageID: String) async throws {
        try await Self.link(store: fixture.store(), accountID: node.id, nodeMessageID: nodeMessageID)
    }

    private static func link(store: SQLiteMailStore, accountID: AccountID, nodeMessageID: String) async throws {
        try await store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state)
                VALUES (?, ?, 'msg_node_1', 'complete')
                """, arguments: [accountID.rawValue, nodeMessageID])
        }
    }

    /// A Sync Node push names the Node's message ID: the tap opens the mirrored message,
    /// with no account switch.
    func testASyncNodePushOpensItsMirroredMessageInPlace() async throws {
        let (fixture, node) = try fixture()
        try await linkNodeMessage(fixture, node, nodeMessageID: "node-message-7")
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let token = NotificationOpaqueIdentities.messageToken(for: "node-message-7")
        let hint = try fixture.store().mailSource(accountID: node.id).logicalMailboxID
        let destination = await runtime.resolveNotificationOpen(token, logicalMailboxHint: hint)
        XCTAssertEqual(destination, .message("msg_node_1"))
        let unhinted = await runtime.resolveNotificationOpen(token)
        XCTAssertEqual(unhinted, .message("msg_node_1"))
    }

    /// A tap waiting on the mirror looks every tenth of a second: each look hashes only the
    /// Node IDs the last one hadn't, and a match is never among those skipped.
    func testEachLookForAPushedMessageHashesOnlyTheNodeIDsItHasntSeen() async throws {
        let (fixture, node) = try fixture()
        try await linkNodeMessage(fixture, node, nodeMessageID: "node-message-7")
        let store = try fixture.store()
        let token = NotificationOpaqueIdentities.messageToken(for: "node-message-7")

        let miss = DeviceMailScope.mirroredMessage(
            notificationToken: NotificationOpaqueIdentities.messageToken(for: "node-message-8"),
            logicalMailboxHint: nil, in: store)
        XCTAssertNil(miss.found)
        XCTAssertEqual(miss.checked, ["node-message-7"])

        let skipped = DeviceMailScope.mirroredMessage(
            notificationToken: token, logicalMailboxHint: nil, skipping: miss.checked, in: store)
        XCTAssertNil(skipped.found, "an ID already hashed isn't hashed again")

        let hit = DeviceMailScope.mirroredMessage(notificationToken: token, logicalMailboxHint: nil, in: store)
        XCTAssertEqual(hit.found?.messageID, MessageID("msg_node_1"))
        XCTAssertEqual(hit.found?.owner, node.id)
        XCTAssertEqual(hit.checked, [], "the match isn't marked as seen")
    }

    /// A push that arrives before the mirror has its message wakes the mirror and opens
    /// the message once it lands.
    func testAPushAheadOfTheMirrorOpensOnceTheMirrorHasIt() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let store = try fixture.store()
        let nodeID = node.id
        await bridge.setOnWake { try? await Self.link(store: store, accountID: nodeID, nodeMessageID: "node-message-9") }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let hint = try store.mailSource(accountID: node.id).logicalMailboxID
        let destination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.messageToken(for: "node-message-9"), logicalMailboxHint: hint)
        XCTAssertEqual(destination, .message("msg_node_1"))
        let mirrorWakes = await bridge.mirrorWakes
        let wakes = await bridge.wakes
        XCTAssertEqual(mirrorWakes, 1, "only the mirror is woken: the tap waits on its pass")
        XCTAssertEqual(wakes, 0, "no catalog read or journal drain goes ahead of the pass")
    }

    /// From an iPhone log: the mirror pass the tap woke failed on a dropped connection, and
    /// the tap gave up after 3 s saying the message was gone. The mirror is asked again
    /// while the tap waits, and the message opens once a later pass lands it.
    func testAPushWhoseFirstMirrorPassFailsOpensOnceALaterPassLandsIt() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let store = try fixture.store()
        let nodeID = node.id
        let wakes = WakeCounter()
        await bridge.setOnWake {
            // The first two passes fail; the third lands the message.
            if await wakes.next() == 3 { try? await Self.link(store: store, accountID: nodeID, nodeMessageID: "node-message-9") }
        }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let hint = try store.mailSource(accountID: node.id).logicalMailboxID
        let destination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.messageToken(for: "node-message-9"), logicalMailboxHint: hint)
        XCTAssertEqual(destination, .message("msg_node_1"))
    }

    /// A cold store: the push arrives while the device is still reading its Node accounts (none in the store, no
    /// mirror pass ended). The open keeps loading past the base wait, and opens the message once the account and its
    /// mail turn up, instead of saying it's gone.
    func testAPushOnAColdStoreWaitsForItsAccountAndOpensTheMessage() async throws {
        let (fixture, node) = try fixture()
        try fixture.switchToDirect(node)
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setPasses { DeviceNodeMirrorPasses(inFlight: false, finished: 0) }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .milliseconds(600)
        let store = try fixture.store()
        let arrives = Task {
            try await Task.sleep(for: .milliseconds(1500))
            try fixture.switchToNode(node)
            try await Self.link(store: store, accountID: node.id, nodeMessageID: "node-message-9")
        }
        let destination = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-9"))
        try await arrives.value
        XCTAssertEqual(destination, .message("msg_node_1"), "not gone while the device couldn't know yet")
    }

    /// A push for mail this device doesn't have (the account was removed, or the message is
    /// gone) says so instead of quietly landing on All Inboxes.
    func testAPushForMailThisDeviceDoesntHaveIsUnavailable() async throws {
        let (fixture, node) = try fixture()
        try await linkNodeMessage(fixture, node, nodeMessageID: "node-message-7")
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .milliseconds(600)
        var clock = ContinuousClock.now
        let unknown = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-8"))
        XCTAssertEqual(unknown, .messageUnavailable)
        // The pass the tap woke ended without it: "gone" at the base wait, not the cap (12 × 600 ms). Generous for a
        // loaded machine.
        XCTAssertLessThan(clock.duration(to: .now), .seconds(3))
        try fixture.switchToDirect(node)
        clock = .now
        let leftNode = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-7"))
        XCTAssertEqual(leftNode, .messageUnavailable, "an account no longer on its Plainpost Sync doesn't answer for the Node's IDs")
        XCTAssertLessThan(clock.duration(to: .now), .seconds(3), "an account gone from this device: one pass, then gone")
    }

    /// A mirror that never goes idle (a pass ends, the next starts): the wait waits out only the
    /// pass running at its deadline, and stops asking for passes then.
    func testAPushTapWaitsOutOnlyThePassRunningAtTheDeadline() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let started = Date()
        // Back-to-back 400 ms passes, forever.
        await bridge.setPasses { DeviceNodeMirrorPasses(inFlight: true, finished: Int(Date().timeIntervalSince(started) / 0.4)) }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .milliseconds(600)
        let clock = ContinuousClock.now
        let destination = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-8"))
        let waited = clock.duration(to: .now)
        XCTAssertEqual(destination, .messageUnavailable)
        // Well short of the safety limit (12 × 600 ms): it stopped after one more pass, not at
        // the limit. Generous, so a loaded machine still passes.
        XCTAssertLessThan(waited, .seconds(4), "the base deadline and one pass, not the safety limit")
        let wakes = await bridge.mirrorWakes
        XCTAssertLessThanOrEqual(wakes, 2, "no new pass is asked for once the deadline passes")
    }

    /// An unreachable Sync Node ends the wait at once: no pass can bring the message.
    func testAPushTapStopsWaitingWhenTheSyncNodeIsUnreachable() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unreachable])
        // Passes keep ending, and each still finds the Node unreachable.
        let started = Date()
        await bridge.setPasses { DeviceNodeMirrorPasses(inFlight: true, finished: Int(Date().timeIntervalSince(started) / 0.2)) }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .seconds(5)
        let clock = ContinuousClock.now
        let destination = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-8"))
        XCTAssertEqual(destination, .syncNodeUnreachable)
        XCTAssertLessThan(clock.duration(to: .now), .seconds(2))
    }

    /// "Unreachable" from before the tap, with no pass ended since, doesn't end the wait: the
    /// pass running may still bring the message.
    func testAPushTapWaitsWhenUnreachableIsFromBeforeTheTap() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unreachable])
        await bridge.setPasses { DeviceNodeMirrorPasses(inFlight: true, finished: 0) }
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .seconds(5)
        let store = try fixture.store()
        let arrives = Task {
            try await Task.sleep(for: .milliseconds(1200))
            try await Self.link(store: store, accountID: node.id, nodeMessageID: "node-message-8")
        }
        let destination = await runtime.resolveNotificationOpen(NotificationOpaqueIdentities.messageToken(for: "node-message-8"))
        try await arrives.value
        guard case .message = destination else { return XCTFail("the message came while the pass ran: \(destination)") }
    }

    /// A push whose message the mirror can't fetch because the Sync Node is unreachable
    /// says so, rather than that the message is gone.
    func testAPushWhileTheSyncNodeIsUnreachableSaysSo() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unreachable])
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        runtime.notificationMirrorWait = .milliseconds(600)
        let hint = try fixture.store().mailSource(accountID: node.id).logicalMailboxID
        let destination = await runtime.resolveNotificationOpen(
            NotificationOpaqueIdentities.messageToken(for: "node-message-8"), logicalMailboxHint: hint)
        XCTAssertEqual(destination, .syncNodeUnreachable)
    }

    /// The mailboxes a Sync Node pushes for name their Node-backed accounts, whatever their
    /// mode; a Direct account is never one of them.
    func testTheMailboxesASyncNodePushesForNameItsAccounts() async throws {
        let (fixture, node) = try fixture()
        let store = try fixture.store()
        let mailbox = try XCTUnwrap(store.mailSource(accountID: node.id).logicalMailboxID)
        XCTAssertEqual(PlainpostAppRuntime.accounts(pushedBy: [mailbox], in: store), [node.id])
        XCTAssertEqual(PlainpostAppRuntime.accounts(pushedBy: ["another-mailbox"], in: store), [])
        XCTAssertEqual(PlainpostAppRuntime.accounts(pushedBy: [], in: store), [])
    }

    /// Issue #3 M2: sources that don't read never answer "no mailbox is pushed", which would post a local alert for
    /// every new mail the Node pushes too: the mailboxes and accounts named last stay.
    func testPushedMailboxesAndAccountsKeepTheLastAnswerWhenTheSourcesDontRead() async throws {
        struct Unreadable: Error {}
        let (fixture, node) = try fixture()
        let sources = try fixture.store().mailSources()
        let mailbox = try XCTUnwrap(sources.first { $0.accountID == node.id }?.logicalMailboxID)

        XCTAssertEqual(PlainpostAppRuntime.pushedMailboxes(pushActive: true, current: []) { sources }, [mailbox])
        XCTAssertEqual(PlainpostAppRuntime.pushedMailboxes(pushActive: false, current: [mailbox]) { sources }, [], "no push, no pushed mailbox")
        XCTAssertEqual(PlainpostAppRuntime.pushedMailboxes(pushActive: true, current: [mailbox]) { throw Unreadable() }, [mailbox], "the last mailboxes stay")

        let pushed = NewMailPushedAccounts()
        XCTAssertEqual(pushed.accounts(pushedBy: [mailbox]) { sources }, [node.id])
        XCTAssertEqual(pushed.accounts(pushedBy: [mailbox]) { throw Unreadable() }, [node.id], "the last accounts stay")
        XCTAssertEqual(pushed.accounts(pushedBy: []) { throw Unreadable() }, [], "nothing pushed: nothing to read")
    }

    // MARK: - Each account's section says when it can't sync

    func testAnUnreachableSyncNodeMarksOnlyItsAccountsSection() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unreachable])
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses, [fixture.first.id: .ok, fixture.second.id: .ok, node.id: .syncNodeUnreachable])
    }

    func testAnAccountTheNodeNoLongerListsSaysSoInItsSection() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .noLongerOnSyncNode])
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses[node.id], .noLongerOnSyncNode)
    }

    /// Issue #68: an account the Node holds but can't serve gets no new mail, and its section says there is a problem
    /// on the Node, with the way to its settings.
    func testAnAccountTheNodeCannotServeShowsAProblemInItsSection() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unavailableOnSyncNode])
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses[node.id], .syncNodeProblem)
        XCTAssertEqual(statuses[node.id]?.settingsTitle, "Account Settings")
    }

    /// The Sync Node page's account health decides a Node account's section: only a sign-in
    /// the Node can't make or a problem it reports shows, in the page's words. Direct
    /// accounts never take the Node's word.
    func testTheNodesAccountHealthMapsToTheSectionStatus() throws {
        XCTAssertEqual(AccountSyncStatus(syncNode: .needsSignIn), .syncNodeNeedsSignIn)
        XCTAssertEqual(AccountSyncStatus(syncNode: .problem), .syncNodeProblem)
        XCTAssertNil(AccountSyncStatus(syncNode: .ready))
        XCTAssertNil(AccountSyncStatus(syncNode: .stillSyncing))
        XCTAssertEqual(AccountSyncStatus(syncNode: .cantSync), .syncNodeProblem)
        XCTAssertEqual(AccountSyncStatus.syncNodeNeedsSignIn.message, SyncNodeAccountHealth.needsSignIn.title)
        XCTAssertEqual(AccountSyncStatus.syncNodeNeedsSignIn.message, "Needs sign-in")
        // The row opens the account's page, where Sign In Again gives the Node a new sign-in.
        XCTAssertEqual(AccountSyncStatus.syncNodeNeedsSignIn.settingsTitle, "Sign In Again")
        XCTAssertEqual(AccountSyncStatus.syncNodeProblem.settingsTitle, "Account Settings")

        let direct = try AccountMailSource(accountID: AccountID("acc_direct"), kind: .direct, mode: nil, nodeID: nil,
                                           logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        func node(_ id: String, _ identity: String) throws -> AccountMailSource {
            try AccountMailSource(accountID: AccountID(id), kind: .direct, mode: nil, nodeID: nil,
                                  logicalMailboxID: nil, providerIdentity: nil, generation: 1)
                .nodeBacked(nodeID: "00112233-4455-6677-8899-aabbccddeeff",
                            logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: identity)
        }
        let statuses = AccountSyncStatus.syncNodeStatuses(
            rows: [
                .init(identity: "Gmail@Example.com", health: .needsSignIn),
                .init(identity: "ready@example.com", health: .ready),
                .init(identity: "odd@example.com", health: .problem),
                .init(identity: "direct@example.com", health: .needsSignIn),
            ],
            sources: [direct, try node("acc_gmail", "gmail@example.com "), try node("acc_ready", "ready@example.com"),
                      try node("acc_odd", "odd@example.com"), try node("acc_unlisted", "gone@example.com")]
        )
        XCTAssertEqual(statuses, [AccountID("acc_gmail"): .syncNodeNeedsSignIn, AccountID("acc_odd"): .syncNodeProblem])
    }

    /// The report from the user: the Sync Node page said Gmail needs sign-in and the
    /// Mailboxes screen said nothing. Both read the Node's account list now.
    func testANodeAccountTheNodeCantSignInToSaysSoInItsSection() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32)))
        let listed = NodeMailAccount(logicalMailboxID: logical, providerIdentity: node.email.rawValue, providerKind: "gmail",
                                     isPrimary: true, state: .authenticationRequired, mailboxes: [])
        runtime.nodeAccountsReadOverride = { [listed] }
        // The first load starts the read; the rows arriving reload the directory.
        _ = await runtime.mailboxDirectorySections()
        for _ in 0..<200 where runtime.syncNodeAccountsModel.rows == nil { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(runtime.syncNodeAccountsModel.rows?.first?.health, .needsSignIn)
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses, [fixture.first.id: .ok, fixture.second.id: .ok, node.id: .syncNodeNeedsSignIn])
    }

    /// Sign In Again is offered only for a Gmail account the Node can't sign in to; once the
    /// Node takes the new sign-in, the Node's list is read again, so "Needs sign-in" goes
    /// everywhere it showed.
    func testSignInAgainReadsTheNodesListAgainOnceTheNodeTakesIt() async throws {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32)))
        func listed(_ state: NodeSyncMailAccountState, kind: String = "gmail") -> NodeMailAccount {
            NodeMailAccount(logicalMailboxID: logical, providerIdentity: "pat@gmail.com", providerKind: kind,
                            isPrimary: true, state: state, mailboxes: [])
        }
        let state = LockedState(listed(.authenticationRequired))
        let nodeAccounts = SyncNodeAccountsModel { [state] in [state.value] }
        await nodeAccounts.refresh()
        XCTAssertEqual(nodeAccounts.row(for: " Pat@Gmail.com")?.offersSignInAgain, true)
        XCTAssertEqual(SyncNodeAccountsModel.rows([listed(.authenticationRequired, kind: "generic")]).first?.offersSignInAgain, false)
        XCTAssertEqual(SyncNodeAccountsModel.rows([listed(.ready)]).first?.offersSignInAgain, false)

        XCTAssertEqual(nodeAccounts.row(for: "pat@gmail.com")?.isGmail, true, "a Gmail row takes an app password")
        XCTAssertEqual(AccountSignInPresenter.nodeSignInAgainTitle(isGmail: true), "Use an App Password…")
        XCTAssertEqual(AccountSignInPresenter.nodeSignInAgainTitle(isGmail: false), "Sign In Again")
        XCTAssertFalse(AccountSignInPresenter.nodeSignInAgainDetail(isGmail: true).contains("Google"),
                       "no Google sign-in for Gmail mail")

        var asked: [String] = []
        var passwords: [String?] = []
        let model = SyncNodeSignInAgainModel { email, appPassword in
            asked.append(email)
            passwords.append(appPassword)
            state.value = listed(.ready)
            return .signedIn
        }
        await model.signInAgain("pat@gmail.com", appPassword: "abcd efgh ijkl mnop", nodeAccounts: nodeAccounts)
        XCTAssertEqual(asked, ["pat@gmail.com"])
        XCTAssertEqual(passwords, ["abcd efgh ijkl mnop"], "the host gets the app password as entered")
        XCTAssertEqual(model.outcome(for: "PAT@gmail.com"), .signedIn)
        XCTAssertNil(model.signingIn)
        XCTAssertEqual(nodeAccounts.row(for: "pat@gmail.com")?.health, .ready)

        // A refusal keeps the Node's list as it was and says why.
        state.value = listed(.authenticationRequired)
        await nodeAccounts.refresh()
        let refusing = SyncNodeSignInAgainModel { _, _ in .failed("Choose pat@gmail.com", code: nil) }
        await refusing.signInAgain("pat@gmail.com", nodeAccounts: nodeAccounts)
        XCTAssertEqual(refusing.outcome(for: "pat@gmail.com"), .failed("Choose pat@gmail.com", code: nil))
        XCTAssertEqual(nodeAccounts.row(for: "pat@gmail.com")?.health, .needsSignIn)
    }

    /// An unreachable Node's last account list may be stale: the section says unreachable.
    func testAnUnreachableNodeOutranksItsLastAccountReport() async throws {
        let (fixture, node) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        await bridge.setStates([node.id: .unreachable])
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32)))
        let listed = NodeMailAccount(logicalMailboxID: logical, providerIdentity: node.email.rawValue, providerKind: "gmail",
                                     isPrimary: true, state: .authenticationRequired, mailboxes: [])
        runtime.nodeAccountsReadOverride = { [listed] }
        await runtime.syncNodeAccountsModel.refresh()
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses[node.id], .syncNodeUnreachable)
    }

    func testAnAccountThatNeedsSignInSaysSoInItsSection() async throws {
        let (fixture, node) = try fixture()
        try fixture.store().setAccountAuthentication(accountID: fixture.second.id, method: .googleOAuth, state: .reauthorizationRequired)
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses, [fixture.first.id: .ok, fixture.second.id: .needsSignIn, node.id: .ok])
        XCTAssertEqual(AccountSyncStatus.needsSignIn.message, "Sign in again to sync")
    }

    /// Neither Direct account can reach its server here: both sections say so, and the Sync
    /// Node account, which syncs through the Node, doesn't.
    func testEachFailedDirectAccountIsMarkedAndTheOthersAreNot() async throws {
        let (fixture, node) = try fixture()
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.syncAllDirectMailNow()
        let statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses, [fixture.first.id: .failed, fixture.second.id: .failed, node.id: .ok])
    }

    /// The report from the user: every account said "Couldn't sync" while the Sync Node page
    /// listed them fine. A Node account's failed pass in fallback no longer marks it once its
    /// Node takes it back.
    func testAFallbackFailureClearsWhenTheNodeTakesTheAccountBack() async throws {
        let (fixture, node) = try fixture()
        let store = try fixture.store()
        let source = try store.mailSource(accountID: node.id)
        let fallback = try store.replaceMailSource(source.withMode(.fallback), expectedGeneration: source.generation)
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.syncAllDirectMailNow()
        var statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses[node.id], .failed)

        _ = try store.replaceMailSource(fallback.withMode(.node), expectedGeneration: fallback.generation)
        statuses = Dictionary(uniqueKeysWithValues: await runtime.mailboxDirectorySections().map { ($0.id, $0.status) })
        XCTAssertEqual(statuses[node.id], .ok)
        XCTAssertEqual(statuses[fixture.first.id], .failed)
    }

    func testPullToRefreshAlsoWakesTheSyncNode() async throws {
        let (fixture, _) = try fixture()
        let bridge = RecordingDeviceNodeMailBridge()
        let runtime = try fixture.deviceWideRuntime(nodeMail: bridge)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.syncAllDirectMailNow()
        let wakes = await bridge.wakes
        XCTAssertEqual(wakes, 1)
    }
}

private actor WakeCounter {
    private var count = 0
    func next() -> Int { count += 1; return count }
}

/// What a fake Node's account list answers, changed by the test between reads.
private final class LockedState<Value: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: Value
    init(_ value: Value) { stored = value }
    var value: Value {
        get { lock.withLock { stored } }
        set { lock.withLock { stored = newValue } }
    }
}

/// A device's store-first handler: a person's actions (the open's mark-read among them) go to `core`.
private struct OpenTestStoreFirstHandler: InboxMailActionHandling, @unchecked Sendable {
    let core: FakeMailIntentCore

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        XCTFail("the open went to the handler, not the core")
        return InboxMailActionResult(messageID: messageID, action: action)
    }

    var intents: (any MailIntentTransport)? { core }
}
