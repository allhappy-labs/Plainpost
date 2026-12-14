import XCTest
@testable import PlainpostUI
@testable import PlainpostDB
import PlainpostRuntimeTestSupport
import PlainpostTestSupport
import SwiftUI

final class PlainpostDesignModelTests: XCTestCase {
    #if os(macOS)
    /// Settings on the Mac (spec §6.2): Accounts, General, Inbox, AI, Rules & Labels, Templates,
    /// Privacy, Plainpost Sync, Calendars, Advanced. Notifications and Troubleshooting are gone.
    func testMacSidebarOrder() {
        XCTAssertEqual(PlainpostSettingsGroup.allCases.map(\.title), ["Accounts", "Mail", "Plainpost", nil])
        let sections = PlainpostSettingsGroup.allCases.flatMap(\.sections)
        XCTAssertEqual(sections, [.general, .inbox, .ai, .signatures, .snippets, .rulesLabels, .privacy, .syncNode, .calendars, .advanced])
        // `.syncNode`'s title goes through P1's NodeWording (it reads "Plainpost Sync" once P1
        // and Task 12's selfHost wording land), so it isn't pinned here.
        XCTAssertEqual(
            sections.filter { $0 != .syncNode }.map(\.title),
            ["General", "Inbox", "AI", "Signatures", "Snippets", "Rules & Labels", "Privacy", "Calendars", "Advanced"]
        )
        XCTAssertFalse(PlainpostSettingsSection.allCases.map(\.rawValue).contains("notifications"))
        XCTAssertEqual(PlainpostSettingsGroup.advanced.sections, [.advanced])
    }
    #endif

    func testSettingsSectionTitlesAndSymbols() {
        XCTAssertEqual(PlainpostSettingsSection.ai.title, "AI")
        XCTAssertEqual(PlainpostSettingsSection.ai.systemImage, "sparkles")
        XCTAssertEqual(PlainpostSettingsSection.rulesLabels.title, "Rules & Labels")
        XCTAssertEqual(PlainpostSettingsSection.syncNode.systemImage, "arrow.triangle.2.circlepath")
        XCTAssertEqual(PlainpostSettingsSection.advanced.title, "Advanced")
        XCTAssertEqual(PlainpostSettingsSection.advanced.systemImage, "slider.horizontal.3")
        XCTAssertEqual(PlainpostSettingsSection.accounts.title, "Add Account")
    }

    private func runtimeConfiguration(
        databaseURL: URL,
        keychainService: String
    ) -> PlainpostAppRuntimeConfiguration {
        RuntimeKeychainIsolation(
            testCase: self,
            databaseURL: databaseURL,
            keychainService: keychainService
        ).configuration
    }

    #if os(macOS)
    func testInspectorStateDoesNotExpandMailboxRootMinimumWidth() {
        XCTAssertEqual(PlainpostRootView.minimumWindowWidth(showsAIInspector: false), 900)
        XCTAssertEqual(PlainpostRootView.minimumWindowWidth(showsAIInspector: true), 900)
    }
    #endif

    #if os(macOS)
    /// The iOS keyboard and landscape fixes size these per platform. The Mac
    /// window and its floating composer keep their sizes.
    func testMacMailboxRootAndComposerKeepTheirWindowSizes() {
        XCTAssertEqual(PlainpostRootView.mailboxRootMinimumHeight, 640)
        XCTAssertEqual(PlainpostRootView.composerBottomPadding, 96)
        XCTAssertEqual(ComposerBodyEditor.minimumEditorHeight, 260)
    }
    #endif

    #if os(macOS)
    @MainActor
    /// The Mac mailbox window has no toolbar (its actions sit in the list header), with or
    /// without Ask Mail open.
    func testMacMailboxWindowHasNoToolbar() {
        XCTAssertFalse(PlainpostRootView.showsMailboxToolbar(showsAIInspector: false))
        XCTAssertFalse(PlainpostRootView.showsMailboxToolbar(showsAIInspector: true))
    }
    #endif

    @MainActor
    func testMailboxToolbarKeepsContextualAndGlobalActionsSeparate() {
        // On macOS the message actions moved into the conversation header.
        #if os(macOS)
        let messageActions: [String] = []
        let expectedGroups = [["compose", "ask_mail", "command_center"]]
        #else
        let messageActions = ["reply", "reply_all", "forward", "archive", "read_state", "delete"]
        let expectedGroups = [messageActions, ["compose", "ask_mail", "command_center"]]
        #endif
        XCTAssertEqual(PlainpostRootView.mailboxToolbarMessageActionIdentifiers, messageActions)
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarGlobalActionIdentifiers,
            ["compose", "ask_mail", "command_center"]
        )
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarGroupedItemIdentifiers(
                hasActionableMessage: true
            ),
            expectedGroups
        )
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarGroupedItemIdentifiers(
                hasActionableMessage: false
            ),
            [
                ["compose", "ask_mail", "command_center"],
            ]
        )
    }

    @MainActor
    func testMailboxToolbarPlacesActionGroupsAtTheNativeTrailingEdge() {
        #if os(macOS)
        let expectedTrailing = ["compose", "ask_mail", "command_center"]
        #else
        let expectedTrailing = [
            "reply", "reply_all", "forward", "archive", "read_state", "delete",
            "compose", "ask_mail", "command_center",
        ]
        #endif
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarActionPlacement,
            .automatic
        )
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarTrailingItemIdentifiers(
                hasActionableMessage: true
            ),
            expectedTrailing
        )
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarTrailingItemIdentifiers(
                hasActionableMessage: false
            ),
            ["compose", "ask_mail", "command_center"]
        )
    }

    @MainActor
    func testMailboxToolbarLeadingItemsAreIOSOnly() {
        // On macOS the list header names the mailbox and holds the display modes.
        #if os(macOS)
        XCTAssertEqual(PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: false), [])
        XCTAssertEqual(PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: true), [])
        #else
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: false),
            ["mailbox_identity"]
        )
        XCTAssertEqual(PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: true), [])
        #endif
    }

    @MainActor
    func testMailboxToolbarUsesCompactNativeChromePolicy() {
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarIdentitySharedBackgroundVisibility,
            .hidden
        )
        XCTAssertEqual(PlainpostRootView.mailboxToolbarControlSize, .regular)
    }

    @MainActor
    func testMailboxToolbarUsesNativeFixedGapOnlyBetweenTrailingActionGroups() {
        let listPlan = PlainpostRootView.mailboxToolbarSpacingPlan(
            isReader: false,
            hasActionableMessage: false,
            hasMailboxCluster: true
        )
        XCTAssertEqual(
            listPlan.identifiers,
            ["leading_to_actions"]
        )
        let readerPlan = PlainpostRootView.mailboxToolbarSpacingPlan(
            isReader: true,
            hasActionableMessage: true,
            hasMailboxCluster: true
        )
        // On macOS the message actions live in the conversation header, so no gap separates groups.
        #if os(macOS)
        XCTAssertEqual(readerPlan.identifiers, ["leading_to_actions"])
        #else
        XCTAssertEqual(
            readerPlan.identifiers,
            [
                "leading_to_actions",
                "message_actions_to_global",
            ]
        )
        #endif
    }

    @MainActor
    func testMailboxToolbarDoesNotAddListSpacerWithoutMailboxCluster() {
        let plan = PlainpostRootView.mailboxToolbarSpacingPlan(
            isReader: false,
            hasActionableMessage: false,
            hasMailboxCluster: false
        )

        #if os(macOS)
        // The compose, Ask and ⌘K capsule keeps its trailing place over Settings and Calendar
        // too; without the spacer it jumped to the leading edge, over Settings' sidebar.
        XCTAssertEqual(plan.identifiers, ["leading_to_actions"])
        #else
        XCTAssertEqual(plan.identifiers, [])
        #endif
    }

    @MainActor
    func testMailboxRootFillsTheOfferedWindowArea() {
        XCTAssertTrue(PlainpostRootView.mailboxRootMaximumWidth.isInfinite)
        XCTAssertTrue(PlainpostRootView.mailboxRootMaximumHeight.isInfinite)
    }

    func testVisibleDestinationsKeepModelCategoriesInsideSmartInbox() {
        XCTAssertEqual(
            PlainpostDestination.mailboxDestinations.map(\.title),
            [
                "Smart Inbox",
                "All Inboxes",
                "Drafts",
                "Sent",
                doneDestinationTitle,
                "Trash"
            ]
        )
        XCTAssertEqual(
            PlainpostDestination.utilityDestinations.map(\.title),
            [
                "Agent Approvals",
                "AI Index Status",
                "Settings"
            ]
        )
    }

    func testDestinationColumnBehaviorMatchesReferenceModes() {
        XCTAssertTrue(PlainpostDestination.smartInbox.usesMailboxList)
        XCTAssertFalse(PlainpostDestination.settings.usesMailboxList)
        XCTAssertFalse(PlainpostDestination.aiIndexStatus.usesMailboxList)
        XCTAssertFalse(PlainpostDestination.approvalQueue.usesMailboxList)
        XCTAssertEqual(PlainpostDestination.approvalQueue.workAreaKind, .approvalQueue)
        XCTAssertEqual(PlainpostDestination.settings.workAreaKind, .settings)
        XCTAssertTrue(PlainpostDestination.allInboxes.showsThreadReader)
        XCTAssertFalse(PlainpostDestination.drafts.showsThreadReader)
        XCTAssertTrue(PlainpostDestination.sent.showsThreadReader)
    }

    func testApprovalQueueFiltersCoverPRDReviewStates() {
        XCTAssertEqual(
            ApprovalQueueFilter.defaultFilters.map(\.title),
            [
                "Pending",
                "Failed",
                "All activity"
            ]
        )
    }

    func testApprovalQueueFiltersMatchRequestMetadata() {
        let highRisk = ApprovalQueueItemModel(
            id: "high-risk",
            agentName: "Agent",
            subject: "Intro",
            recipientSummary: "person@example.com, external@example.com",
            riskFlags: ["External recipients"],
            hasAttachments: true,
            requiresAuthentication: true,
            status: "pending"
        )
        let sent = ApprovalQueueItemModel(
            id: "sent",
            agentName: "Agent",
            subject: "Done",
            recipientSummary: "team@example.com",
            riskFlags: [],
            hasAttachments: false,
            status: "sent"
        )

        XCTAssertTrue(ApprovalQueueFilter.all.matches(highRisk))
        XCTAssertTrue(ApprovalQueueFilter.pending.matches(highRisk))
        XCTAssertTrue(ApprovalQueueFilter.highRisk.matches(highRisk))
        XCTAssertTrue(ApprovalQueueFilter.requiresAuth.matches(highRisk))
        XCTAssertTrue(ApprovalQueueFilter.attachments.matches(highRisk))
        XCTAssertTrue(ApprovalQueueFilter.externalRecipients.matches(highRisk))
        XCTAssertFalse(ApprovalQueueFilter.failed.matches(highRisk))

        XCTAssertTrue(ApprovalQueueFilter.sent.matches(sent))
        XCTAssertFalse(ApprovalQueueFilter.pending.matches(sent))
        XCTAssertFalse(ApprovalQueueFilter.highRisk.matches(sent))
    }

    func testAIProviderRowsCanRepresentDisabledRemoteProviders() {
        let row = AIProviderSettingsRowModel(
            id: "openai",
            title: "OpenAI",
            statusLabel: "Disabled (MVP)",
            localityLabel: "Cloud",
            modelSummary: "Chat: gpt-4o-mini · Embeddings: text-embedding-3-small",
            detail: "Remote · Disabled",
            systemImage: "cloud",
            isSelected: false
        )

        XCTAssertEqual(row.id, "openai")
        XCTAssertEqual(row.statusLabel, "Disabled (MVP)")
        XCTAssertEqual(row.localityLabel, "Cloud")
        XCTAssertFalse(row.isSelected)
    }

    @MainActor
    func testRuntimeInboxModelFlagsFirstRunWhenNoAccountsExist() throws {
        let runtime = try PlainpostAppRuntime(
            configuration: runtimeConfiguration(
                databaseURL: SQLiteTestFiles.databaseURL("plainpost-design"),
                keychainService: "PlainpostDesignModelTests.\(UUID().uuidString)"
            ),
            notificationScheduler: NoopLocalNotificationScheduler()
        )

        XCTAssertTrue(runtime.makeInboxViewModel().requiresAccountSetup)
    }

    func testPreviewInboxDoesNotRequireAccountSetup() {
        XCTAssertFalse(InboxViewModel.preview().requiresAccountSetup)
    }

    func testDesignPreviewProvidesReferenceDensity() {
        let viewModel = InboxViewModel.designPreview()

        XCTAssertGreaterThanOrEqual(viewModel.classicRows.count, 8)
        XCTAssertEqual(viewModel.selectedThread.subject, "Intro Emily <> Max")
        XCTAssertFalse(viewModel.selectedThread.messages.isEmpty)
        XCTAssertEqual(viewModel.aiIndexStatus.title, "AI index ready")
    }

    @MainActor
    func testDesignPreviewCalendarIgnoresAlternateHostTimeZone() throws {
        let now = try XCTUnwrap(
            ISO8601DateFormatter().date(from: "2026-07-22T10:00:00Z")
        )
        var alternateHostCalendar = Calendar(identifier: .gregorian)
        alternateHostCalendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Pacific/Honolulu"))
        let alternateHostLocale = Locale(identifier: "de_DE")

        XCTAssertEqual(
            PlainpostRootView.smartInboxCalendar(designNow: nil, current: alternateHostCalendar),
            alternateHostCalendar
        )
        XCTAssertEqual(
            PlainpostRootView.smartInboxLocale(designNow: nil, current: alternateHostLocale),
            alternateHostLocale
        )

        let calendar = PlainpostRootView.smartInboxCalendar(
            designNow: now,
            current: alternateHostCalendar
        )
        let locale = PlainpostRootView.smartInboxLocale(
            designNow: now,
            current: alternateHostLocale
        )
        XCTAssertEqual(calendar.identifier, .gregorian)
        XCTAssertEqual(calendar.timeZone.identifier, "Europe/Zurich")
        XCTAssertEqual(locale.identifier, "en_US_POSIX")
    }
}

/// The archive destination reads Done on every platform.
private let doneDestinationTitle = "Done"
