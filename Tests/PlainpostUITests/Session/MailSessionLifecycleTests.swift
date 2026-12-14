#if os(macOS)
import AppKit
#endif
import SwiftUI
import XCTest
import PlainpostAI
import PlainpostCore
import PlainpostDB
import PlainpostAccountRuntime
import PlainpostTestSupport
@testable import PlainpostUI
import Combine
import PlainpostOperations

private final class PublicationMailboxHints: @unchecked Sendable {
    private let lock = NSLock()
    private var value = 0
    func record() { lock.withLock { value += 1 } }
    var count: Int { lock.withLock { value } }
}

@MainActor
final class MailSessionLifecycleTests: XCTestCase {
    func testFailedAtomicIncomingCommitRollsBackWithoutMailboxHint() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-publication-rollback-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        let account = PlainpostFixtures.personalAccount
        try store.cacheAccounts([account])
        let hints = PublicationMailboxHints()
        let observation = NotificationCenter.default.addObserver(
            forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil
        ) { notification in
            if [.mailbox, .all].contains(MailStoreChangeSignal.scope(from: notification)) { hints.record() }
        }
        defer { NotificationCenter.default.removeObserver(observation) }
        let message = MessageSummary(id: MessageID("publication-rollback"), threadID: nil,
            from: EmailAddress("sender@example.test"), subject: "Rollback", preview: "Synthetic", smartCategory: .personal)
        let metadata = IncomingMessageSearchMetadata(to: [], cc: [], bcc: [],
            attachments: [.init(filename: "different.pdf", mimeType: "application/pdf")], messageIdentifiers: [])
        let payload = IncomingMessageAttachmentPayload(partPath: "2", filename: "actual.pdf",
            mimeType: "application/pdf", data: Data("synthetic".utf8))
        XCTAssertThrowsError(try store.commitIncomingMessage(message, metadata: metadata, attachments: [payload],
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 7, uid: 44, notificationEligible: false))
        XCTAssertNil(try store.messageSummary(id: message.id))
        XCTAssertTrue(try store.incomingMessageAttachments(messageID: message.id).isEmpty)
        XCTAssertFalse(try store.cachedUIDs(accountID: account.id, mailboxPath: "INBOX", uidValidity: 7).contains(44))
        XCTAssertEqual(hints.count, 0, "A rolled-back transaction must not emit a committed-mail hint")
        // Notifications post synchronously: positive acknowledgment validates
        // this observer without a negative sleep or an inverted expectation.
        MailStoreChangeSignal.post(scope: .mailbox)
        XCTAssertEqual(hints.count, 1)
    }

    private func publicationWait(_ condition: @MainActor () -> Bool) async -> Bool {
        let deadline = ContinuousClock.now.advanced(by: .seconds(5))
        while !condition(), ContinuousClock.now < deadline {
            try? await Task.sleep(for: .milliseconds(10))
        }
        return condition()
    }

    func testDisabledSmartInboxPreferenceUsesAllInboxesAtSessionLaunchAndRejectsReentry() throws {
        let suite = "SmartInboxSessionPolicy.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set(false, forKey: "Plainpost.smartInbox.enabled")
        let settings = AIProviderSettingsViewModel.preview(
            preferenceStore: UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        )
        let session = MailSession.make(aiProviderSettings: settings, initialDestination: .smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        session.mailbox.enterMailbox(.smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertEqual(session.mailbox.currentListContext(), .mailbox(destination: .allInboxes))
    }

    func testUnavailableAIGenerationHidesSmartInboxFromTheSession() throws {
        let suite = "SmartInboxSessionPreIOS26.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSmartInboxMode(.allMail)
        let settings = AIProviderSettingsViewModel.production(
            preferenceStore: preferences, aiGenerationAvailable: false
        )
        let session = MailSession.make(aiProviderSettings: settings, initialDestination: .smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        session.mailbox.enterMailbox(.smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertFalse(session.maintenance.smartInboxEnabled)
        XCTAssertFalse(session.commandCenter.filteredCommands.contains { $0.id == "go_smart_inbox" })
    }

    func testDisablingSmartInboxReroutesOpenReaderAndRetainedCommandsWhileOtherActivityRemains() {
        let settings = AIProviderSettingsViewModel.preview()
        let session = MailSession.make(aiProviderSettings: settings, initialDestination: .smartInbox)
        session.mailbox.openMessage("m1", from: .mailbox(destination: .smartInbox))
        settings.setSmartInboxMode(.off)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertEqual(session.mailbox.mailboxNavigation.route, .list(.mailbox(destination: .allInboxes)))
        session.mailbox.setDestination(.smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertFalse(session.maintenance.smartInboxEnabled)
        XCTAssertFalse(session.commandCenter.filteredCommands.contains { $0.id == "go_smart_inbox" })
        XCTAssertThrowsError(try session.commandCenter.execute(commandID: "go_smart_inbox"))
        XCTAssertTrue(session.commandCenter.filteredCommands.contains { $0.id == "search_mail" })
        session.activity.hostActivities = [.hostSync(accountTitle: "Synthetic", detail: nil, fraction: nil)]
        XCTAssertEqual(session.activity.activities.map(\.kind), [.sync])
        settings.setSmartInboxMode(.allMail)
        XCTAssertTrue(session.maintenance.smartInboxEnabled)
        session.mailbox.enterMailbox(.smartInbox)
        XCTAssertEqual(session.mailbox.selectedDestination, .smartInbox)
    }

    func testSwitchingBetweenEnabledSmartInboxModesPreservesCommandCenterSelection() {
        let settings = AIProviderSettingsViewModel.preview()
        let commandCenter = CommandCenterViewModel()
        let session = MailSession.make(commandCenter: commandCenter, aiProviderSettings: settings)
        commandCenter.select(commandID: "go_drafts")
        XCTAssertEqual(session.commandCenter.selectedCommandID, "go_drafts")
        // .allMail -> .newMailOnly is enabled -> enabled: it must not look like a disable/re-enable
        // to subscribers, or it clobbers unrelated state such as the command palette's selection.
        settings.setSmartInboxMode(.newMailOnly)
        XCTAssertTrue(settings.smartInboxEnabled)
        XCTAssertEqual(
            session.commandCenter.selectedCommandID, "go_drafts",
            "Switching between enabled Smart Inbox modes must not reset the command palette selection"
        )
    }

    func testRetainedSmartInboxMessageCallbackAfterDisableKeepsAllInboxesReaderAndBack() {
        let settings = AIProviderSettingsViewModel.preview()
        let session = MailSession.make(aiProviderSettings: settings, initialDestination: .smartInbox)
        let retainedRowOpen = { session.openMailboxMessage("m1", destination: .smartInbox, from: .mailbox(destination: .smartInbox)) }
        settings.setSmartInboxMode(.off)
        retainedRowOpen()
        XCTAssertFalse(settings.smartInboxEnabled)
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertEqual(session.mailbox.mailboxNavigation.route,
            .reader(messageID: "m1", returnContext: .mailbox(destination: .allInboxes)))
        session.mailbox.returnToList()
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
        XCTAssertEqual(session.mailbox.mailboxNavigation.route,
            .list(.mailbox(destination: .allInboxes)))
        settings.setSmartInboxMode(.allMail)
        retainedRowOpen()
        XCTAssertEqual(session.mailbox.selectedDestination, .smartInbox)
        XCTAssertEqual(session.mailbox.mailboxNavigation.route,
            .reader(messageID: "m1", returnContext: .mailbox(destination: .smartInbox)))
    }

    private func hooks(
        failures: @escaping @MainActor (String) -> Void = { _ in },
        askMail: @escaping @MainActor (String) -> Void = { _ in },
        approvals: @escaping @MainActor () -> Void = {},
        allowsRefresh: @escaping @MainActor () -> Bool = { true },
        markReadFailed: @escaping @MainActor (String) -> Void = { _ in },
        attachmentEvent: @escaping @MainActor (PlainpostAttachmentEvent) -> Void = { _ in }
    ) -> MailSessionLifecycleHooks {
        MailSessionLifecycleHooks(
            reportFailure: failures,
            presentAskMail: askMail,
            didRefreshApprovals: approvals,
            allowsSmartInboxRefreshOnAppear: allowsRefresh,
            markReadFailed: markReadFailed,
            attachmentEvent: attachmentEvent
        )
    }

    private struct FailingMailAction: InboxMailActionHandling {
        func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
            throw PlainpostError.permissionDenied("IMAP refused")
        }
    }

    func testConnectRoutesActionFailuresToTheHost() async {
        let session = MailSession.make(inboxMailActions: InboxMailActionViewModel(handler: FailingMailAction()))
        var failures: [String] = []
        session.connectLifecycle(hooks(failures: { failures.append($0) }), locale: Locale(identifier: "en_US"))

        let succeeded = await session.actions.performReturningOutcome(.archive, messageID: "m1")

        XCTAssertFalse(succeeded)
        XCTAssertEqual(failures, ["IMAP refused"])
    }

    func testSearchHandsItsQueryToAskMailAndPresentsIt() {
        let session = MailSession.make()
        var presented: [String] = []
        session.connectLifecycle(hooks(askMail: { presented.append($0) }), locale: .current)
        session.agentChat.draft = "an earlier question"

        session.search.askMail("invoices from May")

        XCTAssertEqual(session.agentChat.draft, "invoices from May")
        XCTAssertEqual(session.askMail.input, "", "the old Ask Mail no longer takes search queries")
        XCTAssertEqual(presented, ["invoices from May"])
    }

    func testActivityTakesTheHostLocaleAndApprovalHook() {
        let session = MailSession.make()
        var approvalsLoaded = 0
        session.connectLifecycle(hooks(approvals: { approvalsLoaded += 1 }), locale: Locale(identifier: "de_CH"))

        session.activity.didRefreshApprovals()

        XCTAssertEqual(session.activity.locale.identifier, "de_CH")
        XCTAssertEqual(approvalsLoaded, 1)
    }

    func testOnAppearSmartInboxRefreshAsksTheHostFirst() async {
        var runs = 0
        let session = MailSession.make(
            refreshSmartInbox: { _, _, _ in runs += 1; return "Up to date" },
            aiGenerationAvailable: { true }
        )
        session.connectLifecycle(hooks(allowsRefresh: { false }), locale: .current)
        await session.activity.refreshSmartInbox()
        XCTAssertEqual(runs, 0, "a design preview or pending setup skips the refresh")

        session.connectLifecycle(hooks(allowsRefresh: { true }), locale: .current)
        await session.activity.refreshSmartInbox()
        XCTAssertEqual(runs, 1)
    }

    /// Ledger Task 6: the iPhone shell skips the on-appear Smart Inbox run while first-run setup
    /// shows, with the same hook it builds from `isAccountSetupPending`. Calls
    /// `MailSession.allowsSmartInboxRefreshOnAppear` directly (task-3-review Minor 7, Ruling 8)
    /// rather than restating its `!isAccountSetupPending` logic inline, so a regression in that
    /// shared predicate — the one `MobileMailShell`'s hook actually calls — fails this test too.
    func testSmartInboxRefreshWaitsForAPendingAccountSetup() async {
        var runs = 0
        let session = MailSession.make(
            viewModel: .loading(requiresAccountSetup: true),
            refreshSmartInbox: { _, _, _ in runs += 1; return "Up to date" },
            aiGenerationAvailable: { true }
        )
        XCTAssertTrue(session.isAccountSetupPending)
        session.connectLifecycle(
            hooks(allowsRefresh: { [weak session] in
                MailSession.allowsSmartInboxRefreshOnAppear(isAccountSetupPending: session?.isAccountSetupPending ?? true)
            }),
            locale: .current
        )
        await session.activity.refreshSmartInbox()
        XCTAssertEqual(runs, 0, "no Smart Inbox run while setup is pending")

        XCTAssertFalse(MailSession.make().isAccountSetupPending, "an account is set up")
    }

    func testOnAppearSmartInboxRefreshNeedsAI() async {
        var runs = 0
        let session = MailSession.make(
            refreshSmartInbox: { _, _, _ in runs += 1; return "Up to date" },
            aiGenerationAvailable: { false }
        )
        session.connectLifecycle(hooks(), locale: .current)
        await session.activity.refreshSmartInbox()
        XCTAssertEqual(runs, 0)
    }

    #if os(macOS)
    /// These tests mount the real shared modifier, so omitted event wiring fails at its
    /// host boundary rather than passing by calling a controller callback directly.
    private func host(_ session: MailSession, hooks: MailSessionLifecycleHooks) -> NSHostingView<AnyView> {
        let host = NSHostingView(rootView: AnyView(
            Color.clear.modifier(MailSessionLifecycle(session: session, hooks: hooks))
                .frame(width: 120, height: 80)
        ))
        host.frame = NSRect(x: 0, y: 0, width: 120, height: 80)
        host.layoutSubtreeIfNeeded()
        return host
    }
    #endif

    #if os(macOS)
    private func detach(_ host: NSHostingView<AnyView>) {
        host.rootView = AnyView(Color.clear)
        host.layoutSubtreeIfNeeded()
    }
    #endif

    #if os(macOS)
    func testHostedLifecycleConfiguresAllAIConsumersOnAttachAndProviderChange() async {
        let providers = AIProviderSettingsViewModel(statuses: [
            AIProviderStatusService.foundation(availability: .available),
            AIProviderStatusSnapshot(providerID: "ollama", displayName: "Ollama", state: .ready,
                                     chatModelID: "chat", embeddingModelID: "embed", localOnly: true, detail: "Ready")
        ], selectedProviderID: "foundation")
        let attached = MailRefreshTestCounter()
        let changed = MailRefreshTestCounter()
        var assistant: [String] = []
        var ask: [(model: AskMailViewModel, id: String)] = []
        var translation: [String] = []
        let session = MailSession.make(
            aiProviderSettings: providers,
            configureAIAssistant: { _, id in assistant.append(id) },
            configureAskMail: { model, id in ask.append((model, id)) },
            configureThreadTranslation: { _, id in
                translation.append(id)
                if id == "ollama" { changed.record() }
            }
        )
        // Both Ask Mails follow the provider: the global one and the ✦ pane's.
        func askConfigurations() -> [String] {
            ask.map { ($0.model === session.askMail ? "global " : $0.model === session.conversationAskMail ? "pane " : "other ") + $0.id }
        }
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        XCTAssertEqual(assistant, ["foundation"])
        XCTAssertEqual(askConfigurations(), ["global foundation", "pane foundation"])
        XCTAssertEqual(translation, ["foundation"])

        providers.selectProvider("ollama")
        await changed.wait(for: 1)
        XCTAssertEqual(assistant, ["foundation", "ollama"])
        XCTAssertEqual(askConfigurations(), ["global foundation", "pane foundation", "global ollama", "pane ollama"])
        XCTAssertEqual(translation, ["foundation", "ollama"])
    }
    #endif

    #if os(macOS)
    /// A provider change makes the assistant forget the ✦ pane's conversation; the real modifier
    /// tells the pane, which prepares it again.
    func testHostedProviderChangePreparesThePanesConversationAgain() async {
        let providers = AIProviderSettingsViewModel(statuses: [
            AIProviderStatusService.foundation(availability: .available),
            AIProviderStatusSnapshot(providerID: "ollama", displayName: "Ollama", state: .ready,
                                     chatModelID: "chat", embeddingModelID: "embed", localOnly: true, detail: "Ready")
        ], selectedProviderID: "foundation")
        let attached = MailRefreshTestCounter()
        let changed = MailRefreshTestCounter()
        let session = MailSession.make(
            aiProviderSettings: providers,
            configureAIAssistant: { model, id in model.configure(assistant: PaneAssistant(), providerID: id) },
            configureThreadTranslation: { _, id in
                if id == "ollama" { changed.record() }
            }
        )
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        session.conversationAI.setConversation(planContext(selected: "m2"))
        XCTAssertTrue(session.conversationAI.summaryIsCurrent)

        providers.selectProvider("ollama")
        await changed.wait(for: 1)
        for _ in 0..<100 where !session.conversationAI.summaryIsCurrent {
            try? await Task.sleep(for: .milliseconds(10))
        }

        XCTAssertEqual(session.conversationAI.localityLabel, "Ollama", "the assistant was configured again")
        XCTAssertTrue(session.conversationAI.summaryIsCurrent, "the pane prepared its conversation again")
    }
    #endif

    #if os(macOS)
    func testHostedAccountChangesCoalesceSearchReadsAndDetachCancelsTheirOwner() async {
        let setup = AccountSetupViewModel.connectedPreview()
        let attached = MailRefreshTestCounter()
        let updated = MailRefreshTestCounter()
        let searchGate = MailRefreshTestBarrier()
        let session = MailSession.make(accountSetup: setup, refreshMailSearchMailboxes: { _ in
            await searchGate.wait()
        })
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        await attached.wait(for: 1)
        let subscription = session.mailSearch.$accounts.dropFirst().sink { _ in updated.record() }
        for (offset, title) in ["Work", "Personal again", "Current account"].enumerated() {
            setup.displayName = title
            await setup.saveAccountSettings()
            view.layoutSubtreeIfNeeded()
            await updated.wait(for: offset + 1)
            // Let the host finish this render transaction before the next account edit.
            await Task.yield()
            if offset == 0 { await searchGate.arrived.wait(for: 1) }
        }
        XCTAssertEqual(session.mailSearch.accounts.first?.displayName, "Current account")
        XCTAssertEqual(searchGate.arrived.count, 1, "account changes merge into the attach-owned search worker")

        detach(view)
        await fulfillment(of: [searchGate.cancelled], timeout: 5)
        searchGate.release()
        await searchGate.departed.wait(for: searchGate.arrived.count)
        subscription.cancel()
        XCTAssertEqual(searchGate.arrived.count, 1, "detach closes admission for the merged account refresh")
    }
    #endif

    #if os(macOS)
    func testHostedMessageOpenReportsReadFailureForTheSelection() async {
        let opened = MailRefreshTestCounter()
        let reported = MailRefreshTestCounter()
        var openedIDs: [String] = []
        let session = MailSession.make(openMessage: { id in
            openedIDs.append(id)
            opened.record()
            throw PlainpostError.permissionDenied("Read refused")
        }, initialSelectedMessageID: "m-read")
        let view = host(session, hooks: hooks(markReadFailed: { _ in reported.record() }))
        defer { detach(view) }

        await opened.wait(for: 1)
        await reported.wait(for: 1)

        XCTAssertEqual(openedIDs, ["m-read"])
        XCTAssertEqual(reported.count, 1)
        XCTAssertEqual(session.mailbox.selectedMessageID, "m-read")
    }
    #endif

    #if os(macOS)
    /// The list's focused row (a split tab's first row at launch or after Tab, J/K) is a
    /// cursor, not an open: nothing is read until the reader shows the conversation, and
    /// opening the row the cursor is already on marks it read.
    func testHostedListFocusNeverMarksReadOnlyOpeningDoes() async {
        let opened = MailRefreshTestCounter()
        var openedIDs: [String] = []
        let session = MailSession.make(openMessage: { id in
            openedIDs.append(id)
            opened.record()
        }, initialDestination: .allInboxes)
        let view = host(session, hooks: hooks())
        defer { detach(view) }
        let context = MailboxListContext.mailbox(destination: .allInboxes)

        session.mailbox.ensureListFocus(orderedIDs: ["m-first", "m-second"])
        XCTAssertEqual(session.mailbox.selectedMessageID, "m-first")
        session.mailbox.selectedMessageID = "m-second"
        for _ in 0..<40 { await Task.yield() }
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(openedIDs, [], "a focused row isn't read")

        session.mailbox.openMessage("m-second", from: context)
        await opened.wait(for: 1)
        XCTAssertEqual(openedIDs, ["m-second"])
    }
    #endif

    /// Marking read and refreshing the mailbox can take seconds on a large store; the reader
    /// shows the opened conversation without waiting for either.
    func testOpenedMessageShowsItsThreadBeforeMarkingItRead() async {
        let gate = MailRefreshTestBarrier()
        var snapshotReads = 0
        let session = MailSession.make(openMessage: { _ in
            await gate.wait()
        }, initialSelectedMessageID: "m-open", viewModelProvider: { _ in
            snapshotReads += 1
            return .preview()
        }, threadProvider: { id in Self.thread(containing: id) })
        let opening = Task { await session.markOpenedMessageRead(reportFailure: { _ in }) }
        await gate.arrived.wait(for: 1)
        XCTAssertEqual(session.inboxSnapshot.model.selectedThread.messages.map(\.id), ["m-open"])
        XCTAssertEqual(snapshotReads, 0, "the thread shows before the mailbox refresh")
        gate.release()
        await opening.value
        XCTAssertEqual(snapshotReads, 1)
    }

    /// Back on the iPhone clears the selection; opening the same message again shows its
    /// conversation in the same turn, not after another read.
    func testReopenedMessageShowsItsLastThreadAtOnce() async {
        let session = MailSession.make(viewModelProvider: { _ in
            InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: Self.thread(containing: nil))
        }, threadProvider: { id in Self.thread(containing: id) })
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        session.openMailboxMessage("m-again", destination: .allInboxes, from: context)
        await session.markOpenedMessageRead(reportFailure: { _ in })
        session.mailbox.returnToList()
        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        XCTAssertTrue(session.inboxSnapshot.model.selectedThread.messages.isEmpty)

        session.openMailboxMessage("m-again", destination: .allInboxes, from: context)
        XCTAssertEqual(session.inboxSnapshot.model.selectedThread.messages.map(\.id), ["m-again"])

        session.inboxSnapshot.forgetRecentThreads()
        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        session.inboxSnapshot.showRecentThread(containing: "m-again")
        XCTAssertTrue(session.inboxSnapshot.model.selectedThread.messages.isEmpty, "an account change forgets it")
    }

    /// A reply that lands in the conversation while it's open shows in the reader, so it's
    /// read: one mark-read for it, none for a refresh that brings nothing new.
    func testMessageArrivingInTheOpenConversationIsMarkedReadOnce() async {
        let opened = MailRefreshTestCounter()
        var openedIDs: [String] = []
        var threadIDs = ["m-1"]
        let session = MailSession.make(openMessage: { id in
            openedIDs.append(id)
            opened.record()
        }, viewModelProvider: { _ in
            InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: Self.thread(ids: threadIDs))
        }, threadProvider: { _ in Self.thread(ids: threadIDs) })
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        session.openMailboxMessage("m-1", destination: .allInboxes, from: context)
        let watching = Task {
            let marked = await session.markOpenedMessageRead(reportFailure: { _ in })
            await session.markArrivalsRead(after: marked, reportFailure: { _ in })
        }
        defer { watching.cancel() }
        await opened.wait(for: 1)

        threadIDs = ["m-1", "m-2"]
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        await opened.wait(for: 2)
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        threadIDs = ["m-1", "m-2", "m-3"]
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        await opened.wait(for: 3)

        XCTAssertEqual(openedIDs, ["m-1", "m-2", "m-3"])
    }

    /// Mail that lands while the iPhone app is in the background isn't seen yet: it's marked
    /// read once the app is back with the conversation still open. Back on the Mac keeps the
    /// selection but shows the list: nothing is read until the reader shows it again.
    func testArrivalWhileOffScreenIsMarkedReadOnReturn() async {
        let opened = MailRefreshTestCounter()
        var openedIDs: [String] = []
        var threadIDs = ["m-1"]
        let session = MailSession.make(openMessage: { id in
            openedIDs.append(id)
            opened.record()
        }, viewModelProvider: { _ in
            InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: Self.thread(ids: threadIDs))
        }, threadProvider: { _ in Self.thread(ids: threadIDs) })
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        session.openMailboxMessage("m-1", destination: .allInboxes, from: context)
        let watching = Task {
            let marked = await session.markOpenedMessageRead(reportFailure: { _ in })
            await session.markArrivalsRead(after: marked, reportFailure: { _ in })
        }
        defer { watching.cancel() }
        await opened.wait(for: 1)

        session.isMailOnScreen = false
        threadIDs = ["m-1", "m-2"]
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        for _ in 0..<20 { await Task.yield() }
        XCTAssertEqual(openedIDs, ["m-1"], "not read while the app is in the background")

        session.isMailOnScreen = true
        await opened.wait(for: 2)
        XCTAssertEqual(openedIDs, ["m-1", "m-2"])

        session.mailbox.returnToList()
        XCTAssertEqual(session.mailbox.selectedMessageID, "m-1")
        threadIDs = ["m-1", "m-2", "m-3"]
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        for _ in 0..<20 { await Task.yield() }
        XCTAssertEqual(openedIDs, ["m-1", "m-2"], "not read while the list shows")

        session.mailbox.openMessage("m-1", from: context)
        await opened.wait(for: 3)
        XCTAssertEqual(openedIDs, ["m-1", "m-2", "m-3"])
    }

    private static func thread(ids: [String]) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Thread", participants: [], summaryStatus: "Not summarized",
            actionItems: [], availableActions: [],
            messages: ids.map { ThreadMessageModel(id: $0, sender: "a@example.com", dateLabel: "Now", body: .plainText("Hi")) }
        )
    }

    private static func thread(containing messageID: String?) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Thread", participants: [], summaryStatus: "Not summarized",
            actionItems: [], availableActions: [],
            messages: messageID.map { id in
                [ThreadMessageModel(id: id, sender: "a@example.com", dateLabel: "Now", body: .plainText("Hi"))]
            } ?? []
        )
    }

    func testSupersededMessageOpenCannotReportFailureOrRefreshTheNewSelection() async {
        let gate = MailRefreshTestBarrier()
        var failures = 0
        var snapshotReads = 0
        let session = MailSession.make(openMessage: { _ in
            await gate.wait()
            throw PlainpostError.permissionDenied("Old message refused")
        }, initialSelectedMessageID: "old", viewModelProvider: { _ in
            snapshotReads += 1
            return .preview()
        })
        let opening = Task { await session.markOpenedMessageRead(reportFailure: { _ in failures += 1 }) }
        await gate.arrived.wait(for: 1)
        session.mailbox.openMessage("new", from: .mailbox(destination: .allInboxes))
        gate.release()
        await opening.value
        XCTAssertEqual(failures, 0, "an old message's error cannot be presented on the new selection")
        XCTAssertEqual(snapshotReads, 0, "an old completion cannot start a refresh for the new selection")
    }

    func testDetachedMessageOpenJoinsWithoutPresentingItsLateFailure() async {
        let gate = MailRefreshTestBarrier()
        var failures = 0
        let session = MailSession.make(openMessage: { _ in
            await gate.wait()
            throw PlainpostError.permissionDenied("Detached read refused")
        }, initialSelectedMessageID: "old")
        let opening = Task { await session.markOpenedMessageRead(reportFailure: { _ in failures += 1 }) }
        await gate.arrived.wait(for: 1)
        opening.cancel()
        await fulfillment(of: [gate.cancelled], timeout: 5)
        gate.release()
        await opening.value
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(session.inboxSnapshot.completedRefreshes, 0)
    }

    func testAccountRevisionFencesOldReadFailureButCurrentFailureStillReports() async {
        let gate = MailRefreshTestBarrier()
        let accountChanged = MailRefreshTestCounter()
        var failures = 0
        var snapshotReads = 0
        let session = MailSession.make(openMessage: { _ in
            await gate.wait()
            throw PlainpostError.permissionDenied("Read refused")
        }, initialSelectedMessageID: "same-local-id", viewModelProvider: { _ in
            snapshotReads += 1
            return .preview()
        })
        let opening = Task { await session.markOpenedMessageRead(reportFailure: { _ in failures += 1 }) }
        await gate.arrived.wait(for: 1)
        let subscription = session.storeChangeMonitor.$accountRevision.dropFirst().sink { _ in accountChanged.record() }
        NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "accounts"])
        await accountChanged.wait(for: 1)
        gate.release()
        await opening.value
        subscription.cancel()
        XCTAssertEqual(failures, 0)
        XCTAssertEqual(snapshotReads, 0)

        await session.markOpenedMessageRead(reportFailure: { _ in failures += 1 })
        XCTAssertEqual(failures, 1, "the active source's error remains visible")
        XCTAssertEqual(snapshotReads, 1)
    }

    #if os(macOS)
    /// An account change during the open fences the open's own refresh. The list still
    /// shows the conversation read: the mark-read's store change brings its own refresh.
    func testAccountChangeDuringTheOpenStillShowsTheRowRead() async throws {
        let gate = MailRefreshTestBarrier()
        let attached = MailRefreshTestCounter()
        let accountChanged = MailRefreshTestCounter()
        let id = "same-local-id"
        var seen = false
        let session = MailSession.make(openMessage: { _ in
            await gate.wait()
            seen = true
            NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "mailbox"])
        }, viewModelProvider: { _ in
            let preview = InboxViewModel.preview()
            return InboxViewModel(chrome: preview.chrome, sidebarItems: preview.sidebarItems,
                classicRows: MessageRowModel.threadedRows(from: [MessageSummary(
                    id: MessageID(id), threadID: ThreadID("t"), from: EmailAddress("a@example.com"), subject: "S",
                    preview: "P", smartCategory: .personal, isSeen: seen, sentAt: Date(timeIntervalSince1970: 1)
                )]),
                selectedThread: Self.thread(containing: id), aiIndexStatus: preview.aiIndexStatus)
        }, threadProvider: { id in Self.thread(containing: id) })
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        session.openMailboxMessage(id, destination: .allInboxes, from: .mailbox(destination: .allInboxes))
        await gate.arrived.wait(for: 1)
        let subscription = session.storeChangeMonitor.$accountRevision.dropFirst().sink { _ in accountChanged.record() }
        defer { subscription.cancel() }
        NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "accounts"])
        await accountChanged.wait(for: 1)
        gate.release()
        let isRead = await publicationWait {
            session.inboxSnapshot.model.classicRows.first { $0.id == id }?.isUnread == false
        }
        XCTAssertTrue(isRead)
    }
    #endif

    #if os(macOS)
    /// An account change while the conversation loads fences what was loaded, not the open:
    /// the follow-up refresh shows it, and it's still marked read.
    func testAccountChangeWhileTheConversationLoadsStillMarksItRead() async {
        let gate = MailRefreshTestBarrier()
        let attached = MailRefreshTestCounter()
        let accountChanged = MailRefreshTestCounter()
        let refreshed = MailRefreshTestCounter()
        var openedIDs: [String] = []
        let session = MailSession.make(openMessage: { openedIDs.append($0) }, viewModelProvider: { id in
            InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: Self.thread(containing: id))
        }, threadProvider: { id in
            if gate.arrived.count == 0 { await gate.wait() }
            return Self.thread(containing: id)
        })
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        session.openMailboxMessage("m-1", destination: .allInboxes, from: .mailbox(destination: .allInboxes))
        await gate.arrived.wait(for: 1)
        let subscriptions = [
            session.storeChangeMonitor.$accountRevision.dropFirst().sink { _ in accountChanged.record() },
            session.inboxSnapshot.$model.dropFirst().sink { model in
                if model.selectedThread.messages.contains(where: { $0.id == "m-1" }) { refreshed.record() }
            },
        ]
        defer { subscriptions.forEach { $0.cancel() } }
        NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "accounts"])
        await accountChanged.wait(for: 1)
        await refreshed.wait(for: 1)
        gate.release()
        let marked = await publicationWait { openedIDs == ["m-1"] }
        XCTAssertTrue(marked, "opened: \(openedIDs)")
    }
    #endif

    /// An account change ends nothing while the same conversation stays open: a reply that
    /// lands after it is read like any other.
    func testArrivalAfterAnAccountChangeIsStillMarkedRead() async {
        let opened = MailRefreshTestCounter()
        let accountChanged = MailRefreshTestCounter()
        var openedIDs: [String] = []
        var threadIDs = ["m-1"]
        let session = MailSession.make(openMessage: { id in
            openedIDs.append(id)
            opened.record()
        }, viewModelProvider: { _ in
            InboxViewModel.preview().withMailboxLoadFailure(nil, selectedThread: Self.thread(ids: threadIDs))
        }, threadProvider: { _ in Self.thread(ids: threadIDs) })
        session.openMailboxMessage("m-1", destination: .allInboxes, from: .mailbox(destination: .allInboxes))
        let watching = Task {
            let marked = await session.markOpenedMessageRead(reportFailure: { _ in })
            await session.markArrivalsRead(after: marked, reportFailure: { _ in })
        }
        defer { watching.cancel() }
        await opened.wait(for: 1)
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        let subscription = session.storeChangeMonitor.$accountRevision.dropFirst().sink { _ in accountChanged.record() }
        defer { subscription.cancel() }
        NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "accounts"])
        await accountChanged.wait(for: 1)
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")

        threadIDs = ["m-1", "m-2"]
        await session.inboxSnapshot.refresh(selectedMessageID: "m-1")
        let marked = await publicationWait { openedIDs == ["m-1", "m-2"] }
        XCTAssertTrue(marked, "opened: \(openedIDs)")
    }

    func testSelectionChangeDuringOpenedMessageRefreshRejectsTheOldSnapshot() async {
        let gate = MailRefreshTestBarrier()
        let session = MailSession.make(initialSelectedMessageID: "old", viewModelProvider: { _ in
            await gate.wait()
            return .preview()
        })
        let opening = Task { await session.markOpenedMessageRead(reportFailure: { _ in }) }
        await gate.arrived.wait(for: 1)
        session.mailbox.openMessage("new", from: .mailbox(destination: .allInboxes))
        gate.release()
        await opening.value
        XCTAssertEqual(session.inboxSnapshot.completedRefreshes, 0, "the stale read cannot publish over a new selection")
    }

    #if os(macOS)
    func testHostedAccountRevisionReattachesAskMailWithCurrentMutationAuthority() async {
        let session = MailSession.make(allowsMailboxMutations: { false })
        let attached = MailRefreshTestCounter()
        let reattached = MailRefreshTestCounter()
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        // An old sheet's host is deliberately permissive; a source revision must replace it.
        session.askMail.setHost(.preview)
        let subscription = session.askMail.$host.dropFirst().sink { _ in reattached.record() }
        defer { subscription.cancel() }
        NotificationCenter.default.post(name: MailStoreChangeSignal.notificationName, object: nil,
                                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "accounts"])
        await reattached.wait(for: 1)

        XCTAssertFalse(session.askMail.host.allowsMutations())
        let result = await session.askMail.host.mailAction(.archive, [MessageID("m1")])
        XCTAssertEqual(result, 0, "reattaching must preserve the current account's read-only authority")
        XCTAssertNil(session.actions.ledger.toast)
    }
    #endif

    #if os(macOS)
    func testHostedOnboardingForwardsCompletedAccountAndUpdatesSearch() async throws {
        let setup = AccountSetupViewModel.preview()
        let attached = MailRefreshTestCounter()
        let connected = MailRefreshTestCounter()
        let accountsUpdated = MailRefreshTestCounter()
        var connections: [AccountID] = []
        let session = MailSession.make(accountSetup: setup, onAccountSetupConnected: {
            connections.append($0)
            connected.record()
        })
        let view = host(session, hooks: hooks(approvals: { attached.record() }))
        defer { detach(view) }
        await attached.wait(for: 1)
        let subscription = session.mailSearch.$accounts.dropFirst().sink { accounts in
            if accounts.map(\.id) == [AccountID("acc_preview")] { accountsUpdated.record() }
        }
        defer { subscription.cancel() }

        try await setup.submit()
        await connected.wait(for: 1)
        await accountsUpdated.wait(for: 1)
        XCTAssertEqual(connections, [AccountID("acc_preview")])
        XCTAssertEqual(session.mailSearch.accounts.map(\.id), [AccountID("acc_preview")])

        setup.selectAccount(id: AccountID("acc_preview"))
        view.layoutSubtreeIfNeeded()
        XCTAssertEqual(connections.count, 1, "editing or selecting an account does not repeat onboarding")
    }
    #endif

    #if os(macOS)
    func testAttachmentCompletionAfterAccountSwitchCannotReachTheNewHost() async throws {
        let oldState = PlainpostAttachmentState(accountID: "old")
        let oldToken = oldState.begin(attachmentID: "attachment")
        let oldSession = MailSession.make(attachmentState: oldState)
        let oldAttached = MailRefreshTestCounter()
        var oldEvents: [PlainpostAttachmentEvent] = []
        let oldView = host(oldSession, hooks: hooks(approvals: { oldAttached.record() },
                                                  attachmentEvent: { oldEvents.append($0) }))
        await oldAttached.wait(for: 1)
        detach(oldView)
        // Runtime shutdown clears admitted attachment tokens before the new runtime appears.
        oldState.clear()

        let newState = PlainpostAttachmentState(accountID: "new")
        let newSession = MailSession.make(attachmentState: newState)
        let newAttached = MailRefreshTestCounter()
        let presented = MailRefreshTestCounter()
        var newEvents: [PlainpostAttachmentEvent] = []
        let newView = host(newSession, hooks: hooks(approvals: { newAttached.record() }, attachmentEvent: {
            newEvents.append($0)
            presented.record()
        }))
        defer { detach(newView); newState.clear() }
        await newAttached.wait(for: 1)

        let staleDirectory = FileManager.default.temporaryDirectory.appendingPathComponent("lifecycle-stale-\(UUID())")
        try FileManager.default.createDirectory(at: staleDirectory, withIntermediateDirectories: true)
        let staleURL = staleDirectory.appendingPathComponent("stale.txt")
        try Data("old account".utf8).write(to: staleURL)
        let stale = PlainpostAttachmentEvent(accountID: "old", attachmentID: "attachment", operationToken: oldToken,
                                            outcome: .saved(.init(url: staleURL, filename: "stale.txt")))
        oldState.publish(stale)
        XCTAssertNil(oldState.event)
        XCTAssertFalse(FileManager.default.fileExists(atPath: staleDirectory.path))

        let currentToken = newState.begin(attachmentID: "attachment")
        newState.publish(stale)
        let current = PlainpostAttachmentEvent(accountID: "new", attachmentID: "attachment", operationToken: currentToken,
                                              outcome: .failed(.init(title: "Couldn't open attachment", message: "Current account download refused")))
        newState.publish(current)
        await presented.wait(for: 1)
        XCTAssertEqual(newEvents, [current], "only this runtime's current operation reaches presentation")
        XCTAssertEqual(oldEvents, [])
    }
    #endif

    func testConnectedLifecycleReleasesSessionAndHostHooksAfterDetachJoins() async {
        final class HostState { var approvals = 0 }
        weak var releasedSession: MailSession?
        weak var releasedHost: HostState?
        let gate = MailRefreshTestBarrier()
        do {
            let hostState = HostState()
            let session = MailSession.make(viewModelProvider: { _ in
                await gate.wait()
                return .preview()
            })
            releasedSession = session
            releasedHost = hostState
            session.connectLifecycle(hooks(approvals: { hostState.approvals += 1 }), locale: .current)
            session.attachAskMailHost()
            let attachment = Task { await session.activity.attach() }
            await gate.arrived.wait(for: 1)
            attachment.cancel()
            await fulfillment(of: [gate.cancelled], timeout: 5)
            gate.release()
            await attachment.value
            XCTAssertEqual(hostState.approvals, 0, "a detached bootstrap cannot present approvals")
        }
        XCTAssertNil(releasedSession)
        XCTAssertNil(releasedHost, "session callbacks must release their host's presentation state")
    }

    // MARK: Background commit

    @MainActor
    func testADraftSaveRunsUnderABackgroundAssertion() async {
        let recorder = AssertionRecorder()
        var saved = false
        await recorder.commit.perform(MailSessionBackgroundCommit.draftSaveTaskName) { saved = true }.value
        XCTAssertTrue(saved)
        XCTAssertEqual(recorder.begun, [MailSessionBackgroundCommit.draftSaveTaskName])
        XCTAssertEqual(recorder.ended, [42], "the assertion ends once the save is done")
    }

    /// Records the background-task hooks `MailSessionBackgroundCommit` calls.
    @MainActor
    private final class AssertionRecorder {
        var begun: [String] = []
        var ended: [Int] = []
        var expiry: (@MainActor @Sendable () -> Void)?

        var commit: MailSessionBackgroundCommit {
            MailSessionBackgroundCommit(
                begin: { name, expiry in
                    self.begun.append(name)
                    self.expiry = expiry
                    return 42
                },
                end: { self.ended.append($0) }
            )
        }
    }

    /// Holds the backend's answer until `open()`, so a test can act while a commit is in flight.
    @MainActor
    private final class BackendGate {
        var performed: [String] = []
        private var waiting: CheckedContinuation<Void, Never>?
        private var isOpen = false

        func perform(_ messageID: String) async -> InboxMailActionOutcome {
            performed.append(messageID)
            if !isOpen { await withCheckedContinuation { waiting = $0 } }
            return .succeeded(.init(messageID: MessageID(messageID), action: .archive))
        }

        func open() {
            isOpen = true
            waiting?.resume()
            waiting = nil
        }
    }

    /// A removal inside a long undo window is in the core at once (client-runtime A5): there is nothing for the
    /// background to commit, so it takes no assertion for mail, and nothing is lost if the app is suspended.
    func testARemovalInsideItsWindowReachesTheCoreWithoutABackgroundCommit() async {
        let backend = BackendGate()
        backend.open()
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let core = FakeMailIntentCore()
        let actions = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .seconds(600),
            performIntent: { action, id, _, intent in
                guard case .succeeded(let result) = await backend.perform(id) else { return .failed(message: "no") }
                return .succeeded(core.record(action, id, intent, result: result))
            },
            intents: core, reproject: {}, reportFailure: { _ in }
        )
        actions.perform(.archive, messageID: "m1")
        await actions.waitForStartedActions()
        XCTAssertEqual(backend.performed, ["m1"], "in the core at once, window or not")
        XCTAssertEqual(core.changes.first?.intent.undoWindow, .seconds(600), "it leaves once the window is over")
        XCTAssertNotNil(actions.ledger.toast, "still undoable")
    }
}
