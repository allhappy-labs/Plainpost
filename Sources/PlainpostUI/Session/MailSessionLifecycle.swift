import Combine
import Foundation
import os
import PlainpostCore
import PlainpostOperations
import SwiftUI
#if os(iOS)
import UIKit
#endif

/// What a mail root decides for itself when it hosts a `MailSession`: where failures and
/// Ask Mail show, and the few choices only it can make. Every choice is required at
/// assembly, including an explicit no-op when a platform has no approval selection.
struct MailSessionLifecycleHooks {
    /// Shows a mailbox action's failure.
    var reportFailure: @MainActor (String) -> Void
    /// Shows Ask Mail after search has handed it a question.
    var presentAskMail: @MainActor (String) -> Void
    /// Runs in the bootstrap once the approval queue has loaded.
    var didRefreshApprovals: @MainActor () -> Void
    /// The root's own reasons to skip the on-appear Smart Inbox refresh (a design preview, a
    /// pending account setup). The session adds the rerun and AI-availability checks.
    var allowsSmartInboxRefreshOnAppear: @MainActor () -> Bool
    /// Marking the opened message read failed: what the person reads (`MailSessionLog.readFailureMessage`).
    var markReadFailed: @MainActor (String) -> Void
    /// An attachment finished saving, or failed to.
    var attachmentEvent: @MainActor (PlainpostAttachmentEvent) -> Void
}

extension MailSession {
    /// First-run setup is showing: the local account isn't set up yet, and setup hasn't just
    /// connected one. The iPhone's onboarding cover is over the mail meanwhile, and its shell skips the
    /// on-appear Smart Inbox refresh (macOS gates the same refresh on its own setup state).
    var isAccountSetupPending: Bool {
        guard inboxSnapshot.model.needsFirstAccount else { return false }
        if case .connected = accountSetup.status { return false }
        return true
    }

    /// Whether an on-appear Smart Inbox run should fire for a host gated on account-setup
    /// status: not while first-run setup shows, since there's no mail to triage yet. Shared by
    /// `MobileMailShell`'s `allowsSmartInboxRefreshOnAppear` hook and its tests, so the
    /// predicate can't drift between what the hook does and what a test asserts it does.
    static func allowsSmartInboxRefreshOnAppear(isAccountSetupPending: Bool) -> Bool {
        !isAccountSetupPending
    }

    /// Points the session's settable hooks at a root's `hooks`. `MailSessionLifecycle` calls
    /// this once, before `activity.attach()`.
    func connectLifecycle(_ hooks: MailSessionLifecycleHooks, locale: Locale) {
        actions.reportFailure = hooks.reportFailure
        search.askMail = { [weak agentChat] query in
            agentChat?.newChat()
            agentChat?.draft = query
            hooks.presentAskMail(query)
        }
        activity.locale = locale
        activity.didRefreshApprovals = hooks.didRefreshApprovals
        activity.refreshSmartInbox = { [weak self] in
            guard let self,
                  hooks.allowsSmartInboxRefreshOnAppear(),
                  !maintenance.isRerunActive,
                  aiGenerationAvailable() else { return }
            await refreshSmartInbox(
                using: aiProviderSettings.selectedProviderID,
                mode: .incremental,
                locale: locale
            )
        }
    }

    /// The admitted read mutation may finish after navigation or detach. Only its presentation
    /// and snapshot publication are fenced; durable operation ownership stays in the runtime.
    /// Returns the conversation's messages as shown when it was marked read.
    @discardableResult
    func markOpenedMessageRead(reportFailure: @MainActor (String) -> Void) async -> Set<String> {
        // Only an open conversation is read: a list's focused row is a cursor.
        guard mailbox.openedMessageID != nil else { return [] }
        // A conversation shown moments ago shows again at once, before anything is read.
        if let messageID = mailbox.selectedMessageID {
            inboxSnapshot.showRecentThread(containing: messageID)
        }
        // Commit the list selection before rebuilding reader state, so row feedback stays
        // immediate even for a large HTML thread.
        await Task.yield()
        guard !Task.isCancelled else { return [] }
        let messageID = mailbox.selectedMessageID
        let accountRevision = storeChangeMonitor.accountRevision
        let isCurrent = {
            !Task.isCancelled && self.mailbox.openedMessageID == messageID
                && self.storeChangeMonitor.accountRevision == accountRevision
        }
        // The conversation alone first: marking it read and refreshing the mailbox can take
        // far longer, and the reader shouldn't wait for either.
        if let messageID {
            await inboxSnapshot.loadThread(messageID: messageID, canPublish: isCurrent)
            // Every sync pass changes the accounts. That fences what was loaded, not the open:
            // start over under the new accounts, or the conversation would stay unread.
            if !Task.isCancelled, mailbox.openedMessageID == messageID,
               storeChangeMonitor.accountRevision != accountRevision {
                return await markOpenedMessageRead(reportFailure: reportFailure)
            }
            guard isCurrent() else { return [] }
        }
        let marked = Set(inboxSnapshot.model.selectedThread.messages.map(\.id))
        do {
            try await humanMessageOpenCoordinator.openIfPresent(messageID)
        } catch is CancellationError {
            return marked
        } catch {
            MailSessionLog.markReadFailed(error, step: "open")
            guard isCurrent() else { return marked }
            reportFailure(MailSessionLog.readFailureMessage(for: error))
        }
        guard isCurrent() else { return marked }
        await inboxSnapshot.refresh(selectedMessageID: messageID, canPublish: isCurrent)
        return marked
    }

    /// Mail that lands in the conversation while it stays open shows in the reader at once,
    /// so it's read too. One mark-read per arrival, however many messages it brought (the
    /// open marks the whole conversation); a refresh that brings nothing new sends none.
    /// Only while the reader shows it and the app is on screen. `marked` is what the open
    /// marked read. Runs until the selection changes.
    func markArrivalsRead(after marked: Set<String>, reportFailure: @MainActor (String) -> Void) async {
        guard let messageID = mailbox.openedMessageID else { return }
        var accountRevision = storeChangeMonitor.accountRevision
        let isOpen = { !Task.isCancelled && self.mailbox.selectedMessageID == messageID }
        let isCurrent = { isOpen() && self.storeChangeMonitor.accountRevision == accountRevision }
        // An open that never showed the conversation on its own marked what shows now.
        var shown = marked.contains(messageID) ? marked : Set(inboxSnapshot.model.selectedThread.messages.map(\.id))
        // Back on the Mac shows the list but keeps the selection: what lands meanwhile is
        // read when the reader shows it again.
        let isShown = {
            guard self.isMailOnScreen, case .reader = self.mailbox.mailboxNavigation.route else { return false }
            return true
        }
        // Sendable: `values` asks for the next change off the main actor, and a publisher
        // answers that with its current value at once, on the asking thread.
        let changes = inboxSnapshot.$model.map { @Sendable _ in () }
            .merge(with: $isMailOnScreen.map { @Sendable _ in () }, mailbox.$mailboxNavigation.map { @Sendable _ in () })
            .values
        for await _ in changes {
            // An account change fences the step on its way, not this watch.
            accountRevision = storeChangeMonitor.accountRevision
            // The current thread, not the one this change carried: one that landed while the
            // last mark-read was on its way has no change of its own still waiting.
            while isCurrent(), isShown() {
                let thread = inboxSnapshot.model.selectedThread
                guard thread.messages.contains(where: { $0.id == messageID }),
                      let newest = thread.messages.last(where: { !shown.contains($0.id) }) else { break }
                shown.formUnion(thread.messages.map(\.id))
                do {
                    try await humanMessageOpenCoordinator.openIfPresent(newest.id)
                } catch is CancellationError {
                    return
                } catch {
                    MailSessionLog.markReadFailed(error, step: "arrival")
                    guard isCurrent() else { break }
                    reportFailure(MailSessionLog.readFailureMessage(for: error))
                }
                guard isCurrent() else { break }
                await inboxSnapshot.refresh(selectedMessageID: messageID, canPublish: isCurrent)
            }
            guard isOpen() else { return }
        }
    }
}

/// The host wiring every mail root needs around its `MailSession`: AI provider changes,
/// mark-read on open, attachment events, account changes, Ask Mail re-attachment, the
/// composer's unsaved state and the activity coordinator's lifetime. The macOS root and the
/// iPhone shell both apply it, so neither hand-copies the other's wiring.
struct MailSessionLifecycle: ViewModifier {
    private let session: MailSession
    private let hooks: MailSessionLifecycleHooks
    @ObservedObject private var mailbox: MailboxController
    @ObservedObject private var accountSetup: AccountSetupViewModel
    @ObservedObject private var attachmentState: PlainpostAttachmentState
    @ObservedObject private var storeChangeMonitor: MailStoreChangeMonitor
    @ObservedObject private var compose: ComposeCoordinator
    @Environment(\.locale) private var locale
    #if os(iOS)
    @Environment(\.scenePhase) private var scenePhase
    #endif

    init(session: MailSession, hooks: MailSessionLifecycleHooks) {
        self.session = session
        self.hooks = hooks
        _mailbox = ObservedObject(wrappedValue: session.mailbox)
        _accountSetup = ObservedObject(wrappedValue: session.accountSetup)
        _attachmentState = ObservedObject(wrappedValue: session.attachmentState)
        _storeChangeMonitor = ObservedObject(wrappedValue: session.storeChangeMonitor)
        _compose = ObservedObject(wrappedValue: session.compose)
    }

    func body(content: Content) -> some View {
        content
            .modifier(RootAITranslationConfigurationModifier(
                aiAssistant: session.aiAssistant,
                askMail: session.askMail,
                conversationAskMail: session.conversationAskMail,
                aiProviderSettings: session.aiProviderSettings,
                translationSettings: session.translationSettings,
                threadTranslation: session.threadTranslation,
                conversationAI: session.conversationAI,
                configureAIAssistant: session.configureAIAssistant,
                configureAskMail: session.configureAskMail,
                configureThreadTranslation: session.configureThreadTranslation
            ))
            .modifier(ComposerActivityReporter(
                composer: session.composer,
                isPresented: compose.isPresented,
                activity: session.composerActivity
            ))
            .onChange(of: attachmentState.event) { _, event in
                guard let event else { return }
                hooks.attachmentEvent(event)
            }
            .onChange(of: accountSetup.completedAddEvent) { _, event in
                guard let event else { return }
                session.onAccountSetupConnected(event.accountID)
            }
            .onChange(of: accountSetup.accounts) { old, new in
                // A removed account takes the Ask Mail chats with it.
                if MailSession.removesAnAccount(from: old, to: new) { session.forgetAskMailChats() }
                session.accountsChanged()
                session.mailSearch.updateAccounts(MailSession.mailSearchAccounts(accountSetup))
                session.activity.requestSearchMailboxRefresh()
            }
            .onChange(of: storeChangeMonitor.accountRevision) { _, _ in
                // Account sources changed: a remembered conversation may no longer be readable.
                session.inboxSnapshot.forgetRecentThreads()
                // Account sources changed: Ask Mail's gate and actions follow them.
                session.attachAskMailHost()
            }
            .onChange(of: locale) { _, locale in
                session.activity.locale = locale
            }
            // Opening a conversation reads it; the list's focused row is only a cursor.
            .task(id: mailbox.openedMessageID) {
                let marked = await session.markOpenedMessageRead(reportFailure: hooks.markReadFailed)
                await session.markArrivalsRead(after: marked, reportFailure: hooks.markReadFailed)
            }
            .task {
                session.connectLifecycle(hooks, locale: locale)
                // Bootstraps the mailbox, then keeps it current (and polls the Sync Node
                // status every 5 s) until SwiftUI cancels this with the view.
                await session.activity.attach()
            }
            #if DEBUG
            // `PLAINPOST_PERF_INTERACTIONS=1`: the §7.1 interaction budgets' driver, in both apps.
            .task { await InteractionBudgetProbe.runIfRequested(session) }
            #endif
            #if os(iOS)
            .onChange(of: scenePhase, initial: true) { _, phase in
                session.isMailOnScreen = phase == .active
            }
            .onChange(of: scenePhase) { _, phase in
                if phase == .active { session.splits.republishNotificationFilter() }
            }
            #endif
    }

}

@MainActor
struct RootAITranslationConfigurationModifier: ViewModifier {
    @ObservedObject var aiAssistant: ThreadAIAssistantViewModel
    @ObservedObject var askMail: AskMailViewModel
    @ObservedObject var conversationAskMail: AskMailViewModel
    @ObservedObject var aiProviderSettings: AIProviderSettingsViewModel
    @ObservedObject var translationSettings: TranslationLanguageSettingsViewModel
    @ObservedObject var threadTranslation: ThreadTranslationViewModel
    /// Told after the assistant is configured, so the ✦ pane prepares its conversation again.
    let conversationAI: ConversationAIPaneModel
    let configureAIAssistant: (ThreadAIAssistantViewModel, String) -> Void
    let configureAskMail: (AskMailViewModel, String) -> Void
    let configureThreadTranslation: (ThreadTranslationViewModel, String) -> Void

    func body(content: Content) -> some View {
        content
            .onChange(of: aiProviderSettings.providerConfigurationKey, initial: true) { _, _ in
                let providerID = aiProviderSettings.selectedProviderID
                PlainpostRootView.applyAIProviderChange(
                    providerID: providerID,
                    aiAssistant: aiAssistant,
                    askMail: askMail,
                    threadTranslation: threadTranslation,
                    configureAIAssistant: configureAIAssistant,
                    configureAskMail: configureAskMail,
                    configureThreadTranslation: configureThreadTranslation
                )
                configureAskMail(conversationAskMail, providerID)
                conversationAI.assistantDidReconfigure()
            }
            .onChange(of: translationSettings.selectedLanguageID) {
                PlainpostRootView.applyTranslationLanguageChange(
                    threadTranslation: threadTranslation
                )
            }
    }
}

/// Reports whether the embedded composer is open with unsaved changes to the
/// runtime that owns this root view.
struct ComposerActivityReporter: ViewModifier {
    var composer: ComposerViewModel
    let isPresented: Bool
    let activity: PlainpostComposerActivity?

    private var hasUnsavedOpenComposer: Bool {
        isPresented && composer.holdsUnfinishedDraft
    }

    func body(content: Content) -> some View {
        content
            .onChange(of: hasUnsavedOpenComposer, initial: true) { _, value in
                activity?.update(hasUnsavedOpenComposer: value)
            }
            .onDisappear {
                activity?.update(hasUnsavedOpenComposer: false)
            }
    }
}

/// Work that must finish when the scene goes to the background (a draft's save), under a background-task assertion.
/// Mail actions need none: the core holds a change from the moment it is made, inside its undo window too
/// (client-runtime A5). `begin` and `end` are the assertion hooks; on iOS, `init()` uses `UIApplication`'s, and tests
/// inject their own.
@MainActor
struct MailSessionBackgroundCommit {

    /// Begins an assertion named `name` and returns its ID. The system calls `expiry` if it
    /// runs out of time first.
    typealias Begin = @MainActor (_ name: String, _ expiry: @escaping @MainActor @Sendable () -> Void) -> Int
    typealias End = @MainActor (_ id: Int) -> Void

    private let begin: Begin
    private let end: End

    init(begin: @escaping Begin, end: @escaping End) {
        self.begin = begin
        self.end = end
    }

    static let draftSaveTaskName = "Plainpost.saveComposeDraft"

    /// Runs `work` under a background-task assertion named `name`, ended when it finishes or
    /// the system's time runs out, whichever comes first.
    @discardableResult
    func perform(_ name: String, _ work: @escaping @MainActor () async -> Void) -> Task<Void, Never> {
        let token = BackgroundTaskToken(end: end)
        token.id = begin(name) { token.finish() }
        return Task { @MainActor in
            await work()
            token.finish()
        }
    }

    /// Ends the assertion once, whichever of commit and expiry comes first.
    @MainActor
    private final class BackgroundTaskToken {
        var id: Int?
        private let end: End

        init(end: @escaping End) { self.end = end }

        func finish() {
            guard let id else { return }
            self.id = nil
            end(id)
        }
    }
}

#if os(iOS)
extension MailSessionBackgroundCommit {
    /// Uses `UIApplication`'s background-task assertion.
    init() {
        self.init(
            begin: { name, expiry in
                UIApplication.shared.beginBackgroundTask(withName: name, expirationHandler: expiry).rawValue
            },
            end: { id in
                let task = UIBackgroundTaskIdentifier(rawValue: id)
                guard task != .invalid else { return }
                UIApplication.shared.endBackgroundTask(task)
            }
        )
    }
}
#endif

/// The session's log of failures it shows only as an alert.
enum MailSessionLog {
    static let logger = Logger(subsystem: "com.plainpost.app", category: "mail-session")

    /// Marking an opened message (or one that arrived in its conversation) read failed. The error's type is public;
    /// its description may name an account or a message, so it stays private (redacted unless private data is on).
    /// What the person reads when marking an opened message read failed, on both apps: the failure's own words (a
    /// refusal the core gave, a known kind's copy: a list out of date reloads first), else a plain line. Never a
    /// promise that opening it again fixes a failure it can't. A read still on its way never gets here: the core's
    /// journal has it (`PlainpostAppRuntime.markOpenedMessageRead`).
    static func readFailureMessage(for error: any Error) -> String {
        let message = MailActionFailure.message(for: error)
        return message == MailActionFailure.genericMessage ? "Plainpost couldn’t mark this message as read." : message
    }

    static func markReadFailed(_ error: any Error, step: String) {
        logger.error(
            "Marking a message read failed (\(step, privacy: .public)): \(String(describing: type(of: error)), privacy: .public) \(String(describing: error), privacy: .private)"
        )
    }
}
