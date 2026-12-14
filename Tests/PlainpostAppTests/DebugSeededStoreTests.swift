import Foundation
import XCTest
import PlainpostCore
import PlainpostDB
import PlainpostCoreNodeStore
import PlainpostCoreBridge
import PlainpostNodeSeeding
import PlainpostProtocolTypes
import PlainpostServiceIPC
import SQLite3
@testable import PlainpostUI
@testable import PlainpostApp

/// The seeded-store Debug launch: its switch, its corpus, and the in-process service its
/// mail actions go through.
@MainActor
final class DebugSeededStoreTests: XCTestCase {
    private var directory: URL!
    private var databaseURL: URL!
    private let now = Date(timeIntervalSince1970: 1_793_000_000)

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory
            // Short: the runtime's Local API socket goes here too.
            .appendingPathComponent("ss-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        databaseURL = directory.appendingPathComponent("plainpost.sqlite")
        MailStoreChangeSignal.debugKeepsChangesInProcess = true
    }

    override func tearDown() async throws {
        MailStoreChangeSignal.debugKeepsChangesInProcess = false
        try? FileManager.default.removeItem(at: directory)
    }

    func testTheSwitchIsInertWithoutTheExactFlag() throws {
        let id = PlainpostDebugSeededStore.debugBundleIdentifier
        XCTAssertFalse(try PlainpostDebugSeededStore.resolve(environment: [:], bundleIdentifier: "com.marynavdovenko.Plainpost"))
        XCTAssertFalse(try PlainpostDebugSeededStore.resolve(environment: [:], bundleIdentifier: "com.example.other"))
        // The renamed bundle, reopened without the flag, still never runs as the real app.
        XCTAssertTrue(try PlainpostDebugSeededStore.resolve(environment: [:], bundleIdentifier: id))
        XCTAssertTrue(try PlainpostDebugSeededStore.resolve(environment: ["PLAINPOST_SEEDED_STORE": "1"], bundleIdentifier: id))
        XCTAssertThrowsError(try PlainpostDebugSeededStore.resolve(
            environment: ["PLAINPOST_SEEDED_STORE": "true"], bundleIdentifier: id
        )) { XCTAssertEqual($0 as? PlainpostDebugSeededStore.Error, .invalidValue) }
        XCTAssertThrowsError(try PlainpostDebugSeededStore.resolve(
            environment: ["PLAINPOST_SEEDED_STORE": "1", "PLAINPOST_MAILBOX_UI_ACCEPTANCE": "1"], bundleIdentifier: id
        )) { XCTAssertEqual($0 as? PlainpostDebugSeededStore.Error, .conflictsWithMailboxUIAcceptance) }
    }

    /// Under the installed app's identifier, `UserDefaults.standard` is the installed app's.
    /// Each launch resets the onboarding keys, unless asked to keep them to check a relaunch.
    func testOnboardingKeysResetUnlessKept() throws {
        let suite = "seeded-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let apply = { PlainpostDebugSeededStore.applyOnboardingKeys(environment: $0, defaults: defaults) }

        // An earlier seeded run's Completed doesn't count as a saved step.
        defaults.set(true, forKey: OnboardingModel.completedKey)
        apply(["PLAINPOST_SEEDED_ONBOARDING": "1", "PLAINPOST_SEEDED_KEEP_ONBOARDING": "1"])
        XCTAssertEqual(defaults.string(forKey: OnboardingModel.stepKey), "welcome", "nothing saved yet: starts")
        defaults.set("splits", forKey: OnboardingModel.stepKey)
        apply(["PLAINPOST_SEEDED_ONBOARDING": "1", "PLAINPOST_SEEDED_KEEP_ONBOARDING": "1"])
        XCTAssertEqual(defaults.string(forKey: OnboardingModel.stepKey), "splits", "the saved step stays")
        apply(["PLAINPOST_SEEDED_KEEP_ONBOARDING": "1"])
        XCTAssertEqual(defaults.string(forKey: OnboardingModel.stepKey), "splits")

        apply(["PLAINPOST_SEEDED_ONBOARDING": "1"])
        XCTAssertEqual(defaults.string(forKey: OnboardingModel.stepKey), "welcome", "without it: reset")
        apply([:])
        XCTAssertNil(defaults.string(forKey: OnboardingModel.stepKey))
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))
    }

    func testTheSwitchRefusesTheInstalledAppsDefaults() {
        for identifier in ["com.marynavdovenko.Plainpost", nil] {
            XCTAssertThrowsError(try PlainpostDebugSeededStore.resolve(
                environment: ["PLAINPOST_SEEDED_STORE": "1"], bundleIdentifier: identifier
            )) { XCTAssertEqual($0 as? PlainpostDebugSeededStore.Error, .sharesTheInstalledAppsDefaults) }
        }
    }

    func testTheCorpusFillsEveryDefaultSplit() throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: now)
        let store = try SQLiteMailStore(path: databaseURL.path)

        XCTAssertEqual(store.accounts.map(\.displayName).sorted(), ["Personal", "Work"])
        XCTAssertEqual(try store.mailSource(accountID: DebugSeededMailFixture.personalAccountID).kind, .direct)
        let work = try store.mailSource(accountID: DebugSeededMailFixture.workAccountID)
        XCTAssertEqual(work.kind, .nodeBacked)
        XCTAssertEqual(work.mode, .node)

        let inbox = Self.inboxSeeds
        let assignments = try store.inboxSplitAssignments(messageIDs: inbox.map(\.id))
        var conversations: [InboxSplitID: Set<String>] = [:]
        for (id, conversation) in inbox {
            conversations[try XCTUnwrap(assignments[id]), default: []].insert(conversation)
        }
        let unread = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        for (split, expected) in DebugSeededMailFixture.expectedInbox {
            XCTAssertEqual(conversations[split]?.count, expected.conversations, "\(split.rawValue) conversations")
            XCTAssertEqual(unread[split], expected.unread, "\(split.rawValue) unread")
        }
        XCTAssertEqual(Set(conversations.keys), Set(DebugSeededMailFixture.expectedInbox.keys))

        // The threads the user wrote in are Important, whatever their category.
        XCTAssertEqual(assignments[MessageID("seeded-work-ratelimit-1")], .important)
        // Newsletters carry List-Unsubscribe; starred mail is starred, in both accounts.
        XCTAssertNotNil(try store.messageSummary(id: MessageID("seeded-personal-brief"))?.listUnsubscribe)
        XCTAssertEqual(try store.messageSummary(id: MessageID("seeded-personal-photos"))?.isFlagged, true)
        XCTAssertEqual(try store.messageSummary(id: MessageID("seeded-work-offsite"))?.isFlagged, true)
        // Get Me To Zero has old mail to clear: conversations last active over a month ago.
        let old = try store.inboxMessageIDs(
            olderThan: now.addingTimeInterval(-30 * 86_400), keepUnread: false, keepStarred: false, accountFilter: .all
        )
        XCTAssertEqual(old.conversationCount, 9)
        // Both accounts are past their first sync: no skeleton rows, no "Updating…".
        XCTAssertEqual(try store.accountSyncProgress(now: now), [])
        // Two seeded Smart Inbox labels beside the built-in Auto Labels, offered by the split library.
        XCTAssertEqual(
            try store.mailLabels(effectiveFor: nil).filter(\.isSmartInboxEnabled).map(\.title).sorted(),
            ["Clients", "Family", "Marketing", "News", "Pitch", "Social"]
        )
    }

    /// `PLAINPOST_SEEDED_HAND_CHECKS=1`: the seeded Mac gets the hand-check corpus (lists past 200, a long
    /// conversation, a second Sync Node) on its Personal account, through the seed's writer core.
    func testTheHandChecksAddTheirCorpus() throws {
        try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: now) {
            try DebugSeededMailFixture.seed(databaseURL: $0, now: $1, handChecks: true)
        }
        let store = try SQLiteMailStore(path: databaseURL.path)
        let personal = DebugSeededMailFixture.personalAccountID
        XCTAssertGreaterThan(try store.mailboxListMessages(inMailboxPath: "Sent", accountID: personal, limit: 500, query: "").count, 200)
        XCTAssertGreaterThan(try store.flaggedListMessages(accountFilter: .accounts([personal]), limit: 500).count, 200)
        XCTAssertGreaterThan(try store.labelListMessages(labelID: DebugHandCheckCorpus.labelID, accountIDs: [personal], limit: 500).count, 200)
        XCTAssertEqual(Set(store.accounts.map(\.displayName)), ["Personal", "Work", "Studio", "Studio Billing"])
        XCTAssertEqual(try store.mailSource(accountID: DebugHandCheckCorpus.secondNodeAccounts[0].id).nodeID,
                       DebugHandCheckCorpus.secondNodeID)
    }

    /// The key on a relaunch of a kept store (`PLAINPOST_SEEDED_STORE_DIR`): a store an earlier run seeded without
    /// the hand checks takes the corpus when a later run asks, once, and its Hand Check label is an Auto Label the
    /// sidebar lists.
    func testTheHandChecksKeyTakesEffectOnAStoreAnEarlierRunSeeded() throws {
        try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: now)
        let before = try SQLiteMailStore(path: databaseURL.path)
        XCTAssertFalse(DebugHandCheckCorpus.isSeeded(in: before))
        for _ in 0..<2 {
            try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: now) {
                try DebugSeededMailFixture.seedHandChecks(databaseURL: $0, now: $1)
            }
        }
        let store = try SQLiteMailStore(path: databaseURL.path)
        let personal = DebugSeededMailFixture.personalAccountID
        XCTAssertTrue(DebugHandCheckCorpus.isSeeded(in: store))
        XCTAssertEqual(try store.labelListMessages(labelID: DebugHandCheckCorpus.labelID, accountIDs: [personal], limit: 500).count, 220)
        let label = try XCTUnwrap(try store.mailLabel(id: DebugHandCheckCorpus.labelID))
        XCTAssertTrue(label.isSmartInboxEnabled, "an Auto Label, so the drawer lists it")
    }

    /// The seed's writes the core owns (drafts, send requests, labels, account setup) go through a
    /// writer core, as the service's would, and land in the core's own file.
    func testTheSeedWritesThroughTheWriterCore() throws {
        try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: now)
        let coreFile = directory.appendingPathComponent("Core/core-mail.sqlite")
        XCTAssertTrue(FileManager.default.fileExists(atPath: coreFile.path))
        let store = try SQLiteMailStore(path: databaseURL.path)
        XCTAssertNil(store.coreMailWriter, "the seed's writer is gone once it's done")
        XCTAssertEqual(store.accounts.map(\.displayName).sorted(), ["Personal", "Work"])
        XCTAssertEqual(try store.draft(id: DraftID("drf_seeded_dinner")).subject, "Saturday dinner")
        // Each routed write is a core mutation: SaveDraft, RequestSend, the labels, the setups.
        let kinds = Set(try Self.coreStrings(coreFile, "SELECT DISTINCT kind FROM core_changes"))
        XCTAssertTrue(kinds.contains("draftSaved"), "\(kinds)")
        XCTAssertEqual(try Self.coreStrings(coreFile, "SELECT id FROM drafts WHERE id = 'drf_seeded_agent_quote'"),
                       ["drf_seeded_agent_quote"])
        // The seeded rule is a definition (P6-u3): the core holds it, written through the same writer core.
        XCTAssertEqual(try Self.coreStrings(coreFile, "SELECT id FROM core_mail_rules"),
                       [DebugSeededMailFixture.newsRuleID])
    }

    func testTheMailFixtureModeNeedsItsFlag() {
        let environment = [
            "PLAINPOST_MAIL_FIXTURE_IMAP_PORT": "9993", "PLAINPOST_MAIL_FIXTURE_SMTP_PORT": "9465",
            "PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR": Data([1, 2]).base64EncodedString(),
            "PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR": Data([3]).base64EncodedString(),
        ]
        XCTAssertNil(DebugSeededCoreMailFixture.fromEnvironment(environment))
        XCTAssertFalse(DebugSeededCoreMailFixture.isRequested(environment))
        var on = environment
        on["PLAINPOST_SEEDED_MAIL_FIXTURE"] = "1"
        let fixture = DebugSeededCoreMailFixture.fromEnvironment(on)
        XCTAssertEqual(fixture?.imapPort, 9993)
        XCTAssertEqual(fixture?.smtpPort, 9465)
        XCTAssertEqual(fixture?.imapAnchor, Data([1, 2]))
        XCTAssertEqual(fixture?.user, "reader@example.test")
        let account = fixture?.account
        XCTAssertEqual(account?.id, DebugSeededCoreMailFixture.accountID)
        XCTAssertEqual(account?.imapHost, "127.0.0.1")
        XCTAssertEqual(account?.smtpPort, 9465)
        XCTAssertEqual(account?.username, "reader@example.test")
    }

    /// The first column of `sql`'s rows, read from the core's own file.
    private static func coreStrings(_ file: URL, _ sql: String) throws -> [String] {
        var database: OpaquePointer?
        guard sqlite3_open_v2(file.path, &database, SQLITE_OPEN_READONLY, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed("open \(file.path)")
        }
        defer { sqlite3_close(database) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(database, sql, -1, &statement, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed(String(cString: sqlite3_errmsg(database)))
        }
        defer { sqlite3_finalize(statement) }
        var rows: [String] = []
        while sqlite3_step(statement) == SQLITE_ROW {
            rows.append(sqlite3_column_text(statement, 0).map { String(cString: $0) } ?? "")
        }
        return rows
    }

    func testMailActionsChangeTheSeededStoreForBothAccounts() async throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: now)
        let store = try SQLiteMailStore(path: databaseURL.path)
        let service = try DebugSeededServiceClient(databaseURL: databaseURL)
        let direct = "seeded-personal-dinner"
        let node = "seeded-work-linear"

        // Done and Delete go store first over the core channel too (A5; the CLI's on the contract, agent-actions
        // slice 8): no service operation is left for them.
        for (id, account) in [(direct, "seeded-personal"), (node, "seeded-work")] {
            _ = try await Self.coreSubmit(service, .mailboxAction(.init(
                accountID: account, messageID: id, action: .archive, operationID: UUID().uuidString.lowercased())))
            XCTAssertEqual(try store.membership(for: MessageID(id)).mailboxPath, "Archive", id)
        }
        // Opening a message is the person's mail.mark_read (agent-actions section 16: the typed read state is retired).
        _ = try await Self.coreSubmit(service, .performAction(.init(
            action: .mailMarkRead(.init(messageIDs: ["seeded-work-ci"])), actor: .init(origin: .human, surface: .ui),
            context: .init(attended: true, tainted: false), idempotencyKey: UUID().uuidString.lowercased())))
        XCTAssertEqual(try store.messageSummary(id: MessageID("seeded-work-ci"))?.isSeen, true)
        // The star goes store first over the core channel (client-runtime A5), as the app sends it.
        for (id, account) in [("seeded-personal-parcel", "seeded-personal"), ("seeded-work-lenny", "seeded-work")] {
            _ = try await Self.coreSubmit(service, .mailboxAction(.init(
                accountID: account, messageID: id, action: .flag, operationID: UUID().uuidString.lowercased())))
            XCTAssertEqual(try store.messageSummary(id: MessageID(id))?.isFlagged, true, id)
        }
        _ = try await Self.coreSubmit(service, .mailboxAction(.init(
            accountID: "seeded-work", messageID: "seeded-work-slack", action: .delete, operationID: UUID().uuidString.lowercased())))
        XCTAssertEqual(try store.membership(for: MessageID("seeded-work-slack")).mailboxPath, "Trash")

    }

    /// The seeded stand-in's core channel: a store-first Done shows at once with its undo entry, Undo inside the
    /// window cancels it (the message is back in the Inbox), and the same entry can't be undone twice.
    func testTheSeededCoreChannelJournalsUndoesAndCancels() async throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: now)
        let store = try SQLiteMailStore(path: databaseURL.path)
        let service = try DebugSeededServiceClient(databaseURL: databaseURL)
        for (id, account) in [("seeded-personal-dinner", "seeded-personal"), ("seeded-work-linear", "seeded-work")] {
            let made = try await Self.coreSubmit(service, .mailboxAction(.init(
                accountID: account, messageID: id, action: .archive, operationID: UUID().uuidString.lowercased(),
                undoWindowMs: 8_000, undoTitle: "Done")))
            guard case .mailIntentDispatch(let dispatch) = made, let entryID = dispatch.undoEntryID else {
                return XCTFail("\(made)")
            }
            XCTAssertNotNil(dispatch.notBefore, "still in its window")
            XCTAssertEqual(try store.membership(for: MessageID(id)).mailboxPath, "Archive", id)
            guard case .undoResult(let undone) = try await Self.coreSubmit(service, .undo(.init(entryID: entryID, actor: .init(origin: .human, surface: .ui)))) else {
                return XCTFail("undo answered another result")
            }
            XCTAssertEqual(undone.steps.map(\.undoneBy), [.cancel])
            XCTAssertEqual(try store.membership(for: MessageID(id)).mailboxPath, "INBOX", id)
            let again = try await service.performCoreRequest(
                JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .undo(.init(entryID: entryID, actor: .init(origin: .human, surface: .ui))))), submit: true)
            XCTAssertEqual(try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: again).error?.code, .alreadyUndone)
        }
        // A batch's change has no entry: Undo cancels it by its operation ID.
        let operationID = UUID().uuidString.lowercased()
        _ = try await Self.coreSubmit(service, .mailboxAction(.init(
            accountID: "seeded-personal", messageID: "seeded-personal-parcel", action: .delete, operationID: operationID,
            undoWindowMs: 8_000)))
        XCTAssertEqual(try store.membership(for: MessageID("seeded-personal-parcel")).mailboxPath, "Trash")
        _ = try await Self.coreSubmit(service, .cancelMailIntent(.init(operationID: operationID)))
        XCTAssertEqual(try store.membership(for: MessageID("seeded-personal-parcel")).mailboxPath, "INBOX")
    }

    /// A person's action in the seeded Mac app (agent-actions slice 9): one `PerformAction` over the core channel,
    /// applied at once across both seeded accounts with one undo entry, which Undo takes back whole; a label has none.
    func testTheSeededCoreChannelAnswersAPersonsPerformActionWithOneEntry() async throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: now)
        let store = try SQLiteMailStore(path: databaseURL.path)
        let service = try DebugSeededServiceClient(databaseURL: databaseURL)
        let ids = ["seeded-personal-dinner", "seeded-work-linear"]
        let made = try await Self.coreSubmit(service, .performAction(.init(
            action: .mailArchive(.init(messageIDs: ids, shownIn: "INBOX")), actor: .init(origin: .human, surface: .ui),
            context: .init(attended: true, tainted: false), idempotencyKey: UUID().uuidString.lowercased(),
            undoWindowMs: 8_000, undoTitle: "2 Done")))
        guard case .actionResult(let result) = made, let entryID = result.undo?.undoEntryID else { return XCTFail("\(made)") }
        XCTAssertEqual(result.targets.map(\.outcome), [.queued, .queued])
        for id in ids { XCTAssertEqual(try store.membership(for: MessageID(id)).mailboxPath, "Archive", id) }
        guard case .undoResult(let undone) = try await Self.coreSubmit(service, .undo(.init(entryID: entryID, actor: .init(origin: .human, surface: .ui)))) else {
            return XCTFail("undo answered another result")
        }
        XCTAssertEqual(undone.steps.map(\.undoneBy), [.cancel, .cancel])
        for id in ids { XCTAssertEqual(try store.membership(for: MessageID(id)).mailboxPath, "INBOX", id) }

        let label = try await Self.coreSubmit(service, .performAction(.init(
            action: .mailLabelAdd(.init(messageIDs: ["seeded-personal-dinner"], labelID: DebugSeededMailFixture.familyLabelID)),
            actor: .init(origin: .human, surface: .ui), context: .init(attended: true, tainted: false),
            idempotencyKey: UUID().uuidString.lowercased())))
        guard case .actionResult(let labelled) = label else { return XCTFail("\(label)") }
        XCTAssertEqual(labelled.targets.map(\.outcome), [.done])
        XCTAssertNil(labelled.undo?.undoEntryID)
    }

    private static func coreSubmit(_ service: DebugSeededServiceClient, _ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let raw = try await service.performCoreRequest(
            JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: request)), submit: true)
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        guard response.ok, let result = response.result else { throw MailCoreRefusal(code: response.error?.code ?? .internal, message: "") }
        return result
    }

    /// The Mac's runtime over the seeded store: no mail authority, so the Smart Inbox has its
    /// split tabs, with the corpus's unread counts.
    func testTheSeededRuntimeShowsSplitTabs() async throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: Date())
        let runtime = try PlainpostAppRuntime(
            debugSeededStoreAt: databaseURL, serviceClient: DebugSeededServiceClient(databaseURL: databaseURL)
        )
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .smartInbox, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        session.mailbox.applySmartInboxEnabled(true)
        session.mailbox.setDestination(.smartInbox)
        XCTAssertTrue(session.splits.isConnected)
        XCTAssertTrue(session.mailbox.showsSplitTabs)
        session.reloadSplits()
        await session.splits.settled()
        XCTAssertEqual(session.splits.tabs.map(\.id.rawValue), ["important", "all", "notifications", "newsletters", "updates"])
        for tab in session.splits.tabs where tab.id != .all {
            XCTAssertEqual(tab.unreadCount, DebugSeededMailFixture.expectedInbox[tab.id]?.unread, tab.id.rawValue)
        }
        XCTAssertEqual(session.splits.tabs.first { $0.id == .all }?.unreadCount,
                       DebugSeededMailFixture.expectedInbox.values.map(\.unread).reduce(0, +), "All: every split's unread")
    }

    /// E on a reply takes the conversation's older Inbox message too, on a Direct account and a
    /// Node-mirror one alike, through the runtime's own wiring and the seeded service: the
    /// older message doesn't come back as the row.
    func testDoneOnAReplyLeavesNothingOfTheConversationInTheInbox() async throws {
        try DebugSeededMailFixture.seed(databaseURL: databaseURL, now: Date())
        let client = try DebugSeededServiceClient(databaseURL: databaseURL)
        let runtime = try PlainpostAppRuntime(debugSeededStoreAt: databaseURL, serviceClient: client)
        defer { Task { await runtime.shutdown() } }
        _ = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .smartInbox, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        let store = try SQLiteMailStore(path: databaseURL.path)
        for (reply, older) in [("seeded-personal-plan-3", "seeded-personal-plan-1"), ("seeded-work-roadmap-3", "seeded-work-roadmap-1")] {
            XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(older)), ["INBOX"])
            session.actions.perform(.archive, messageID: reply, scope: .threadedList)
            await session.actions.waitForStartedActions()
            XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(reply)), ["Archive"], reply)
            XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(older)), ["Archive"], older)
        }
        // Not done brings both back; Trash and Move then take the whole conversation too.
        let reply = "seeded-work-roadmap-3", older = "seeded-work-roadmap-1"
        var failures: [String] = []
        session.actions.reportFailure = { failures.append($0) }
        session.actions.perform(.move(to: "INBOX"), messageID: reply, isNotDone: true, scope: .threadedList)
        await session.actions.waitForStartedActions()
        XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(reply)), ["INBOX"])
        XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(older)), ["INBOX"], "Not done takes the older message back")
        XCTAssertEqual(failures, [])
        session.actions.perform(.move(to: "Archive"), messageID: reply, scope: .threadedList)
        await session.actions.waitForStartedActions()
        XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(older)), ["Archive"], "Move takes the older message")
    }

    /// Send & Done through a writer core of the store's own (the app's path): the core marks the conversation Done
    /// once the send went out (here the app sent it, so it is armed with no sends), its other Inbox messages too, with
    /// the Done's Undo.
    func testSendAndDoneInTheCoreTakesTheConversation() async throws {
        try PlainpostDebugSeededStore.seedThroughWriterCore(databaseURL: databaseURL, now: Date())
        let core = try PlainpostCore(configuration: .init(
            dataDirectory: PlainpostCoreRuntime.dataDirectory(besideDatabase: databaseURL), role: .writer, debugHooks: true
        ))
        CoreMailStoreWriter.install(on: core)
        CoreMailStoreReader.install(on: core)
        defer {
            CoreMailStoreReader.uninstall(from: core)
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        let store = try SQLiteMailStore(path: databaseURL.path)
        let messageID = "seeded-work-roadmap-3"
        let accountID = try XCTUnwrap(store.accountID(forMessageID: MessageID(messageID)))
        let arming = CoreSendAndDone(store: store, undoWindow: { .seconds(30) }, backstop: .milliseconds(100))
        let target = SendAndDoneTarget(messageID: messageID, originWindowID: nil)
        let armed = await arming.arm(target, accountID: accountID, jobIDs: [], reach: .reader)
        XCTAssertTrue(armed)
        guard case .made(let undoEntryID) = await arming.end(of: target.armID) else { return XCTFail("the core didn't mark it Done") }
        XCTAssertNotNil(undoEntryID, "the Done has its Undo")
        XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID(messageID)), ["Archive"])
        XCTAssertEqual(try store.mailboxPaths(forMessage: MessageID("seeded-work-roadmap-1")), ["Archive"])
    }

    /// A Sync Node runtime's lookup: a row outside the Inbox takes nothing along from a list;
    /// deleted mail and other cases of the name are handled as the store does.
    func testNodeRuntimeSiblingsFollowTheStoresRule() {
        func message(_ id: String, _ path: String, deleted: Bool = false) -> MessageSummary {
            MessageSummary(
                id: MessageID(id), threadID: ThreadID("t"), from: EmailAddress("a@b.example"), subject: "s", preview: "",
                smartCategory: .personal, labels: [], isSeen: true, mailboxPath: path, isDeleted: deleted, body: ""
            )
        }
        let messages = [message("filed", "Projects"), message("in", "inbox"), message("in2", "INBOX"), message("gone", "INBOX", deleted: true)]
        XCTAssertNil(PlainpostAppRuntime.nodeConversationSiblings(of: ["filed"], reach: .mailbox("INBOX", requireMember: true), in: messages)["filed"]?.map(\.id))
        XCTAssertEqual(PlainpostAppRuntime.nodeConversationSiblings(of: ["filed"], reach: .mailbox("INBOX", requireMember: false), in: messages)["filed"]?.map(\.id), ["in", "in2"])
        XCTAssertEqual(PlainpostAppRuntime.nodeConversationSiblings(of: ["in"], reach: .mailbox("INBOX", requireMember: true), in: messages)["in"]?.map(\.id), ["in2"])
        XCTAssertEqual(PlainpostAppRuntime.nodeConversationSiblings(of: ["in"], reach: .ownMailbox, in: messages)["in"]?.map(\.id), ["in2"])
        XCTAssertNil(PlainpostAppRuntime.nodeConversationSiblings(of: ["filed"], reach: .ownMailbox, in: messages)["filed"]?.map(\.id))
        let done = [message("row", "Archive"), message("older", "Archive"), message("mine", "Archive"), message("mine", "Sent"), message("back", "INBOX"), message("back", "Archive")]
        XCTAssertEqual(PlainpostAppRuntime.nodeConversationSiblings(of: ["row"], reach: .done(includingSent: false), in: done)["row"]?.map(\.id), ["older"])
        XCTAssertEqual(PlainpostAppRuntime.nodeConversationSiblings(of: ["row"], reach: .done(includingSent: true), in: done)["row"]?.map(\.id), ["older", "mine"])
    }

    /// The Node's mutations name a message: a sibling in a folder and the Inbox could lose its
    /// Inbox copy, so it isn't taken from the folder. Drafts never are; Spam leaves own mail.
    func testNodeRuntimeSiblingsKeepTheCopiesTheNodeWouldNotActOn() {
        func message(_ id: String, _ path: String, from: String = "a@b.example") -> MessageSummary {
            MessageSummary(
                id: MessageID(id), threadID: ThreadID("t"), from: EmailAddress(from), subject: "s", preview: "",
                smartCategory: .personal, labels: [], isSeen: true, mailboxPath: path, isDeleted: false, body: ""
            )
        }
        let messages = [
            message("row", "Projects"), message("both", "Projects"), message("both", "INBOX"), message("only", "Projects"),
            message("draft", "Projects"), message("draft", "Drafts"), message("mine", "Projects", from: "me@b.example"),
            message("sent", "Projects"), message("sent", "Sent"),
        ]
        let siblings: (MailConversationReach, Set<String>) -> [MailSibling]? = {
            PlainpostAppRuntime.nodeConversationSiblings(of: ["row"], reach: $0, ownAddresses: $1, in: messages)["row"]
        }
        let reach = MailConversationReach.mailbox("Projects", requireMember: true)
        XCTAssertEqual(siblings(reach, [])?.map(\.id), ["only", "mine", "sent"])
        XCTAssertEqual(siblings(reach, [])?.first?.mailboxPath, "Projects")
        XCTAssertEqual(siblings(.notOwnMail(reach), ["me@b.example"])?.map(\.id), ["only"])
    }

    /// Each Inbox message with its conversation (thread, else itself).
    private static var inboxSeeds: [(id: MessageID, conversation: String)] {
        [(DebugSeededMailFixture.personal, DebugSeededMailFixture.personalAccountID),
         (DebugSeededMailFixture.work, DebugSeededMailFixture.workAccountID)].flatMap { seeds, account in
            seeds.filter { $0.mailbox == .inbox }.map {
                (DebugSeededMailFixture.messageID($0, account: account), "\(account.rawValue)-\($0.thread ?? $0.id)")
            }
        }
    }
}
