import AppKit
import QuartzCore
import SwiftUI
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostOperations
import PlainpostNodeTransport
import PlainpostServiceIPC
@_spi(DesignPreview) import PlainpostUI

enum MailboxToolbarFixtureScenario: CaseIterable {
    case focusedList
    case board
    case splitBoard

    static let all = allCases

    func renderWidth(for configurationSize: CGSize) -> CGFloat {
        configurationSize.width
    }
}

@main
@MainActor
struct PlainpostDesignSnapshot {
    static let mailboxToolbarFixtureFrameAlignment: Alignment = .leading

    private struct SnapshotConfiguration {
        let name: String
        let size: CGSize
        let colorScheme: ColorScheme
        let contrast: ColorSchemeContrast
        let reduceTransparency: Bool
        let reduceMotion: Bool

        init(
            _ name: String,
            size: CGSize,
            colorScheme: ColorScheme,
            contrast: ColorSchemeContrast = .standard,
            reduceTransparency: Bool = false,
            reduceMotion: Bool = false
        ) {
            self.name = name
            self.size = size
            self.colorScheme = colorScheme
            self.contrast = contrast
            self.reduceTransparency = reduceTransparency
            self.reduceMotion = reduceMotion
        }
    }

    static func main() async throws {
        NSApplication.shared.setActivationPolicy(.accessory)

        let outputDirectory = outputDirectoryURL()
        try FileManager.default.createDirectory(at: outputDirectory, withIntermediateDirectories: true)
        let fixedSmartInboxNow = ISO8601DateFormatter().date(
            from: "2026-07-22T10:00:00Z"
        )!

        // Sync Node and Node-account scenarios (90-9b) need real `await`s
        // (Task-driven state) to settle, so they are built up front rather
        // than inside a scenario closure, which this renderer calls
        // synchronously.
        let syncNodeEntryPage = await syncNodePage(.none)
        let syncNodeConnectedPage = await syncNodePage(designNodeAccountMember)
        var unreachableState = designNodeAccountMember
        unreachableState.sync = .unreachable
        let syncNodeUnreachablePage = await syncNodePage(unreachableState)
        let syncNodeMissingPage = await syncNodePage(designNodeAccountMissing)
        let syncNodeConnectedStatus = try syncNodeStatusViewModel()

        // Calendar design previews are compiled only in debug builds.
        #if DEBUG
        let calendarSnapshots: [(String, () -> AnyView)] = [
            ("calendar-normal", { CalendarDesignPreview.view(scenario: "normal") }),
            ("calendar-overlap", { CalendarDesignPreview.view(scenario: "overlap") }),
            ("calendar-all-day", { CalendarDesignPreview.view(scenario: "all-day") }),
            ("calendar-all-day-details", { CalendarDesignPreview.allDayDetailsView() }),
            ("calendar-invite-details", { CalendarDesignPreview.inviteDetailsView() }),
            ("calendar-reconnect", { CalendarDesignPreview.reconnectView() }),
            ("calendar-narrow", { CalendarDesignPreview.view(scenario: "normal") }),
            ("calendar-invitation-actionable", { ThreadInvitationDesignPreview.view(scenario: "actionable") }),
            ("calendar-invitation-pending", { ThreadInvitationDesignPreview.view(scenario: "pending") }),
            ("calendar-invitation-uncertain", { ThreadInvitationDesignPreview.view(scenario: "uncertain") }),
            ("calendar-invitation-superseded", { ThreadInvitationDesignPreview.view(scenario: "superseded") }),
            ("calendar-invitation-multi", { ThreadInvitationDesignPreview.view(scenario: "multi") }),
        ]
        #else
        let calendarSnapshots: [(String, () -> AnyView)] = []
        #endif

        let snapshots: [(String, () -> AnyView)] = calendarSnapshots + [
            (
                "01-smart-inbox",
                {
                    mailboxSnapshot(
                        fixedSmartInboxNow: fixedSmartInboxNow,
                        initialSelectedMessageID: nil
                    )
                }
            ),
            (
                "01c-smart-inbox-reader",
                {
                    mailboxSnapshot(
                        fixedSmartInboxNow: fixedSmartInboxNow,
                        initialSelectedMessageID: "jessica-intro"
                    )
                }
            ),
            (
                "01d-smart-inbox-selected",
                {
                    mailboxSnapshot(
                        fixedSmartInboxNow: fixedSmartInboxNow,
                        initialSelectedMessageID: nil,
                        initialListSelectedMessageID: "jessica-intro"
                    )
                }
            ),
            (
                "01c-smart-inbox-activity-running",
                {
                    smartInboxActivityPreview(
                        id: "snapshot-smart-inbox-running",
                        state: .running,
                        processed: 2_340,
                        total: 9_256,
                        designNow: fixedSmartInboxNow
                    )
                }
            ),
            (
                "01d-smart-inbox-activity-pausing",
                {
                    smartInboxActivityPreview(
                        id: "snapshot-smart-inbox-pausing",
                        state: .running,
                        processed: 2_340,
                        total: 9_256,
                        pauseRequested: true,
                        designNow: fixedSmartInboxNow
                    )
                }
            ),
            (
                "01e-smart-inbox-activity-paused",
                {
                    smartInboxActivityPreview(
                        id: "snapshot-smart-inbox-paused",
                        state: .paused,
                        processed: 2_340,
                        total: 9_256,
                        pauseReason: "user-requested",
                        designNow: fixedSmartInboxNow
                    )
                }
            ),
            (
                "01f-smart-inbox-activity-large-counts",
                {
                    smartInboxActivityPreview(
                        id: "snapshot-smart-inbox-large-counts",
                        state: .running,
                        processed: 123_456,
                        total: 777_777,
                        designNow: fixedSmartInboxNow
                    )
                }
            ),
            (
                "02-settings-ai",
                { settingsPreview(destination: .section(.ai)) }
            ),
            (
                "03-approval-queue",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .approvalQueue)) }
            ),
            (
                "04-compose-window",
                { AnyView(ComposerWindow(viewModel: .preview(), close: {}, showsEmbeddedChrome: false)) }
            ),
            (
                "05-command-center",
                { AnyView(commandCenterPreview()) }
            ),
            (
                "06-account-setup",
                { AnyView(AccountSetupWorkspace(viewModel: .preview())) }
            ),
            (
                "07-connected-account",
                { settingsPreview(destination: .account(AccountID("acc_preview")), connected: true) }
            ),
            (
                "07b-gmail-reauthorize",
                { settingsPreview(destination: nil, accountSetup: .gmailReauthorizationPreview()) }
            ),
            (
                "08-drafts",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .drafts)) }
            ),
            (
                "09-rules-labels",
                { settingsPreview(destination: .section(.rulesLabels)) }
            ),
            (
                "09a-labels-account",
                { settingsPreview(destination: .section(.rulesLabels), labelsState: .accountScope) }
            ),
            (
                "09aa-labels-empty-add",
                { settingsPreview(destination: .section(.rulesLabels), labelsState: .emptyAdd) }
            ),
            (
                "09b-labels-empty",
                { settingsPreview(destination: .section(.rulesLabels), labelsState: .empty) }
            ),
            (
                "09c-labels-delete-confirmation",
                { labelConfirmationPreview(state: .deleteConfirmation) }
            ),
            (
                "09d-mail-rules-shared-shell",
                { settingsPreview(destination: .section(.rulesLabels)) }
            ),
            (
                "09e-labels-reclassify-confirmation",
                { labelConfirmationPreview(state: .reclassifyConfirmation) }
            ),
            (
                "09f-labels-description-validation",
                { settingsPreview(destination: .section(.rulesLabels), labelsState: .descriptionValidation) }
            ),
            (
                "09g-labels-progress",
                { settingsPreview(destination: .section(.rulesLabels), labelsState: .progress) }
            ),
            (
                "09h-labels-disable-confirmation",
                { labelConfirmationPreview(state: .disableConfirmation) }
            ),
            (
                "09i-message-labels-submenu",
                {
                    AnyView(
                        ZStack {
                            Color(nsColor: .windowBackgroundColor)
                            MessageLabelsSubmenuDesignPreview()
                                .fixedSize()
                        }
                    )
                }
            ),
            (
                "11-settings-general",
                { settingsPreview(destination: .section(.general)) }
            ),
            (
                "13-advanced",
                { settingsPreview(destination: .section(.advanced)) }
            ),
            (
                "14-all-inboxes",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .allInboxes)) }
            ),
            (
                "18-sent",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .sent)) }
            ),
            (
                "19-archive",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .archive)) }
            ),
            (
                "20-trash",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .trash)) }
            ),
            (
                "21-ai-index-status",
                { AnyView(PlainpostRootView(viewModel: .designPreview(), initialDestination: .aiIndexStatus)) }
            ),
            (
                "22-empty-reader",
                { AnyView(PlainpostRootView(viewModel: emptyReaderPreview(), initialDestination: .allInboxes)) }
            ),
            (
                "25-account-sidebar-two-accounts",
                {
                    let home = Account(
                        id: AccountID("design-home"), displayName: "Personal",
                        email: EmailAddress("me@example.com"),
                        imapHost: "imap.example.com", smtpHost: "smtp.example.com"
                    )
                    let work = Account(
                        id: AccountID("design-work"), displayName: "Work",
                        email: EmailAddress("me@work.example"),
                        imapHost: "imap.work.example", smtpHost: "smtp.work.example"
                    )
                    return AnyView(
                        HStack(spacing: 0) {
                            PlainpostSidebar(
                                selection: .constant(.allInboxes),
                                viewModel: .designPreview(),
                                designAccounts: [home, work],
                                designUnread: [home.id: ["INBOX": 12], work.id: ["INBOX": 3, "Archive": 1]]
                            )
                            .frame(width: 320)
                            .background(.regularMaterial)

                            Color(nsColor: .windowBackgroundColor)
                        }
                    )
                }
            ),
            (
                "24-account-sidebar",
                {
                    AnyView(
                        HStack(spacing: 0) {
                            PlainpostSidebar(
                                selection: .constant(.allInboxes),
                                viewModel: .designPreview()
                            )
                            .frame(width: 320)
                            .background(.regularMaterial)

                            Color(nsColor: .windowBackgroundColor)
                        }
                    )
                }
            ),
            (
                "25-thread-conversation",
                {
                    AnyView(
                        PlainpostRootView(
                            viewModel: conversationPreview(),
                            aiAssistant: .designPreview(),
                            initialSelectedMessageID: "conversation-reply"
                        )
                    )
                }
            ),
            (
                "26-compose-expanded-recipients",
                { AnyView(expandedRecipientsComposerPreview()) }
            ),
            (
                "27-search-initial",
                { AnyView(MailSearchWorkspace(viewModel: .designTips(), close: {}, openResult: { _ in }, askMail: {}, forceSearchFocusAppearance: true)) }
            ),
            (
                "28-search-suggestions",
                { AnyView(MailSearchWorkspace(viewModel: .designSuggestions(), close: {}, openResult: { _ in }, askMail: {}, forceSearchFocusAppearance: true)) }
            ),
            (
                "29-search-conversation-results",
                { AnyView(MailSearchWorkspace(viewModel: .designResults(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "30-search-message-results",
                { AnyView(MailSearchWorkspace(viewModel: .designMessageResults(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "31-search-retained-loading",
                { AnyView(MailSearchWorkspace(viewModel: .designRetainedLoading(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "32-search-empty",
                { AnyView(MailSearchWorkspace(viewModel: .designEmpty(), close: {}, openResult: { _ in }, askMail: {}, forceSearchFocusAppearance: true)) }
            ),
            (
                "33-search-invalid",
                { AnyView(MailSearchWorkspace(viewModel: .designInvalid(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "34-search-rebuilding",
                { AnyView(MailSearchWorkspace(viewModel: .designRebuilding(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "35-search-unavailable",
                { AnyView(MailSearchWorkspace(viewModel: .designUnavailable(), close: {}, openResult: { _ in }, forceSearchFocusAppearance: true)) }
            ),
            (
                "32-undo-send-pending",
                {
                    let snapshot = ComposerRestoreSnapshot.preview()
                    let coordinator = UndoSendCoordinator.preview(
                        state: .pending(snapshot: snapshot, deadline: .now.addingTimeInterval(10))
                    )
                    return AnyView(
                        PlainpostRootView(
                            viewModel: .designPreview(),
                            undoSendCoordinator: coordinator
                        )
                    )
                }
            ),
            // Sync Node and Node-backed mail account snapshots. Render just
            // this set with `PLAINPOST_SNAPSHOT_ONLY=9`.
            (
                "90-sync-node-entry-points",
                { syncNodeSettingsPreview(page: syncNodeEntryPage) }
            ),
            (
                "92-sync-node-connected",
                { syncNodeSettingsPreview(page: syncNodeConnectedPage, nodeSettings: syncNodeConnectedStatus) }
            ),
            (
                "97-node-account-ready",
                { nodeAccountPreview(state: .ready) }
            ),
            (
                "97b-node-account-needs-attention",
                { nodeAccountPreview(state: .authenticationRequired) }
            ),
            (
                "98-sync-node-connected-unreachable",
                { syncNodeSettingsPreview(page: syncNodeUnreachablePage) }
            ),
            (
                "99-sync-node-membership-missing",
                { syncNodeSettingsPreview(page: syncNodeMissingPage) }
            )
        ]

        let standardSize = CGSize(width: 1180, height: 720)
        let toolbarSnapshots: [(String, MailboxToolbarFixtureScenario, Bool, Bool)] = [
            ("01g-mailbox-toolbar-list", .focusedList, false, false),
            ("01h-mailbox-toolbar-reader", .focusedList, true, true),
            ("01i-mailbox-toolbar-list-board", .board, false, false),
            ("01j-mailbox-toolbar-reader-split-board", .splitBoard, true, true),
        ]
        let configurations: [SnapshotConfiguration] = [
            SnapshotConfiguration(
                "mailbox-ledger",
                size: CGSize(width: 1_440, height: 1_024),
                colorScheme: .dark
            ),
            SnapshotConfiguration("dark-large", size: CGSize(width: 1600, height: 1000), colorScheme: .dark),
            SnapshotConfiguration("light-large", size: CGSize(width: 1600, height: 1000), colorScheme: .light),
            SnapshotConfiguration("dark-standard", size: standardSize, colorScheme: .dark),
            SnapshotConfiguration("light-standard", size: standardSize, colorScheme: .light),
            SnapshotConfiguration(
                "ask-mail-recovery",
                size: CGSize(width: 1_272, height: 768),
                colorScheme: .dark
            ),
            SnapshotConfiguration("dark-compact", size: CGSize(width: 900, height: 640), colorScheme: .dark),
            SnapshotConfiguration("light-compact", size: CGSize(width: 900, height: 640), colorScheme: .light),
            SnapshotConfiguration("dark-increased-contrast", size: standardSize, colorScheme: .dark, contrast: .increased),
            SnapshotConfiguration("light-increased-contrast", size: standardSize, colorScheme: .light, contrast: .increased),
            SnapshotConfiguration("dark-reduced-transparency", size: standardSize, colorScheme: .dark, reduceTransparency: true, reduceMotion: true),
            SnapshotConfiguration("light-reduced-transparency", size: standardSize, colorScheme: .light, reduceTransparency: true, reduceMotion: true)
        ]

        let requestedSnapshotNames = requestedValues(for: "PLAINPOST_SNAPSHOT_NAMES")
        let requestedConfigurationNames = requestedValues(for: "PLAINPOST_SNAPSHOT_CONFIGURATIONS")
        // A prefix filter, so e.g. `PLAINPOST_SNAPSHOT_ONLY=9` renders just
        // the Sync Node / Node-account scenario set without listing each
        // name individually.
        let requestedPrefix = ProcessInfo.processInfo.environment["PLAINPOST_SNAPSHOT_ONLY"]
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .flatMap { $0.isEmpty ? nil : $0 }
        func matchesRequest(_ name: String) -> Bool {
            (requestedSnapshotNames.isEmpty || requestedSnapshotNames.contains(name))
                && (requestedPrefix.map { name.hasPrefix($0) } ?? true)
        }
        let selectedSnapshots = snapshots.filter { matchesRequest($0.0) }
        let selectedToolbarSnapshots = toolbarSnapshots.filter { matchesRequest($0.0) }
        let selectedConfigurations = requestedConfigurationNames.isEmpty
            ? configurations
            : configurations.filter { requestedConfigurationNames.contains($0.name) }

        for configuration in selectedConfigurations {
            let configurationDirectory = outputDirectory.appendingPathComponent(configuration.name, isDirectory: true)
            try FileManager.default.createDirectory(at: configurationDirectory, withIntermediateDirectories: true)
            for (name, makeView) in selectedSnapshots {
                let destination = configurationDirectory.appendingPathComponent("\(name).png")
                try render(
                    view: makeView(),
                    size: configuration.size,
                    colorScheme: configuration.colorScheme,
                    contrast: configuration.contrast,
                    reduceTransparency: configuration.reduceTransparency,
                    reduceMotion: configuration.reduceMotion,
                    to: destination
                )
                print(destination.path)
            }
            for (name, scenario, showsBack, showsMessageActions) in selectedToolbarSnapshots {
                let destination = configurationDirectory.appendingPathComponent("\(name).png")
                try render(
                    view: AnyView(
                        headlessMailboxToolbarFixture(
                            showsBack: showsBack,
                            showsMessageActions: showsMessageActions,
                            width: scenario.renderWidth(for: configuration.size)
                        )
                    ),
                    size: configuration.size,
                    colorScheme: configuration.colorScheme,
                    contrast: configuration.contrast,
                    reduceTransparency: configuration.reduceTransparency,
                    reduceMotion: configuration.reduceMotion,
                    to: destination
                )
                print(destination.path)
            }
        }
    }

    private static func outputDirectoryURL() -> URL {
        if let argument = CommandLine.arguments.dropFirst().first {
            return URL(fileURLWithPath: argument, isDirectory: true)
        }
        return URL(fileURLWithPath: "output/design-verification", isDirectory: true)
    }

    private static func mailboxSnapshot(
        fixedSmartInboxNow: Date,
        initialSelectedMessageID: String?,
        initialListSelectedMessageID: String? = nil
    ) -> AnyView {
        AnyView(
            PlainpostRootView(
                viewModel: .designPreview(),
                aiAssistant: .designPreview(),
                initialSelectedMessageID: initialSelectedMessageID,
                initialListSelectedMessageID: initialListSelectedMessageID,
                designNow: fixedSmartInboxNow
            )
        )
    }

    private static func headlessMailboxToolbarFixture(
        showsBack: Bool,
        showsMessageActions: Bool,
        width: CGFloat = 900
    ) -> some View {
        HStack(spacing: 16) {
            if showsBack {
                Button("Back", systemImage: "chevron.left", action: {})
                    .labelStyle(.iconOnly)
            }

            VStack(alignment: .leading, spacing: 1) {
                Text("Smart Inbox")
                    .font(.headline)
                Text("480 conversations")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            .fixedSize()

            if showsMessageActions {
                ControlGroup {
                    Button(
                        "Reply",
                        systemImage: "arrowshape.turn.up.left",
                        action: {}
                    )
                    Button("Archive", systemImage: "archivebox", action: {})
                    Button(
                        "Mark as Read",
                        systemImage: "envelope.open",
                        action: {}
                    )
                    Button("Delete", systemImage: "trash", action: {})
                }
                .labelStyle(.iconOnly)
                .controlSize(.regular)
                .fixedSize()
            }

            ControlGroup {
                Button(
                    "Compose",
                    systemImage: "square.and.pencil",
                    action: {}
                )
                Button("Ask Mail", systemImage: "sparkles", action: {})
                Button("Command Center", systemImage: "command", action: {})
            }
            .labelStyle(.iconOnly)
            .controlSize(.regular)
            .fixedSize()

            // The packaged NavigationSplitView owns the only sidebar toggle.
            // A headless HStack must not draw an app-owned substitute.
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .frame(width: width, alignment: Self.mailboxToolbarFixtureFrameAlignment)
        .background(.bar)
    }

    private static func requestedValues(for environmentKey: String) -> Set<String> {
        Set(
            ProcessInfo.processInfo.environment[environmentKey, default: ""]
                .split(separator: ",")
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
        )
    }

    private static func smartInboxActivityPreview(
        id: String,
        state: PlainpostOperationState,
        processed: Int,
        total: Int,
        pauseRequested: Bool = false,
        pauseReason: String? = nil,
        designNow: Date
    ) -> AnyView {
        let job = PlainpostDurableJob(
            id: id,
            kind: .aiOperation,
            payloadJSON: "{}",
            state: state,
            pauseRequested: pauseRequested,
            idempotencyKey: id,
            pauseReason: pauseReason,
            progress: PlainpostOperationProgress(
                current: processed,
                total: total,
                phase: "classifying",
                label: "Smart Inbox"
            ),
            createdAt: designNow,
            updatedAt: designNow
        )
        let presentation = SmartInboxActivityPresentation(
            designPreviewJob: job,
            locale: Locale(identifier: "en_US_POSIX")
        )
        let preview = InboxViewModel.designPreview()
        return AnyView(
            ZStack(alignment: .leading) {
                PlainpostRootView(
                    viewModel: preview,
                    aiAssistant: .designPreview(),
                    initialSelectedMessageID: "jessica-intro",
                    designNow: designNow,
                    smartInboxActivityPresentation: presentation
                )

                // NavigationSplitView does not materialize its sidebar in the
                // headless renderer. Overlay the production sidebar so these
                // fixtures exercise the shipped Activity hierarchy.
                PlainpostSidebar(
                    selection: .constant(.smartInbox),
                    viewModel: preview,
                    designSmartInboxActivity: presentation
                )
                .frame(width: 190)
                .frame(maxHeight: .infinity)
                .background(.regularMaterial)
            }
        )
    }

    private static func smartInboxIdlePreview(designNow: Date) -> AnyView {
        let preview = InboxViewModel.designPreview()
        return AnyView(
            ZStack(alignment: .leading) {
                PlainpostRootView(
                    viewModel: preview,
                    aiAssistant: .designPreview(),
                    initialSelectedMessageID: "jessica-intro",
                    designNow: designNow
                )

                PlainpostSidebar(
                    selection: .constant(.smartInbox),
                    viewModel: preview,
                    designSmartInboxActivity: nil
                )
                .frame(width: 190)
                .frame(maxHeight: .infinity)
                .background(.regularMaterial)
            }
        )
    }

    private static func setupRequiredInboxPreview() -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(
            chrome: preview.chrome,
            sidebarItems: preview.sidebarItems,
            classicRows: preview.classicRows,
            selectedThread: preview.selectedThread,
            aiIndexStatus: preview.aiIndexStatus,
            requiresAccountSetup: true
        )
    }

    private static func emptyReaderPreview() -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(
            chrome: preview.chrome,
            sidebarItems: preview.sidebarItems,
            classicRows: preview.classicRows,
            selectedThread: ThreadDetailModel(
                subject: "No Thread",
                participants: [],
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: [],
                messages: []
            ),
            aiIndexStatus: preview.aiIndexStatus,
            requiresAccountSetup: false
        )
    }

    private static func conversationPreview() -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        let originalMessage = preview.selectedThread.messages.first
            ?? ThreadMessageModel(
                id: "conversation-original",
                sender: "jessica@example.com",
                senderDisplayName: "Jessica Sun",
                dateLabel: "Yesterday, 4:18 PM",
                body: .plainText("Hi Emily,\n\nI'd like to introduce you to Max Harper. I think the two of you should connect.")
            )
        let reply = ThreadMessageModel(
            id: "conversation-reply",
            sender: "max@example.com",
            senderDisplayName: "Max Harper",
            dateLabel: "Today, 9:12 AM",
            body: .plainText("Thanks for the introduction, Jessica.\n\nEmily, great to meet you. I'd be happy to find time for a short conversation next week.\n\nBest,\nMax")
        )

        return InboxViewModel(
            chrome: preview.chrome,
            sidebarItems: preview.sidebarItems,
            classicRows: preview.classicRows,
            selectedThread: ThreadDetailModel(
                subject: "Intro Emily <> Max",
                participants: ["jessica@example.com", "max@example.com", "me@example.com"],
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: ["Reply", "Archive", "Delete"],
                messages: [originalMessage, reply],
                categoryLabel: "Personal"
            ),
            aiIndexStatus: preview.aiIndexStatus,
            requiresAccountSetup: false,
            accountIdentity: preview.accountIdentity
        )
    }

    private static func expandedRecipientsComposerPreview() -> ComposerWindow {
        let composer = ComposerViewModel.preview()
        composer.cc = "max@bb8.finance"
        composer.bcc = "archive@example.com"
        return ComposerWindow(
            viewModel: composer,
            close: {},
            showsEmbeddedChrome: false
        )
    }

    private static func commandCenterPreview() -> PlainpostRootView {
        let commandCenter = CommandCenterViewModel.preview()
        commandCenter.open()
        return PlainpostRootView(viewModel: .designPreview(), commandCenter: commandCenter)
    }

    /// The Settings window opened at `destination`; nil lets Settings pick its default page
    /// (the first account).
    private static func settingsPreview(
        destination: PlainpostSettingsDestination?,
        connected: Bool = false,
        labelsState: MailLabelsDesignPreviewState = .standard,
        accountSetup overrideAccountSetup: AccountSetupViewModel? = nil
    ) -> AnyView {
        let accountSetup = overrideAccountSetup ?? (connected
            ? AccountSetupViewModel.connectedPreview()
            : AccountSetupViewModel.preview())
        return AnyView(
            SettingsWorkspace(
                selection: .constant(destination),
                accountSetup: accountSetup,
                aiProviderSettings: .preview(),
                aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
                auditLog: .preview(),
                mailRules: .preview(),
                mailLabels: .preview(state: labelsState),
                maintenance: .preview(accountSetup: accountSetup)
            )
            .mailContactDirectory(ContactDirectoryModel.designPreview())
        )
    }

    private static func labelConfirmationPreview(
        state: MailLabelsDesignPreviewState
    ) -> AnyView {
        AnyView(
            ZStack {
                Color(nsColor: .windowBackgroundColor)
                MailLabelConfirmationDesignPreview(
                    viewModel: .preview(state: state)
                )
                .fixedSize()
                .background(.regularMaterial)
                .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
            }
        )
    }

    private static func render(
        view: AnyView,
        size: CGSize,
        colorScheme: ColorScheme,
        contrast: ColorSchemeContrast,
        reduceTransparency: Bool,
        reduceMotion: Bool,
        to destination: URL
    ) throws {
        let rootView = view
            .frame(width: size.width, height: size.height)
            .environment(\.colorScheme, colorScheme)
            .mailAccessibilityPreview(
                increasedContrast: contrast == .increased,
                reduceTransparency: reduceTransparency,
                reduceMotion: reduceMotion,
                hoveredMailboxRowID: "stratechery",
                hoveredReadStateMessageID: "stratechery"
            )
            .environment(\.controlActiveState, .active)

        let hostingController = NSHostingController(rootView: rootView)

        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.minSize = .zero
        window.contentMinSize = .zero
        window.isOpaque = true
        window.ignoresMouseEvents = true
        window.title = "Plainpost"
        window.titlebarAppearsTransparent = false
        window.toolbarStyle = .unified
        let appearanceName: NSAppearance.Name
        switch (colorScheme, contrast) {
        case (.dark, .increased):
            appearanceName = .accessibilityHighContrastDarkAqua
        case (.light, .increased):
            appearanceName = .accessibilityHighContrastAqua
        case (.dark, _):
            appearanceName = .darkAqua
        default:
            appearanceName = .aqua
        }
        window.appearance = NSAppearance(named: appearanceName)
        window.backgroundColor = colorScheme == .dark ? .windowBackgroundColor : .windowBackgroundColor
        window.contentViewController = hostingController
        window.setContentSize(size)
        let topLeft = NSPoint(
            x: 20,
            y: (NSScreen.main?.frame.maxY ?? 1_200) - 20
        )
        window.setFrameTopLeftPoint(topLeft)
        NSApp.activate()
        window.makeKeyAndOrderFront(nil)
        defer { window.orderOut(nil) }

        let renderDeadline = Date().addingTimeInterval(0.20)
        while Date() < renderDeadline {
            RunLoop.current.run(until: min(renderDeadline, Date().addingTimeInterval(0.01)))
        }
        window.layoutIfNeeded()
        hostingController.view.layoutSubtreeIfNeeded()
        hostingController.view.displayIfNeeded()
        CATransaction.flush()

        // SwiftUI installs its toolbar after the window is ordered. Reassert
        // the requested content size once that production chrome exists so
        // AppKit's titlebar fitting cannot drift between sequential captures.
        window.setContentSize(size)
        window.setFrameTopLeftPoint(topLeft)
        window.layoutIfNeeded()
        hostingController.view.layoutSubtreeIfNeeded()
        let stabilizationDeadline = Date().addingTimeInterval(2.50)
        while Date() < stabilizationDeadline {
            RunLoop.current.run(
                until: min(
                    stabilizationDeadline,
                    Date().addingTimeInterval(0.01)
                )
            )
        }
        CATransaction.flush()

        // Opt-in (`PLAINPOST_SNAPSHOT_CACHE_DISPLAY=1`) skips the screen-capture
        // attempt outright; by default nothing changes here for anyone with
        // Screen Recording access, since `captureWindow` succeeds and this
        // fallback is never reached.
        let forcesCacheDisplay = ProcessInfo.processInfo.environment["PLAINPOST_SNAPSHOT_CACHE_DISPLAY"] == "1"
        do {
            guard !forcesCacheDisplay else { throw SnapshotError.couldNotCaptureWindow }
            try captureWindow(window, to: destination)
        } catch SnapshotError.couldNotCaptureWindow {
            // Automatic fallback whenever window capture fails (for example,
            // Screen Recording isn't granted): render the hosted view's own
            // AppKit content offscreen instead of the compositor's window
            // image. This never fires when `captureWindow` succeeds.
            guard let bitmap = hostingController.view.bitmapImageRepForCachingDisplay(in: hostingController.view.bounds) else {
                throw SnapshotError.couldNotCaptureWindow
            }
            hostingController.view.cacheDisplay(in: hostingController.view.bounds, to: bitmap)
            guard let png = bitmap.representation(using: .png, properties: [:]) else { throw SnapshotError.couldNotCaptureWindow }
            try png.write(to: destination)
            let reason = forcesCacheDisplay ? "PLAINPOST_SNAPSHOT_CACHE_DISPLAY=1" : "screen capture unavailable"
            print("AppKit content capture (\(reason)): " + destination.path)
        }
    }

    /// The single canonical window capture subprocess.
    private static func captureWindow(_ window: NSWindow, to destination: URL) throws {
        let capture = Process()
        capture.executableURL = .init(fileURLWithPath: "/usr/sbin/screencapture")
        capture.arguments = [
            "-x",
            "-o",
            "-l\(window.windowNumber)",
            destination.path,
        ]
        try capture.run()
        capture.waitUntilExit()
        guard capture.terminationStatus == 0,
              FileManager.default.fileExists(atPath: destination.path) else {
            throw SnapshotError.couldNotCaptureWindow
        }
    }
}

enum SnapshotError: Error {
    case couldNotCaptureWindow
}
