import PlainpostAgent
import PlainpostCore
import PlainpostDB
import PlainpostRuntimeTestSupport
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest
import PlainpostNodeSeeding
import PlainpostProtocolTypes

@MainActor
final class RuntimeMailAgentBackendTests: XCTestCase {
    func testReadsAndSearchesTheRuntimeStore() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let id = PlainpostFixtures.aliceMessage.id

        let message = try await backend.message(id)
        XCTAssertEqual(message?.subject, PlainpostFixtures.aliceMessage.subject)
        XCTAssertEqual(backend.accountID(for: id), PlainpostFixtures.personalAccount.id)

        let thread = try await backend.thread(
            conversationKey: MailThreading.listGroupKey(for: try XCTUnwrap(message)),
            accountID: backend.accountID(for: id)
        )
        XCTAssertEqual(thread.map(\.id), [id])

        let firstWord = PlainpostFixtures.aliceMessage.subject.split(separator: " ").first.map(String.init) ?? "a"
        let response = try await backend.search(MailSearchRequest(query: firstWord, mode: .messages))
        XCTAssertTrue(response.hits.contains { hit in
            if case .message(let message) = hit { return message.messageID == id }
            return false
        })

        XCTAssertEqual(backend.accounts().map(\.id), [PlainpostFixtures.personalAccount.id])
        await fixture.runtime.shutdown()
    }

    /// Ask Mail changes mail only through the action contract: a session without a store-first route (no writer
    /// core behind its actions) gives the chat no port, and its mail tools refuse without touching the mailbox.
    func testWithoutACoreRouteTheMailToolsRefuse() async throws {
        let handler = StoreMovingInboxMailActionHandler()
        let fixture = try await RuntimeAgentFixture.make(testCase: self, inboxMailActionHandler: handler)
        defer { fixture.cleanup() }
        handler.store = fixture.runtime.store
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        XCTAssertNil(backend.agentMailActions())
        XCTAssertEqual(backend.actionCatalog().map(\.id), MailActionsV1.catalog.map(\.id), "this build's catalogue")
        let id = PlainpostFixtures.aliceMessage.id
        let archive = try XCTUnwrap(MailAgentWriteTools.make(backend: backend).first { $0.descriptor.name == "archive" })
        await XCTAssertThrowsErrorAsync(try await archive.run(["message_ids": [.string(id.rawValue)]],
                                                              context: AgentToolContext(knownIDs: [id.rawValue], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "read_only")
        }
        XCTAssertTrue(handler.calls.isEmpty)
        XCTAssertEqual(try fixture.runtime.store.messageSummary(id: id)?.mailboxPath, "INBOX")
        await fixture.runtime.shutdown()
    }

    /// A message outside the inbox is presented in the folder it is in now.
    func testASourceInAnotherFolderIsPresentedThere() async throws {
        let handler = StoreMovingInboxMailActionHandler()
        let fixture = try await RuntimeAgentFixture.make(testCase: self, inboxMailActionHandler: handler)
        defer { fixture.cleanup() }
        handler.store = fixture.runtime.store
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let id = PlainpostFixtures.aliceMessage.id
        // The source reader's own Done, the person's.
        try await backend.perform(.archive, messageID: id, shownIn: "INBOX")
        let target = await backend.presentationTarget(for: id)
        XCTAssertEqual(target, PresentedSource(messageID: id.rawValue, mailboxPath: "Archive"))
        await fixture.runtime.shutdown()
    }

    func testDraftsFromTheChatAreSavedAndEditedInTheComposer() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let account = PlainpostFixtures.personalAccount.id

        let draft = try await backend.createDraft(to: "b@example.com, c@example.com", subject: "Hello", body: "Hi")
        XCTAssertEqual(draft.to, ["b@example.com", "c@example.com"])
        XCTAssertEqual(backend.draft(draft.id), draft)
        XCTAssertEqual(fixture.runtime.localDrafts(accountID: account).map(\.id.rawValue), [draft.id])

        let updated = try await backend.updateDraft(draft.id, body: "Hi there")
        XCTAssertEqual(updated.id, draft.id, "an edit saves over the same draft")
        XCTAssertEqual(fixture.runtime.localDrafts(accountID: account).map(\.id.rawValue), [draft.id])
        XCTAssertEqual(fixture.runtime.localDrafts(accountID: account).first?.bodyMarkdown, "Hi there")

        let reply = try await backend.createReplyDraft(to: PlainpostFixtures.aliceMessage.id, body: "Yes, Friday works.")
        XCTAssertEqual(reply.to, [PlainpostFixtures.aliceMessage.from.rawValue])
        XCTAssertTrue(reply.subject.hasPrefix("Re:"))

        await XCTAssertThrowsErrorAsync(try await backend.updateDraft("drf_other", body: "x")) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "failed")
        }

        let unaddressed = try await backend.createDraft(to: "", subject: "No one", body: "Hi")
        await XCTAssertThrowsErrorAsync(try await backend.sendDraft(unaddressed.id)) {
            XCTAssertEqual($0 as? AgentToolError,
                           .failed("The draft couldn’t be sent. Open it in Compose to check the recipients."))
        }
        XCTAssertNotNil(backend.draft(unaddressed.id), "a draft that wasn't sent stays in the chat")
        await fixture.runtime.shutdown()
    }

    func testAReplyDraftCarriesTheThreadingHeaders() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let source = MessageSummary(
            id: MessageID("msg_threaded"), threadID: PlainpostFixtures.aliceThread.id, from: EmailAddress("alice@example.com"),
            fromDisplayName: nil, subject: "Plans", preview: "Friday?", smartCategory: .personal, labels: [], isSeen: false,
            mailboxPath: "INBOX", isDeleted: false, body: "Friday?", bodyHTML: nil, sentAt: nil,
            rfcMessageID: "<plans-2@example.com>", inReplyTo: "<plans-1@example.com>", references: ["<plans-1@example.com>"],
            replyTo: nil, to: [], cc: [], attachments: []
        )
        _ = try fixture.runtime.store.commitIncomingMessage(
            source, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: PlainpostFixtures.personalAccount.id, mailboxPath: "INBOX", uidValidity: 1, uid: 2, notificationEligible: false
        )

        let reply = try await backend.createReplyDraft(to: source.id, body: "Friday works.")
        let saved = try fixture.runtime.store.draft(id: DraftID(reply.id))
        XCTAssertEqual(saved.inReplyTo, "<plans-2@example.com>")
        XCTAssertEqual(saved.references, ["<plans-1@example.com>", "<plans-2@example.com>"])
        XCTAssertEqual(saved.sourceThreadID, PlainpostFixtures.aliceThread.id)
        await fixture.runtime.shutdown()
    }

    func testSendingADraftEditedInComposeSendsTheEditedVersion() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let draft = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")

        // Open in Compose: the same draft reopened in another composer, edited and saved.
        let stored = try fixture.runtime.store.draft(id: DraftID(draft.id))
        let compose = fixture.runtime.makeComposerViewModel()
        compose.restore(from: fixture.runtime.restoreSnapshot(forLocalDraft: stored))
        compose.to = "c@example.com"
        compose.subject = "Hello again"
        compose.bodyMarkdown = "Edited in Compose"
        try await compose.saveDraft()
        XCTAssertEqual(compose.lastDraftID, draft.id)

        XCTAssertEqual(backend.draft(draft.id)?.to, ["c@example.com"], "the confirm card shows what Compose saved")
        XCTAssertEqual(backend.draft(draft.id)?.subject, "Hello again")
        try await backend.sendDraft(draft.id)
        let scheduled = try XCTUnwrap(fixture.session.undoSend.undoLatestSend())
        XCTAssertEqual(scheduled.bodyMarkdown, "Edited in Compose")
        XCTAssertEqual(scheduled.to, "c@example.com")
        XCTAssertEqual(try fixture.runtime.store.draft(id: DraftID(draft.id)).bodyMarkdown, "Edited in Compose")

        // A sent draft can't be sent again.
        await XCTAssertThrowsErrorAsync(try await backend.sendDraft(draft.id)) {
            XCTAssertEqual($0 as? AgentToolError, .failed("That draft was sent or deleted."))
        }
        await fixture.runtime.shutdown()
    }

    func testADraftDeletedOutsideTheChatIsRefused() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let draft = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")
        try fixture.runtime.discardLocalDraft(try fixture.runtime.store.draft(id: DraftID(draft.id)))

        XCTAssertNil(backend.draft(draft.id))
        await XCTAssertThrowsErrorAsync(try await backend.sendDraft(draft.id)) {
            XCTAssertEqual($0 as? AgentToolError, .failed("That draft was sent or deleted."))
        }
        await XCTAssertThrowsErrorAsync(try await backend.updateDraft(draft.id, body: "x")) {
            XCTAssertEqual($0 as? AgentToolError, .failed("That draft was sent or deleted."))
        }
        XCTAssertTrue(fixture.runtime.localDrafts(accountID: PlainpostFixtures.personalAccount.id).isEmpty,
                      "nothing re-saves the deleted draft")
        XCTAssertNil(fixture.session.undoSend.undoLatestSend())
        await fixture.runtime.shutdown()
    }

    func testARemoteDraftHandedToComposeIsNoLongerTheChats() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        // As on a Sync Node runtime: the draft lives on the Node, with no row in this device's store.
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session, storedDraft: { _ in nil })
        let draft = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")
        XCTAssertEqual(backend.draft(draft.id)?.subject, "Hello", "until it's opened, the chat still has it")

        await backend.openDraft(draft.id)

        let handedOver = AgentToolError.failed("That draft is open in Compose now. Finish it there.")
        XCTAssertNil(backend.draft(draft.id))
        await XCTAssertThrowsErrorAsync(try await backend.updateDraft(draft.id, body: "x")) {
            XCTAssertEqual($0 as? AgentToolError, handedOver)
        }
        await XCTAssertThrowsErrorAsync(try await backend.sendDraft(draft.id)) {
            XCTAssertEqual($0 as? AgentToolError, handedOver)
        }
        XCTAssertNil(fixture.session.undoSend.undoLatestSend(), "nothing was sent from the chat")
        await fixture.runtime.shutdown()
    }

    func testALocalDraftOpenedInComposeStaysTheChats() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session)
        let draft = try await backend.createDraft(to: "b@example.com", subject: "Hello", body: "Hi")
        await backend.openDraft(draft.id)
        let updated = try await backend.updateDraft(draft.id, body: "Hi again")
        XCTAssertEqual(updated.body, "Hi again")
        await fixture.runtime.shutdown()
    }

    func testToolReportsNodeError() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session, calendarWriter: SyncRefusingCalendarWriter())
        let add = try XCTUnwrap(MailAgentWriteTools.make(backend: backend).first { $0.descriptor.name == "add_calendar_event" })
        let args: AgentJSON = ["title": "x", "start": "2026-10-15T18:30:00Z"]
        _ = await add.confirmation(for: args, context: AgentToolContext(knownIDs: [], scope: nil))
        await XCTAssertThrowsErrorAsync(try await add.run(args, context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual($0 as? AgentToolError, .failed("Couldn't reach Plainpost Sync. Try again."))
        }
        await fixture.runtime.shutdown()
    }

    func testCalendarAccessRefusalReadsAsWhatToTurnOn() async throws {
        let fixture = try await RuntimeAgentFixture.make(testCase: self)
        defer { fixture.cleanup() }
        let writer = RefusingCalendarWriter()
        let backend = RuntimeMailAgentBackend(runtime: fixture.runtime, session: fixture.session, calendarWriter: writer)
        let start = Date(timeIntervalSince1970: 1_800_000_000)

        await XCTAssertThrowsErrorAsync(try await backend.addEvent(
            AskMailCalendarItem(title: "x", start: start, end: nil, location: nil, notes: nil))) {
            XCTAssertEqual($0 as? AgentToolError,
                           .failed("Plainpost isn’t allowed to use Calendar. Turn it on in Settings › Privacy."))
        }
        await XCTAssertThrowsErrorAsync(try await backend.addReminder(AskMailReminderItem(title: "x", due: start, notes: nil))) {
            XCTAssertEqual($0 as? AgentToolError,
                           .failed("Plainpost isn’t allowed to use Reminders. Turn it on in Settings › Privacy."))
        }
        XCTAssertEqual(writer.attempts, 2)
        await fixture.runtime.shutdown()
    }

    func testACachedReadOnlyRuntimeRefusesLabelChanges() async throws {
        let directory = URL(fileURLWithPath: "/tmp").appendingPathComponent("pp-agent-ro-\(UUID().uuidString.prefix(8))")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let isolation = RuntimeKeychainIsolation(
            testCase: self,
            databaseURL: directory.appendingPathComponent("cached.sqlite"),
            keychainService: "RuntimeAgentReadOnly.\(UUID().uuidString)"
        )
        let seed = try SQLiteMailStore(path: isolation.configuration.databaseURL.path)
        try seed.migrate()
        let runtime = try PlainpostAppRuntime(
            configuration: isolation.configuration,
            notificationScheduler: NoopLocalNotificationScheduler(),
            accountAccess: .cachedReadOnly
        )
        do {
            try await runtime.applyLabel("travel", to: PlainpostFixtures.aliceMessage.id, selected: true)
            XCTFail("a cached read-only mailbox must refuse label changes")
        } catch {
            XCTAssertEqual(error as? PlainpostError,
                           .validationFailed("This cached mailbox is read-only while the account is offline."))
        }
        await runtime.shutdown()
    }
}

/// A read-write runtime over a temporary store with `PlainpostFixtures.aliceMessage` committed to
/// the personal account's inbox, and a mail session made from it.
@MainActor
struct RuntimeAgentFixture {
    let runtime: PlainpostAppRuntime
    let session: MailSession
    let cleanup: () -> Void

    static func make(
        testCase: XCTestCase, inboxMailActionHandler: (any InboxMailActionHandling)? = nil
    ) async throws -> RuntimeAgentFixture {
        let databaseURL = SQLiteTestFiles.databaseURL("runtime-agent")
        let account = PlainpostFixtures.personalAccount
        let isolation = RuntimeKeychainIsolation(
            testCase: testCase,
            databaseURL: databaseURL,
            keychainService: "RuntimeAgent.\(UUID().uuidString)"
        )
        isolation.runtimeDependencies.inboxMailActionHandler = inboxMailActionHandler
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        try seed.cacheAccounts([account])
        _ = try seed.replaceMailSource(
            AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            ),
            expectedGeneration: 0
        )
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: databaseURL,
                runtimeDependencies: isolation.runtimeDependencies
            ),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        _ = try runtime.store.commitIncomingMessage(
            PlainpostFixtures.aliceMessage,
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            notificationEligible: false
        )
        // The device-wide runtime acts on a message only after a list has read it.
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded,
            commitDelay: .zero,
            deviceAccount: nil,
            initialDestination: nil,
            initialSelectedMessageID: nil,
            onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        return RuntimeAgentFixture(runtime: runtime, session: session) {
            FileManager.default.removeSQLiteDatabase(at: databaseURL)
        }
    }
}

/// A mailbox action handler that moves the message in the store, the way a Direct account's
/// confirmed archive or move does, and reports where it went.
private final class StoreMovingInboxMailActionHandler: InboxMailActionHandling, @unchecked Sendable {
    var store: SQLiteMailStore?
    private(set) var calls: [(action: InboxMailAction, shownIn: String?)] = []

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        try await perform(action, messageID: messageID, shownIn: nil)
    }

    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn: String?) async throws -> InboxMailActionResult {
        calls.append((action, shownIn))
        let destination: String
        switch action {
        case .archive: destination = "Archive"
        case .move(let path): destination = path
        default: throw PlainpostError.validationFailed("Not used in this test.")
        }
        let actor = Actor(id: "test", kind: .user, displayName: "Test", permissions: .guiUser)
        let moved = try XCTUnwrap(store).moveMessage(messageID, toMailboxPath: destination, actor: actor)
        return InboxMailActionResult(messageID: messageID, action: action, mailboxPath: moved.mailboxPath)
    }
}

/// A calendar writer that is never allowed in, so tests never reach the real Calendar.
private final class RefusingCalendarWriter: AskMailCalendarWriting, @unchecked Sendable {
    private(set) var attempts = 0
    func addEvent(_ item: AskMailCalendarItem) async throws { attempts += 1; throw AskMailCalendarError.accessDenied }
    func addReminder(_ item: AskMailReminderItem) async throws { attempts += 1; throw AskMailCalendarError.accessDenied }
}

private struct SyncRefusingCalendarWriter: AskMailCalendarWriting {
    func addEvent(_ item: AskMailCalendarItem) async throws { throw AskMailCalendarError.plainpostCalendar("Couldn't reach Plainpost Sync. Try again.") }
    func addReminder(_ item: AskMailReminderItem) async throws {}
}
