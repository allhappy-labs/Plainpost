import SwiftUI
import XCTest
import PlainpostAccounts
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAI
import PlainpostCore
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostNotificationAvatar
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostTestSupport
@_spi(DesignPreview) @testable import PlainpostUI

#if os(macOS)
import AppKit
#endif

private struct EmptyDiagnosticsAuditLog: AuditLogHandling {
    func rows() throws -> [AuditLogRowModel] { [] }
}

@MainActor
final class PlainpostViewSmokeTests: XCTestCase {
#if os(macOS)
    func testHostedAccountChooserRetainsGmailCleanupRecoveryAccount() {
        let model = AccountSetupViewModel.gmailRecoveryPreview()
        let recoveredID = model.googleSetupRecoveryAccountID
        XCTAssertEqual(model.accounts.first?.id, recoveredID)
        XCTAssertEqual(model.accounts.first?.email.rawValue, "alex@gmail.com")
        XCTAssertNotNil(model.googleSetupRecoveryMessage)
        let hosted = hostRoot(
            AccountSetupWorkspace(viewModel: model),
            size: NSSize(width: 900, height: 700))
        XCTAssertNotNil(hosted.window.contentView)
    }

    /// The Mac's email-first setup hosts in every phase and route: the
    /// address, detection, each route's screen, a failure and the finish.
    func testMacEmailFirstSetupRendersEveryRoute() async {
        let routes: [MailSetupRoute] = [
            .google(workspace: false), .appPassword(MailProviderCatalog.googleGuide), .microsoft(business: true),
            .appPassword(MailProviderCatalog.icloudGuide(customDomain: false)), .appPassword(MailProviderCatalog.yahooGuide),
            .password(.guess(domain: "example.org"), providerName: "Example"),
            MailProviderCatalog.protonRoute,
            .serverSettings(prefill: .guess(domain: "example.net"), note: nil),
        ]
        let entry = EmailFirstSetupModel(
            setup: AccountSetupViewModel(setup: SmokeAccountSetupService()), detector: SmokeRouteDetector(route: routes[0]))
        let hostedEntry = hostRoot(
            EmailFirstSetupView(model: entry, onContinue: {}, onJoinWithCode: {}), size: NSSize(width: 900, height: 700))
        XCTAssertNotNil(hostedEntry.window.contentView)
        for route in routes {
            let model = EmailFirstSetupModel(
                setup: AccountSetupViewModel(setup: SmokeAccountSetupService()), detector: SmokeRouteDetector(route: route),
                displayName: { "Ada" })
            model.email = "ada@example.org"
            await model.continueWithEmail()
            // A Google address is set up with Google's app password (SPEC-H §8.1).
            XCTAssertEqual(model.phase, .route(model.setupRoute(for: route)))
            let hosted = hostRoot(
                EmailFirstSetupView(model: model, onContinue: nil, onJoinWithCode: nil, onDone: {}),
                size: NSSize(width: 900, height: 700))
            XCTAssertNotNil(hosted.window.contentView)
        }
        let connected = EmailFirstSetupModel(
            setup: AccountSetupViewModel(setup: SmokeAccountSetupService()),
            detector: SmokeRouteDetector(route: routes[7]), displayName: { "Ada" })
        connected.email = "ada@example.net"
        await connected.continueWithEmail()
        connected.setup.imapPassword = "pw"
        await connected.connect()
        let hostedDone = hostRoot(
            EmailFirstSetupView(model: connected, onContinue: {}, onJoinWithCode: nil),
            size: NSSize(width: 900, height: 700))
        XCTAssertNotNil(hostedDone.window.contentView)
    }

    private static var retainedHostedWindows: [NSWindow] = []
#endif

    func testMailboxCanvasModifiersConstruct() {
        evaluate(
            Color.clear
                .mailboxCanvas()
        )
        evaluate(
            List {
                Text("Message")
            }
            .mailboxListCanvas()
        )
    }

#if os(macOS)
    func testSidebarListDisablesItsTopScrollEdgeEffect() throws {
        let source = try plainpostNativeViewsSource()
        let listStart = try XCTUnwrap(
            source.range(of: "List(selection: Binding<PlainpostSidebarItem?>(")
        )
        let footerStart = try XCTUnwrap(
            source.range(
                of: "if smartInboxEnabled, let smartInboxActivity",
                range: listStart.upperBound..<source.endIndex
            )
        )
        let sidebarList = source[listStart.lowerBound..<footerStart.lowerBound]

        XCTAssertTrue(
            sidebarList.contains(".scrollEdgeEffectHidden(true, for: .top)"),
            "The sidebar List must suppress only its automatic top scroll-edge treatment."
        )
    }

    /// The Mac drawer holds `MailDrawerList`, not the sidebar, so the sidebar (the iPad's) is
    /// still the column with its title and width. The drawer has no "Mail stays on this device"
    /// footer: the rail has Settings, and the footer's bar would paint over the drawer's panel.
    func testMacDrawerListsTheScopeWhileTheSidebarStaysItsOwnColumn() throws {
        let home = AccountID("home")
        let accounts = [MailboxAccountSection(id: home, title: "Home", folders: [
            MailboxFolder(id: "home|INBOX", accountID: home, name: "Inbox", path: "INBOX", role: .inbox, unread: 2),
        ])]
        for scope in [MailAccountScope.all, .account(home)] {
            evaluate(MailDrawerList(
                scope: scope, accounts: accounts,
                sections: MailDrawerModel.sections(
                    scope: scope, accounts: accounts, unreadCounts: SidebarUnreadCounts(rows: []),
                    showsSmartInbox: true, showsNodeMailboxes: true
                ),
                selection: .destination(.allInboxes), selectScope: { _ in }, select: { _ in }
            ))
        }

        let source = try plainpostNativeViewsSource()
        XCTAssertTrue(source.contains(
            ".navigationTitle(\"Plainpost\")\n        .navigationSplitViewColumnWidth(min: 190, ideal: 210, max: 300)"
        ))
        XCTAssertFalse(source.contains("inShellDrawer"))
        let drawer = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostViewSmokeTests.swift", with: "Sources/PlainpostUI/Shell/MailDrawer.swift"))
        for footer in ["Mail stays on this device", ".background(.bar)"] {
            XCTAssertFalse(drawer.contains(footer), footer)
        }
        // No SwiftUI SettingsLink footer. An account that can't sync has its own settings row
        // (`AccountSyncSettingsLink`, since batch A), which opens that account's page.
        XCTAssertNil(drawer.range(of: #"(?<![A-Za-z])SettingsLink\b"#, options: .regularExpression), "a Settings footer")
        XCTAssertTrue(drawer.contains("settingsRow(link)"), "the account's own settings row stays")
    }

    func testAccountRowsMarkAccountsThatNeedReauthorizationWhileAnotherPageIsOpen() throws {
        let ada = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))
        let other = Account(
            id: AccountID("acc_other"), displayName: "Work", email: EmailAddress("work@example.com"),
            imapHost: "imap.example.com", imapPort: 993, smtpHost: "smtp.example.com", smtpPort: 587)
        let model = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            status: .connected(accountID: other.id.rawValue),
            lastConnectedEmail: other.email.rawValue,
            account: other,
            accounts: [ada, other],
            accountAuthenticationProvider: { id in
                id == ada.id
                    ? AccountAuthenticationSummary(method: .googleOAuth, state: .reauthorizationRequired)
                    : AccountAuthenticationSummary(method: .password, state: .ready)
            }
        )

        _ = hostRoot(AccountSettingsPage(accountID: other.id, viewModel: model), size: NSSize(width: 900, height: 700))
        let rows = SettingsAccountRow.rows(accountSetup: model, host: PlainpostSettingsHost())

        XCTAssertEqual(rows.map(\.title), ["ada@gmail.com", "work@example.com"])
        XCTAssertEqual(rows.map(\.needsAttention), [true, false])
        XCTAssertFalse(model.selectedAccountNeedsReauthorization, "the banner covers only the selected account")
    }

    func testTroubleshootingSyncSectionHasOnlyTheSyncButton() throws {
        // The Smart Inbox page (Task 8) now owns "Re-sort All Mail…"; Troubleshooting's
        // Sync section is just the manual sync action and its status.
        let source = try plainpostSettingsSource("Settings/AdvancedSettingsPage.swift")
        let groupStart = try XCTUnwrap(source.range(of: "FormSection(\"Sync\")"))
        let nextSection = try XCTUnwrap(
            source.range(of: "FormSection(\"Activity\")", range: groupStart.upperBound..<source.endIndex)
        )
        let syncSection = source[groupStart.lowerBound..<nextSection.lowerBound]

        XCTAssertTrue(syncSection.contains("diagnostics.sync-now"))
        XCTAssertFalse(syncSection.contains("diagnostics.rerun-smart-inbox"))
    }
#endif

#if os(macOS)
    /// The Mac mailbox window has no toolbar: Compose, Search and Command sit at the list
    /// header's trailing edge, in that order, as in Superhuman. Ask is the rail's alone.
    func testMailboxListHeaderCarriesTheWindowActionsAndTheWindowHasNoToolbarItems() throws {
        // SwiftUI publishes its hosted AX tree only for assistive clients: turn it on here
        // rather than rely on an earlier test having done so (a filtered run found nothing).
        _ = NSApplication.shared.perform(NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface")
        let root = PlainpostRootView(
            viewModel: .designPreview(),
            aiAssistant: .designPreview(),
            designNow: Date(timeIntervalSince1970: 1)
        )
        let hosted = hostRoot(root, size: NSSize(width: 1_600, height: 640))
        for _ in 0..<5 { RunLoop.main.run(until: Date().addingTimeInterval(0.05)) }
        XCTAssertTrue(hosted.window.toolbar?.items.isEmpty ?? true, "the mailbox window has no toolbar items")

        let identifiers = ["mailbox.toolbar.compose", "mailbox.toolbar.search", "mailbox.toolbar.command-center"]
        let elements = HostedAX.elements(hosted.window)
        let frames = try identifiers.map { id in
            try XCTUnwrap(elements.first { HostedAX.identifier($0) == id }.flatMap(HostedAX.frame), "missing \(id)")
        }
        let windowFrame = hosted.window.frame
        XCTAssertEqual(frames.map(\.minX), frames.map(\.minX).sorted(), "Compose, Search, Command, left to right")
        XCTAssertGreaterThan(try XCTUnwrap(frames.first).minX, windowFrame.midX, "the actions trail the header")
        XCTAssertNil(elements.first { HostedAX.identifier($0) == "mailbox.toolbar.ask-mail" }, "no second Ask beside the rail's")
        XCTAssertNotNil(elements.first { HostedAX.identifier($0) == MailRailItem.ask.accessibilityIdentifier }, "the rail's Ask AI")
    }

    /// A unified compact title bar: the list header's tabs sit on the traffic lights' row, clear
    /// of the lights, and the list starts right under them.
    func testMailboxListHeaderSitsOnTheTrafficLightsRow() throws {
        // SwiftUI publishes its hosted AX tree only for assistive clients: turn it on here
        // rather than rely on an earlier test having done so (a filtered run found nothing).
        _ = NSApplication.shared.perform(NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface")
        let root = PlainpostRootView(
            viewModel: .designPreview(),
            aiAssistant: .designPreview(),
            designNow: Date(timeIntervalSince1970: 1)
        )
        let hosted = hostRoot(root, size: NSSize(width: 1_600, height: 640))
        for _ in 0..<8 { RunLoop.main.run(until: Date().addingTimeInterval(0.05)) }
        let close = try XCTUnwrap(hosted.window.standardWindowButton(.closeButton))
        let zoom = try XCTUnwrap(hosted.window.standardWindowButton(.zoomButton))
        let closeFrame = hosted.window.convertToScreen(close.convert(close.bounds, to: nil))
        let zoomFrame = hosted.window.convertToScreen(zoom.convert(zoom.bounds, to: nil))
        let elements = HostedAX.elements(hosted.window)
        let tab = try XCTUnwrap(elements.first { HostedAX.identifier($0) == "mail.listHeader.tab.0" }.flatMap(HostedAX.frame))
        XCTAssertEqual(tab.midY, closeFrame.midY, accuracy: 3, "the tabs centre on the traffic lights")
        let firstControl = elements.first { HostedAX.identifier($0) == "mail.listHeader.drawer" }.flatMap(HostedAX.frame) ?? tab
        XCTAssertGreaterThan(firstControl.minX, zoomFrame.maxX + 6, "the header's first control clears the traffic lights")
    }

    func testThreadReaderWorkspaceFillsWideNavigationSplitViewDetailColumn() {
        let viewModel = InboxViewModel.designPreview()
        let windowSize = NSSize(width: 1_800, height: 900)
        let navigationSplitViewFrames = splitViewFrames(
            for: NavigationSplitView {
                Color.clear
                    .frame(minWidth: 190)
            } detail: {
                ThreadReaderWorkspace(
                    thread: viewModel.selectedThread,
                    openComposer: {},
                    selectedMessageID: viewModel.selectedThread.messages.first?.id,
                    mailActions: .preview()
                )
            }
            .navigationSplitViewStyle(.balanced),
            size: windowSize
        )

        XCTAssertGreaterThan(
            navigationSplitViewFrames
                .filter { $0.height >= windowSize.height }
                .map(\.width)
                .max() ?? 0,
            1_500,
            "ThreadReaderWorkspace must not cap the navigation detail column"
        )
    }

    /// The Mac reader reads in a centred column, as Superhuman's: on a wide window the message
    /// fills the column (less its padding), not the window.
    func testThreadReaderWorkspaceReadsInACentredColumnOnWideWindows() throws {
        let viewModel = InboxViewModel.designPreview()
        let hosted = hostFixedWidth(
            ThreadReaderWorkspace(
                thread: viewModel.selectedThread,
                openComposer: {},
                selectedMessageID: viewModel.selectedThread.messages.first?.id,
                mailActions: .preview()
            ),
            width: 1_800
        )

        let messagePanel = try XCTUnwrap(
            readerPanel(id: "reader-message-panel", in: hosted),
            "Missing the stable message panel layout probe."
        )
        let messagePanelWidth = hosted.hostingView.convert(
            messagePanel.bounds,
            from: messagePanel
        ).width

        let column = PlainpostTokens.Shell.readerColumnWidth
        XCTAssertEqual(messagePanelWidth, column - 2 * 28, accuracy: 1, "the message fills the reading column")
        let panelFrame = hosted.hostingView.convert(messagePanel.bounds, from: messagePanel)
        XCTAssertEqual(panelFrame.midX, hosted.hostingView.bounds.midX, accuracy: 2, "the column is centred")
    }

    func testThreadReaderWorkspaceAndTranslationPillEvaluate() {
        let viewModel = InboxViewModel.designPreview()
        evaluate(
            ThreadReaderWorkspace(
                thread: viewModel.selectedThread,
                openComposer: {},
                selectedMessageID: viewModel.selectedThread.messages.first?.id
            )
        )
        evaluate(TranslationStatusLine(
            translation: ThreadTranslationViewModel(handler: UnconfiguredThreadTranslationHandler()), sourceLanguageName: nil
        ))
    }
#endif

    /// Nothing folds, so the Mac lands on the message picked (when it isn't the newest), else the
    /// first unread, else the newest; at the top when that is the first message anyway.
    func testConversationLandsOnThePickedThenFirstUnreadThenNewestMessage() {
        func message(_ id: String, unread: Bool = false) -> ThreadMessageModel {
            var message = ThreadMessageModel(id: id, sender: "a@x.example", body: .plainText(""))
            message.isUnread = unread
            return message
        }
        typealias Policy = ConversationOpenPolicy
        XCTAssertNil(Policy.landingMessageID(in: [message("a")], selectedMessageID: "a"), "one message: the top")
        XCTAssertEqual(Policy.landingMessageID(in: [message("a"), message("b"), message("c")], selectedMessageID: "c"), "c")
        XCTAssertEqual(
            Policy.landingMessageID(in: [message("a"), message("b", unread: true), message("c", unread: true)], selectedMessageID: "c"),
            "b", "the first unread"
        )
        XCTAssertEqual(
            Policy.landingMessageID(in: [message("a"), message("b"), message("c", unread: true)], selectedMessageID: "b"),
            "b", "an older message picked (a search result)"
        )
        XCTAssertNil(
            Policy.landingMessageID(in: [message("a", unread: true), message("b")], selectedMessageID: "b"),
            "the first unread is the first message: the top, with the subject"
        )
        XCTAssertNil(Policy.landingMessageID(in: [message("a"), message("b")], selectedMessageID: "a"))
    }

    func testSmartInboxActivitySectionConstructsDeterminateAndIndeterminateStates() throws {
        let running = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: rerunJob(
                    state: .running,
                    progress: PlainpostOperationProgress(
                        current: 20,
                        total: 100,
                        phase: "classifying"
                    )
                )
            )
        )
        let preparing = try XCTUnwrap(
            SmartInboxActivityPresentation(job: rerunJob(state: .queued))
        )

        evaluate(
            SmartInboxActivitySection(
                presentation: running,
                isActionInFlight: false,
                actionMessage: nil,
                pause: { _ in },
                resume: { _ in }
            )
        )
        evaluate(
            SmartInboxActivitySection(
                presentation: preparing,
                isActionInFlight: false,
                actionMessage: nil,
                pause: { _ in },
                resume: { _ in }
            )
        )
    }

    func testDesignPreviewRootUsesExplicitSmartInboxActivityPresentation() throws {
        let presentation = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: rerunJob(
                    state: .running,
                    progress: PlainpostOperationProgress(
                        current: 2_340,
                        total: 9_256,
                        phase: "classifying",
                        label: "Smart Inbox"
                    )
                ),
                locale: Locale(identifier: "en_US_POSIX")
            )
        )
        let root = PlainpostRootView(
            viewModel: .designPreview(),
            aiAssistant: .designPreview(),
            designNow: Date(timeIntervalSince1970: 1_753_178_400),
            smartInboxActivityPresentation: presentation
        )

        XCTAssertEqual(root.smartInboxActivityCoordinator.presentation, presentation)
        evaluate(root)
        evaluate(
            PlainpostSidebar(
                selection: .constant(.smartInbox),
                viewModel: .designPreview(),
                designSmartInboxActivity: presentation
            )
        )
    }

    func testSmartInboxClassificationResultPresentsUpdatedUnchangedAndFailedSeparately() {
        XCTAssertEqual(
            SmartInboxClassificationResultPresentation.status(
                providerDisplayName: "Local Model",
                updated: 2,
                unchanged: 3,
                failed: 4
            ),
            "Categorized with Local Model: 2 updated, 3 unchanged, 4 failed."
        )
        XCTAssertEqual(
            SmartInboxClassificationResultPresentation.status(
                providerDisplayName: "Local Model",
                updated: 0,
                unchanged: 5,
                failed: 0
            ),
            "Categorized with Local Model: 0 updated, 5 unchanged, 0 failed."
        )
        XCTAssertEqual(
            SmartInboxClassificationResultPresentation.status(
                providerDisplayName: "Local Model",
                updated: 0,
                unchanged: 0,
                failed: 0
            ),
            "Up to date"
        )
    }

    func testInboxPaginationFooterShowsOnlyWhileMoreRowsExist() {
        XCTAssertTrue(
            InboxPaginationFooterPresentation.make(
                hasMoreRows: true,
                isLoadingMore: false
            ).isVisible
        )
        XCTAssertFalse(
            InboxPaginationFooterPresentation.make(
                hasMoreRows: false,
                isLoadingMore: false
            ).isVisible
        )
        XCTAssertEqual(
            InboxPaginationFooterPresentation.make(
                hasMoreRows: true,
                isLoadingMore: true
            ).label,
            "Loading more messages"
        )
    }

    func testDisabledMailboxPresentationNamesFolderAndEnableAction() {
        let presentation = DisabledMailboxSyncPresentation.make(
            destination: .sent,
            isDisabled: true,
            isEnabling: false
        )

        XCTAssertEqual(presentation?.title, "Sent sync is turned off")
        XCTAssertEqual(presentation?.detail, "Enable sync to download messages from Sent.")
        XCTAssertEqual(presentation?.actionTitle, "Enable Sent sync")
        XCTAssertNil(
            DisabledMailboxSyncPresentation.make(
                destination: .sent,
                isDisabled: false,
                isEnabling: false
            )
        )
        XCTAssertNil(
            DisabledMailboxSyncPresentation.make(
                destination: .archive,
                isDisabled: false,
                isEnabling: false
            )
        )
    }

    func testDisabledMailboxSuppressesPaginationAndMapsSyncPath() {
        XCTAssertFalse(
            InboxPaginationFooterPresentation.make(
                hasMoreRows: true,
                isLoadingMore: false,
                isMailboxSyncDisabled: true
            ).isVisible
        )
        XCTAssertEqual(PlainpostDestination.sent.syncMailboxPath(), "Sent")
        XCTAssertEqual(PlainpostDestination.archive.syncMailboxPath(archivePath: "Archive"), "Archive")
        XCTAssertEqual(PlainpostDestination.archive.syncMailboxPath(archivePath: "[Gmail]/All Mail"), "[Gmail]/All Mail")
        XCTAssertNil(PlainpostDestination.archive.syncMailboxPath(), "no archive known: no literal guess")
        XCTAssertNil(PlainpostDestination.smartInbox.syncMailboxPath(archivePath: "Archive"))
    }

    private func rerunJob(
        state: PlainpostOperationState,
        progress: PlainpostOperationProgress? = nil
    ) -> PlainpostDurableJob {
        PlainpostDurableJob(
            id: "job_rerun_\(state.rawValue)",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: state,
            idempotencyKey: "rerun-\(state.rawValue)",
            progress: progress
        )
    }

    func testMailSearchAccessibilityLabelsInterpolatePresentedValues() {
        let account = MailSearchAccount(
            id: AccountID("account_work"),
            displayName: "Work",
            email: "me@work.example"
        )

        XCTAssertEqual(
            MailSearchPresentation.accountAccessibilityLabel(account),
            "Search Work, me@work.example"
        )
        XCTAssertEqual(
            MailSearchPresentation.tipAccessibilityLabel(MailSearchTip.reference[0]),
            "Insert from:alice"
        )
    }

    func testMailSearchResultAccountsUseConfiguredDisplayNameWithRawIDFallback() {
        let workID = AccountID("account_work")
        let unknownID = AccountID("account_unknown")
        let names = [workID: "Work"]

        XCTAssertEqual(
            MailSearchPresentation.resultAccountDisplayName(workID, accountDisplayNames: names),
            "Work"
        )
        XCTAssertEqual(
            MailSearchPresentation.resultAccountAccessibilityLabel(
                workID,
                accountDisplayNames: names
            ),
            "account Work"
        )
        XCTAssertEqual(
            MailSearchPresentation.resultAccountDisplayName(
                unknownID,
                accountDisplayNames: names
            ),
            unknownID.rawValue
        )
    }

    func testMailSearchTipsPartitionIntoContiguousBalancedColumns() {
        let insertions = MailSearchTip.reference.map(\.insertion)
        let wide = MailSearchPresentation.tipColumns(MailSearchTip.reference, count: 4)
        let compact = MailSearchPresentation.tipColumns(MailSearchTip.reference, count: 2)

        XCTAssertEqual(wide.map(\.count), [5, 4, 4, 4])
        XCTAssertEqual(compact.map(\.count), [9, 8])
        XCTAssertEqual(wide.flatMap { $0 }.map(\.insertion), insertions)
        XCTAssertEqual(compact.flatMap { $0 }.map(\.insertion), insertions)
    }

    func testMailSearchInsertionAddsSpacingAfterEmojiAndComposedUnicode() {
        let emoji = "😀"
        let emojiResult = MailSearchTextInsertion.apply(
            "from: alex",
            to: emoji,
            selectedRange: NSRange(location: emoji.utf16.count, length: 0)
        )
        XCTAssertEqual(emojiResult.text, "😀 from: alex ")
        XCTAssertEqual(emojiResult.selectedRange.location, emojiResult.text.utf16.count)

        let composed = "e\u{301}"
        let composedResult = MailSearchTextInsertion.apply(
            "from: alex",
            to: composed,
            selectedRange: NSRange(location: composed.utf16.count, length: 0)
        )
        XCTAssertEqual(composedResult.text, "e\u{301} from: alex ")
        XCTAssertEqual(composedResult.selectedRange.location, composedResult.text.utf16.count)
    }

    func testMailSearchInsertionHandlesStartAndEndPositions() {
        let atStart = MailSearchTextInsertion.apply(
            "from: alex",
            to: "hello",
            selectedRange: NSRange(location: 0, length: 0)
        )
        XCTAssertEqual(atStart.text, "from: alex hello")
        XCTAssertEqual(atStart.selectedRange, NSRange(location: 11, length: 0))

        let atEnd = MailSearchTextInsertion.apply(
            "from: alex",
            to: "hello",
            selectedRange: NSRange(location: 5, length: 0)
        )
        XCTAssertEqual(atEnd.text, "hello from: alex ")
        XCTAssertEqual(atEnd.selectedRange.location, atEnd.text.utf16.count)
    }

    func testMailSearchInsertionReplacesTheSelectedRange() {
        let result = MailSearchTextInsertion.apply(
            "from: alex",
            to: "hello world",
            selectedRange: NSRange(location: 6, length: 5)
        )

        XCTAssertEqual(result.text, "hello from: alex ")
        XCTAssertEqual(result.selectedRange.location, result.text.utf16.count)
        XCTAssertEqual(result.selectedRange.length, 0)
    }

    func testMailSearchSuggestionReplacementUsesValidatedUTF16SourceRange() {
        let source = "😀 from:al project"
        let replacement = MailSearchTextRange(
            location: ("😀 from:" as NSString).length,
            length: ("al" as NSString).length
        )

        let result = MailSearchTextInsertion.apply(
            "alex@example.com",
            to: source,
            selectedRange: NSRange(location: 0, length: 0),
            replacementRange: replacement
        )

        XCTAssertEqual(result.text, "😀 from:alex@example.com project")
        XCTAssertEqual(
            result.selectedRange,
            NSRange(location: ("😀 from:alex@example.com " as NSString).length, length: 0)
        )
    }

    func testMailSearchSuggestionApplicationPreservesQuotedAndGroupedDelimiters() throws {
        let cases: [(query: String, selected: String, insertion: String, expected: String)] = [
            (
                query: #"from:"al" project"#,
                selected: "al",
                insertion: "alice@example.com",
                expected: #"from:"alice@example.com" project"#
            ),
            (
                query: "from:(alice OR bo)",
                selected: "bo",
                insertion: "bob@example.com",
                expected: "from:(alice OR bob@example.com)"
            ),
        ]

        for value in cases {
            let selectedRange = (value.query as NSString).range(of: value.selected)
            let context = try XCTUnwrap(
                TestCoreGrammar.searchQueryParser().suggestionContext(
                    in: value.query,
                    selection: .init(
                        location: selectedRange.location + selectedRange.length,
                        length: 0
                    )
                ),
                value.query
            )
            let result = MailSearchTextInsertion.apply(
                value.insertion,
                to: value.query,
                selectedRange: NSRange(location: 0, length: 0),
                replacementRange: context.replacementRange
            )

            XCTAssertEqual(result.text, value.expected, value.query)
            XCTAssertEqual(
                result.selectedRange,
                NSRange(
                    location: context.replacementRange.location + value.insertion.utf16.count,
                    length: 0
                ),
                value.query
            )
        }
    }

    func testMailSearchTokenRemovalCollapsesAdjacentWhitespace() {
        let result = MailSearchTextInsertion.apply(
            "",
            to: "project from:alex next",
            selectedRange: NSRange(location: 0, length: 0),
            replacementRange: .init(location: 8, length: 9)
        )

        XCTAssertEqual(result.text, "project next")
        XCTAssertEqual(result.selectedRange, NSRange(location: 8, length: 0))
    }

    func testMailSearchTokenRemovalNormalizesAllOuterSeparatorsOnly() {
        let cases: [(String, String, String)] = [
            ("   from:alex   project", "from:alex", "project"),
            ("project   from:alex   ", "from:alex", "project"),
            ("project   from:alex \t  next", "from:alex", "project next"),
            (#"subject:"Quarterly  Review"   from:alex"#, "from:alex", #"subject:"Quarterly  Review""#),
        ]

        for (source, token, expected) in cases {
            let tokenRange = (source as NSString).range(of: token)
            let result = MailSearchTextInsertion.apply(
                "",
                to: source,
                selectedRange: NSRange(location: 0, length: 0),
                replacementRange: .init(location: tokenRange.location, length: tokenRange.length)
            )

            XCTAssertEqual(result.text, expected, source)
        }
    }

    func testMailSearchScopeAccessibilityIncludesConfiguredAccountAndMailboxNames() {
        let account = MailSearchAccount(
            id: AccountID("work"),
            displayName: "Work",
            email: "me@work.example"
        )
        let mailbox = MailSearchMailbox(
            id: MailboxID("projects"),
            accountID: account.id,
            displayName: "Project Archive"
        )

        XCTAssertEqual(
            MailSearchPresentation.scopeAccessibilityValue(
                .init(accountIDs: [account.id], mailboxIDs: [mailbox.id]),
                accounts: [account],
                mailboxes: [mailbox]
            ),
            "Accounts Work; mailboxes Work — Project Archive"
        )
        XCTAssertEqual(
            MailSearchPresentation.scopeAccessibilityValue(
                .init(mailboxIDs: [mailbox.id]),
                accounts: [account],
                mailboxes: [mailbox]
            ),
            "Mailboxes Work — Project Archive"
        )
        XCTAssertEqual(
            MailSearchPresentation.scopeAccessibilityValue(
                .init(),
                accounts: [account],
                mailboxes: [mailbox]
            ),
            "All accounts and mailboxes"
        )
        XCTAssertEqual(
            MailSearchPresentation.mailboxAccessibilityLabel(
                mailbox,
                accounts: [account]
            ),
            "Search mailbox Project Archive, Work account"
        )
    }

    func testMailSearchEffectiveScopeHidesAccountOnlyWhenExactlyOneAccountIsProven() {
        let work = AccountID("work")
        let personal = AccountID("personal")
        let workInbox = MailSearchMailbox(
            id: MailboxID("work-inbox"),
            accountID: work,
            displayName: "Inbox"
        )
        let workArchive = MailSearchMailbox(
            id: MailboxID("work-archive"),
            accountID: work,
            displayName: "Archive"
        )
        let personalInbox = MailSearchMailbox(
            id: MailboxID("personal-inbox"),
            accountID: personal,
            displayName: "Inbox"
        )
        let mailboxes = [workInbox, workArchive, personalInbox]
        let cases: [(String, MailSearchSelectionScope, Bool)] = [
            ("all accounts", .init(), false),
            ("one account", .init(accountIDs: [work]), true),
            ("multiple accounts", .init(accountIDs: [work, personal]), false),
            ("one mailbox", .init(mailboxIDs: [workInbox.id]), true),
            ("same-account mailboxes", .init(mailboxIDs: [workInbox.id, workArchive.id]), true),
            ("cross-account mailboxes", .init(mailboxIDs: [workInbox.id, personalInbox.id]), false),
            ("mixed same account", .init(accountIDs: [work], mailboxIDs: [workInbox.id]), true),
            ("mixed cross account", .init(accountIDs: [work], mailboxIDs: [personalInbox.id]), false),
            ("unknown mailbox owner", .init(mailboxIDs: [MailboxID("missing")]), false),
        ]

        for (name, scope, expected) in cases {
            XCTAssertEqual(
                MailSearchEffectiveScope.isExactlyOneAccount(scope, mailboxes: mailboxes),
                expected,
                name
            )
        }
    }

    func testMailSearchDuplicateMailboxNamesAreQualifiedAcrossAccounts() {
        let work = MailSearchAccount(
            id: AccountID("work"),
            displayName: "Work",
            email: "me@work.example"
        )
        let personal = MailSearchAccount(
            id: AccountID("personal"),
            displayName: "Personal",
            email: "me@personal.example"
        )
        let workInbox = MailSearchMailbox(
            id: MailboxID("work-inbox"),
            accountID: work.id,
            displayName: "Inbox"
        )
        let personalInbox = MailSearchMailbox(
            id: MailboxID("personal-inbox"),
            accountID: personal.id,
            displayName: "Inbox"
        )
        let accounts = [work, personal]
        let mailboxes = [workInbox, personalInbox]

        XCTAssertEqual(
            MailSearchPresentation.mailboxDisplayLabel(workInbox, accounts: accounts),
            "Work — Inbox"
        )
        XCTAssertEqual(
            MailSearchPresentation.mailboxDisplayLabel(personalInbox, accounts: accounts),
            "Personal — Inbox"
        )
        XCTAssertEqual(
            MailSearchPresentation.scopeAccessibilityValue(
                .init(mailboxIDs: [workInbox.id, personalInbox.id]),
                accounts: accounts,
                mailboxes: mailboxes
            ),
            "Mailboxes Personal — Inbox, Work — Inbox"
        )
        XCTAssertEqual(
            MailSearchPresentation.scopeAccessibilityValue(
                .init(accountIDs: [work.id], mailboxIDs: [personalInbox.id]),
                accounts: accounts,
                mailboxes: mailboxes
            ),
            "Accounts Work; mailboxes Personal — Inbox"
        )
    }

    func testMailSearchScopeSelectionSelectsAndDeselectsMultipleMailboxes() {
        let inbox = MailboxID("inbox")
        let archive = MailboxID("archive")
        var scope = MailSearchSelectionScope()

        scope = MailSearchScopeSelection.togglingMailbox(inbox, in: scope)
        scope = MailSearchScopeSelection.togglingMailbox(archive, in: scope)
        XCTAssertEqual(scope.mailboxIDs, [archive, inbox])
        XCTAssertFalse(MailSearchScopeSelection.isAll(scope))

        scope = MailSearchScopeSelection.togglingMailbox(inbox, in: scope)
        XCTAssertEqual(scope.mailboxIDs, [archive])
    }

    func testMailSearchScopeSelectionPreservesMixedAccountAndMailboxSelections() {
        let account = AccountID("work")
        let mailbox = MailboxID("projects")
        var scope = MailSearchSelectionScope(mailboxIDs: [mailbox])

        scope = MailSearchScopeSelection.togglingAccount(account, in: scope)
        XCTAssertEqual(scope.accountIDs, [account])
        XCTAssertEqual(scope.mailboxIDs, [mailbox])

        scope = MailSearchScopeSelection.togglingAccount(account, in: scope)
        XCTAssertTrue(scope.accountIDs.isEmpty)
        XCTAssertEqual(scope.mailboxIDs, [mailbox])
        XCTAssertFalse(MailSearchScopeSelection.isAll(scope))
    }

    func testMailSearchScopeSelectionAllResetClearsAccountsAndMailboxes() {
        let scope = MailSearchSelectionScope(
            accountIDs: [AccountID("work")],
            mailboxIDs: [MailboxID("projects")]
        )

        let reset = MailSearchScopeSelection.reset(scope)

        XCTAssertTrue(reset.accountIDs.isEmpty)
        XCTAssertTrue(reset.mailboxIDs.isEmpty)
        XCTAssertTrue(MailSearchScopeSelection.isAll(reset))
    }

    func testMailSearchPresentationSplitsValidatedUTF16HighlightsIntoPlainRuns() throws {
        let text = "👩‍💻 <script>alert(1)</script> Project"
        let projectRange = (text as NSString).range(of: "Project")
        let snippet = try MailSearchSnippet(
            text: text,
            highlights: [.init(location: projectRange.location, length: projectRange.length)]
        )

        XCTAssertEqual(MailSearchPresentation.highlightedRuns(for: snippet), [
            MailSearchTextRun(text: "👩‍💻 <script>alert(1)</script> ", isHighlighted: false),
            MailSearchTextRun(text: "Project", isHighlighted: true),
        ])
    }

    func testConversationAccessibilitySummaryIncludesEveryVisibleRowField() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.locale = Locale(identifier: "en_US_POSIX")
        calendar.timeZone = try XCTUnwrap(TimeZone(secondsFromGMT: 0))
        let latestActivity = try XCTUnwrap(calendar.date(from: DateComponents(
            year: 2024,
            month: 7,
            day: 3
        )))
        let hit = MailSearchHit.conversation(.init(
            stableID: "thread:fixture",
            threadID: ThreadID("fixture"),
            accountID: AccountID("account"),
            bestMatchingMessageID: MessageID("best"),
            subject: "Project",
            participants: ["Alex", "Max"],
            latestActivity: latestActivity,
            snippet: try MailSearchSnippet(text: "Project timeline is attached.", highlights: []),
            matchingMessageCount: 2,
            totalMessageCount: 3,
            unreadMessageCount: 1,
            hasAttachments: true,
            hasDocuments: false
        ))

        let accessibility = MailSearchPresentation.resultAccessibility(
            for: hit,
            showsAccount: true,
            accountDisplayNames: [AccountID("account"): "Personal"],
            mailboxDisplayNames: [:],
            calendar: calendar,
            locale: Locale(identifier: "en_US_POSIX")
        )

        XCTAssertEqual(accessibility.label, "Project")
        XCTAssertEqual(
            accessibility.value,
            "Alex and Max, latest activity Jul 3, 2024, 2 matching messages, 3 total messages, 1 unread, has attachments, account Personal, snippet Project timeline is attached."
        )
    }

    func testMessageAccessibilitySummaryIncludesEveryVisibleRowField() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.locale = Locale(identifier: "en_US_POSIX")
        calendar.timeZone = try XCTUnwrap(TimeZone(secondsFromGMT: 0))
        let sentAt = try XCTUnwrap(calendar.date(from: DateComponents(
            year: 2024,
            month: 7,
            day: 3
        )))
        let hit = MailSearchHit.message(.init(
            stableID: "message:fixture",
            messageID: MessageID("fixture"),
            threadID: ThreadID("thread"),
            accountID: AccountID("account"),
            sender: EmailAddress("alex@example.com"),
            senderDisplayName: "Alex",
            recipients: [EmailAddress("max@example.com"), EmailAddress("me@example.com")],
            subject: "Project",
            sentAt: sentAt,
            snippet: try MailSearchSnippet(text: "Project timeline is attached.", highlights: []),
            isUnread: true,
            isFlagged: true,
            isDelegated: false,
            mailboxIDs: [MailboxID("inbox"), MailboxID("projects")],
            hasAttachments: true,
            hasDocuments: true
        ))

        let accessibility = MailSearchPresentation.resultAccessibility(
            for: hit,
            showsAccount: true,
            accountDisplayNames: [AccountID("account"): "Personal"],
            mailboxDisplayNames: [
                MailboxID("inbox"): "Inbox",
                MailboxID("projects"): "Project Archive",
            ],
            calendar: calendar,
            locale: Locale(identifier: "en_US_POSIX")
        )

        XCTAssertEqual(accessibility.label, "Project")
        XCTAssertEqual(
            accessibility.value,
            "Alex, to max@example.com and me@example.com, sent Jul 3, 2024, mailboxes Inbox and Project Archive, unread, flagged, has attachments, has documents, account Personal, snippet Project timeline is attached."
        )
    }

    func testMailSearchSuggestionSectionsUseCanonicalCategoryOrder() {
        let item = MailSearchSuggestionItem(
            id: "fixture",
            title: "Fixture",
            detail: "Fixture",
            insertion: "fixture",
            replacementRange: nil
        )
        let unordered = [
            MailSearchSuggestionSection(kind: .filters, items: [item]),
            MailSearchSuggestionSection(kind: .recent, items: [item]),
            MailSearchSuggestionSection(kind: .fields, items: [item]),
            MailSearchSuggestionSection(kind: .people, items: [item]),
        ]

        XCTAssertEqual(
            MailSearchSuggestions.orderedSections(unordered).map(\.kind),
            [.recent, .people, .fields, .filters]
        )
    }

    func testReturnAppliesOnlyAnExplicitlySelectedSearchSuggestion() {
        let contact = MailSearchSuggestionItem(
            id: "contact", title: "Post CH Ltd", detail: "notifications@post.ch",
            insertion: "participants:notifications@post.ch", replacementRange: nil
        )
        let sections = [MailSearchSuggestionSection(kind: .people, items: [contact])]

        XCTAssertNil(MailSearchPresentation.suggestionForReturn(
            sections: sections, selectedID: nil, isVisible: true
        ))
        XCTAssertEqual(MailSearchPresentation.suggestionForReturn(
            sections: sections, selectedID: "contact", isVisible: true
        ), contact)
        XCTAssertNil(MailSearchPresentation.suggestionForReturn(
            sections: sections, selectedID: "contact", isVisible: false
        ))

        let hit = MailSearchViewModel.designResults().rows.first
        XCTAssertEqual(MailSearchPresentation.actionForReturn(
            sections: sections, selectedID: nil, isVisible: true,
            hit: hit, origin: .queryField
        ), .submitSearch)
        XCTAssertEqual(MailSearchPresentation.actionForReturn(
            sections: sections, selectedID: "contact", isVisible: true,
            hit: hit, origin: .queryField
        ), .applySuggestion(contact))
    }

    /// The field's chips for `query` by the core grammar, as the search view model makes them.
    private static func coreEditableTokens(in query: String) -> [MailSearchEditableToken] {
        MailSearchPresentation.editableTokens(
            in: query, presentationTokens: TestCoreGrammar.searchQueryParser().presentationTokens(in: query) ?? []
        )
    }

    func testMailSearchEditableFilterTokensPreserveCanonicalSourceRanges() {
        let query = "😀 from:\"Alex Rivera\" is:unread project"

        XCTAssertEqual(Self.coreEditableTokens(in: query), [
            MailSearchEditableToken(
                text: "from:\"Alex Rivera\"",
                sourceRange: .init(location: 3, length: 18)
            ),
            MailSearchEditableToken(
                text: "is:unread",
                sourceRange: .init(location: 22, length: 9)
            ),
        ])
    }

    func testMailSearchEditableFilterTokensIncludeCompleteGroupedFieldExpression() {
        let query = "from:(alice OR bob) has:attachment"

        XCTAssertEqual(Self.coreEditableTokens(in: query), [
            MailSearchEditableToken(
                text: "from:(alice OR bob)",
                sourceRange: .init(location: 0, length: 19)
            ),
            MailSearchEditableToken(
                text: "has:attachment",
                sourceRange: .init(location: 20, length: 14)
            ),
        ])
    }

    func testMailSearchAskMailAndRetainedLoadingPlacementIsStateSpecific() {
        XCTAssertTrue(MailSearchPresentation.showsAskMail(in: .initial))
        XCTAssertTrue(MailSearchPresentation.showsAskMail(in: .empty))
        XCTAssertFalse(MailSearchPresentation.showsAskMail(in: .suggesting))
        XCTAssertTrue(MailSearchPresentation.showsAskMail(in: .results(hasMore: false)))
        XCTAssertFalse(MailSearchPresentation.showsAskMail(in: .searching(retainingResults: true)))

        XCTAssertTrue(
            MailSearchPresentation.showsRetainedLoading(
                in: .searching(retainingResults: true)
            )
        )
        XCTAssertFalse(
            MailSearchPresentation.showsRetainedLoading(
                in: .searching(retainingResults: false)
            )
        )
    }

    func testMailSearchExamplesComeFromCanonicalFieldRegistry() {
        XCTAssertEqual(
            MailSearchPresentation.examples.map(\.insertion),
            MailSearchFieldRegistry.all.compactMap { $0.examples.first }
        )
    }

    func testMailSearchSuggestionNavigatorWrapsArrowAndTabMovement() {
        let ids = ["recent", "person", "field"]

        XCTAssertEqual(MailSearchSuggestionNavigator.move(from: nil, command: .down, ids: ids), "recent")
        XCTAssertEqual(MailSearchSuggestionNavigator.move(from: "field", command: .cycleForward, ids: ids), "recent")
        XCTAssertEqual(MailSearchSuggestionNavigator.move(from: nil, command: .up, ids: ids), "field")
        XCTAssertEqual(MailSearchSuggestionNavigator.move(from: "recent", command: .cycleBackward, ids: ids), "field")
    }

    #if os(macOS)
    func testMailSearchTextFieldReportsComposedUTF16SelectionChanges() {
        let query = "😀 from:e\u{301}"
        var reported: MailSearchTextRange?
        let textField = MailSearchTextField(
            text: .constant(query),
            focusGeneration: 0,
            insertionRequest: nil,
            onSubmit: {},
            onSelectionChange: { reported = $0 }
        )
        let coordinator = textField.makeCoordinator()
        let decomposedRange = (query as NSString).range(of: "e\u{301}")

        coordinator.reportSelection(
            NSRange(location: decomposedRange.location + 1, length: 0),
            in: query
        )

        XCTAssertEqual(
            reported,
            .init(location: decomposedRange.location, length: decomposedRange.length)
        )
    }

    func testMailSearchTextFieldCoordinatorRoutesSuggestionKeyboardCommandsWithoutMutatingText() {
        var query = "project"
        var commands: [MailSearchKeyboardCommand] = []
        var submitCount = 0
        let textField = MailSearchTextField(
            text: Binding(get: { query }, set: { query = $0 }),
            focusGeneration: 0,
            insertionRequest: nil,
            onSubmit: { submitCount += 1 },
            onCommand: {
                commands.append($0)
                return true
            }
        )
        let coordinator = textField.makeCoordinator()
        let editor = NSTextView()
        editor.string = query

        XCTAssertTrue(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.moveDown(_:))
            )
        )
        XCTAssertTrue(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.moveUp(_:))
            )
        )
        XCTAssertTrue(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.insertTab(_:))
            )
        )
        XCTAssertTrue(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.insertBacktab(_:))
            )
        )
        XCTAssertTrue(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.cancelOperation(_:))
            )
        )
        coordinator.submit()

        XCTAssertEqual(commands, [.down, .up, .cycleForward, .cycleBackward, .dismiss])
        XCTAssertEqual(query, "project")
        XCTAssertEqual(editor.string, "project")
        XCTAssertEqual(submitCount, 1)

        coordinator.parent = MailSearchTextField(
            text: Binding(get: { query }, set: { query = $0 }),
            focusGeneration: 0,
            insertionRequest: nil,
            onSubmit: {},
            onCommand: { _ in false }
        )
        XCTAssertFalse(
            coordinator.control(
                NSTextField(),
                textView: editor,
                doCommandBy: #selector(NSResponder.moveDown(_:))
            )
        )
    }
    #endif


    func testMailSearchTipsMatchSupportedReferenceOperators() {
        XCTAssertEqual(
            MailSearchTip.reference.map(\.insertion),
            MailSearchFieldRegistry.all.compactMap { $0.examples.first }
        )
    }

    func testMailSearchReferenceDateTipParsesAcrossProductionLocales() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        let now = calendar.date(
            from: DateComponents(year: 2026, month: 7, day: 19)
        )!
        let expectedDate = calendar.date(
            from: DateComponents(year: 2026, month: 7, day: 2)
        )!
        let referenceTip = try XCTUnwrap(
            MailSearchTip.reference.first { $0.insertion == "after:2026-07-01" }
        )

        let zone = calendar.timeZone
        let expression = try TestCoreGrammar.searchQueryParser(
            now: { now }, timeZone: { zone }
        ).parse(referenceTip.insertion).expression

        XCTAssertEqual(expression, .date(.init(lowerBound: expectedDate, upperBound: nil)))
    }

    @MainActor
    func testMailSearchWorkspaceConstructsAllStates() {
        XCTAssertEqual(MailSearchViewModel.designPreviews.map(\.state), [
            .initial,
            .suggesting,
            .results(hasMore: false),
            .results(hasMore: false),
            .searching(retainingResults: true),
            .empty,
            .invalid("Check the search query and try again."),
            .rebuilding,
            .unavailable,
        ])
        for preview in MailSearchViewModel.designPreviews {
            evaluate(MailSearchWorkspace(
                viewModel: preview,
                close: {},
                openResult: { _ in },
                askMail: {}
            ))
        }
    }

    func testSenderIdentityUsesLocalBrandingAndStableFallback() {
        let homegate = MailSenderIdentity(sender: "noreply@notifications.homegate.ch")
        XCTAssertEqual(homegate.displayName, "Homegate")
        XCTAssertEqual(homegate.brand, .homegate)
        XCTAssertEqual(homegate.brand.symbol, "house.fill")

        let first = MailSenderIdentity(sender: "updates@unknown-service.example")
        let second = MailSenderIdentity(sender: "updates@unknown-service.example")
        XCTAssertEqual(first, second)
        XCTAssertEqual(first.displayName, "Updates")
        XCTAssertGreaterThanOrEqual(first.paletteIndex, 0)
    }

    func testSenderIdentityPrefersPersistedDisplayName() {
        let identity = MailSenderIdentity(sender: "noreply@notifications.homegate.ch", displayName: "Homegate Notifications")

        XCTAssertEqual(identity.displayName, "Homegate Notifications")
    }

    func testRootViewHasBodyForSetupAndEveryVisibleDestination() {
        let destinations = PlainpostDestination.mailboxDestinations + PlainpostDestination.utilityDestinations

        evaluate(
            PlainpostRootView(
                viewModel: inbox(requiresAccountSetup: true),
                accountSetup: accountSetup(status: .idle),
                initialDestination: .settings,
                initialSettingsSection: .accounts
            )
        )

        for destination in destinations {
            evaluate(
                PlainpostRootView(
                    viewModel: inbox(requiresAccountSetup: false),
                    accountSetup: accountSetup(status: .connected(accountID: "acc_preview")),
                    approvalQueue: .preview(),
                    composer: .preview(),
                    auditLog: .preview(),
                    commandCenter: .preview(),
                    aiAssistant: .preview(),
                    aiProviderSettings: .preview(),
                    inboxMailActions: .preview(),
                    initialDestination: destination
                )
            )
        }

        XCTAssertEqual(destinations.count, 9)
    }

    func testMessageToolbarSelectionRequiresOpenMessageInCurrentMailbox() throws {
        let viewModel = InboxViewModel.designPreview()
        let openMessageID = try XCTUnwrap(viewModel.rows(for: .smartInbox).first?.id)
        func actionable(_ id: String?, in destination: PlainpostDestination = .smartInbox, readerIsOpen: Bool = false) -> String? {
            PlainpostRootView.actionableMessageID(
                in: viewModel, selectedDestination: destination, selectedMessageID: id, readerIsOpen: readerIsOpen
            )
        }

        XCTAssertNil(actionable(nil))
        XCTAssertEqual(actionable(openMessageID), openMessageID)
        XCTAssertNil(actionable("missing-message"))
        XCTAssertNil(actionable("missing-message", readerIsOpen: true), "the reader doesn't show it either")
        XCTAssertNil(actionable(openMessageID, in: .approvalQueue))
    }

    /// Moving the sender to another split takes the conversation off the list; it stays open
    /// in the reader, and its header actions stay with it.
    func testOpenConversationNoLongerListedKeepsItsActions() throws {
        let preview = InboxViewModel.designPreview()
        let shown = try XCTUnwrap(preview.rows(for: .smartInbox).first)
        let thread = ThreadDetailModel(
            subject: shown.subject, participants: [], summaryStatus: "Not summarized", actionItems: [], availableActions: [],
            messages: [ThreadMessageModel(id: shown.id, sender: shown.sender, dateLabel: "Now", body: .plainText("Hi"))]
        )
        let viewModel = InboxViewModel(
            chrome: preview.chrome, sidebarItems: preview.sidebarItems, classicRows: [],
            selectedThread: thread, aiIndexStatus: preview.aiIndexStatus
        )
        XCTAssertFalse(viewModel.rows(for: .smartInbox).contains { $0.id == shown.id })

        XCTAssertEqual(
            PlainpostRootView.actionableMessageID(
                in: viewModel, selectedDestination: .smartInbox, selectedMessageID: shown.id, readerIsOpen: true
            ),
            shown.id
        )
        XCTAssertNil(
            PlainpostRootView.actionableMessageID(
                in: viewModel, selectedDestination: .smartInbox, selectedMessageID: shown.id, readerIsOpen: false
            ),
            "on the list, a row no longer listed has no actions"
        )
    }

    func testRootViewConstructsDedicatedMailSearchWorkspace() {
        evaluate(
            PlainpostRootView(
                viewModel: inbox(requiresAccountSetup: false),
                accountSetup: accountSetup(status: .connected(accountID: "acc_preview")),
                mailSearch: .designTips(),
                showsSearch: true
            )
        )
    }

#if os(macOS)
    func testHostedRootKeepsActivityPersistentAcrossSmartInboxAndSettings() throws {
        let job = rerunJob(
            state: .running,
            progress: PlainpostOperationProgress(
                current: 123_456,
                total: 777_777,
                phase: "classifying",
                label: "Smart Inbox"
            )
        )
        // The activity sits at the foot of the folder drawer, which shows in the window while pinned.
        UserDefaults.standard.set(true, forKey: MailShellLayout.drawerPinnedKey)
        defer { UserDefaults.standard.removeObject(forKey: MailShellLayout.drawerPinnedKey) }
        for destination in [PlainpostDestination.smartInbox, .settings] {
            let hosted = hostRoot(
                PlainpostRootView(
                    viewModel: inbox(requiresAccountSetup: false),
                    accountSetup: accountSetup(status: .connected(accountID: "acc_preview")),
                    initialDestination: destination,
                    smartInboxActivityJob: { job }
                )
            )

            _ = try XCTUnwrap(
                descendants(of: hosted.hostingView)
                    .compactMap { $0 as? NSProgressIndicator }
                    .first,
                "Missing Activity progress in shipped root for \(destination)"
            )
            let control = try XCTUnwrap(
                descendants(of: hosted.hostingView).first {
                    $0.accessibilityIdentifier() == "smart-inbox-activity-control"
                },
                "Missing Activity control in shipped root for \(destination)"
            )
            XCTAssertEqual(control.accessibilityIdentifier(), "smart-inbox-activity-control")
        }
    }

    func testHostedSidebarKeepsBothCountsAndControlInsideMinimumWidth() throws {
        let job = rerunJob(
            state: .running,
            progress: PlainpostOperationProgress(
                current: 123_456,
                total: 777_777,
                phase: "classifying",
                label: "Smart Inbox"
            )
        )
        let presentation = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: job,
                locale: Locale(identifier: "en_US_POSIX")
            )
        )
        let compactDetail = try XCTUnwrap(presentation.compactDetail)
        let hosted = hostFixedWidth(
            PlainpostSidebar(
                selection: .constant(.smartInbox),
                viewModel: inbox(requiresAccountSetup: false),
                smartInboxActivity: presentation,
                smartInboxActivityActionInFlight: false,
                smartInboxActivityActionMessage: nil,
                pauseSmartInbox: { _ in },
                resumeSmartInbox: { _ in }
            ),
            width: 190
        )
        _ = try XCTUnwrap(
            descendants(of: hosted.hostingView)
                .compactMap { $0 as? NSProgressIndicator }
                .first
        )
        XCTAssertEqual(hosted.containerView.bounds.width, 190, accuracy: 0.01)
        XCTAssertEqual(hosted.hostingView.bounds.width, 190, accuracy: 0.01)

        let control = try XCTUnwrap(
            descendants(of: hosted.hostingView).first {
                $0.accessibilityIdentifier() == "smart-inbox-activity-control"
            }
        )
        let controlFrameInSidebar = hosted.hostingView.convert(control.bounds, from: control)
        let compactDetailSlotWidth: CGFloat = 190 - (14 * 2) - 22 - 10 - 10 - 28
        let compactWidthAtMinimumScale = (compactDetail as NSString).size(
            withAttributes: [.font: NSFont.systemFont(ofSize: NSFont.smallSystemFontSize)]
        ).width * SmartInboxActivitySection.detailMinimumScaleFactor
        XCTAssertGreaterThanOrEqual(controlFrameInSidebar.minX, 190 - 14 - 28)
        XCTAssertLessThanOrEqual(controlFrameInSidebar.maxX, 190 - 14 + 1)
        XCTAssertEqual(compactDetailSlotWidth, 92)
        XCTAssertEqual(SmartInboxActivitySection.detailMinimumScaleFactor, 0.84)
        XCTAssertLessThanOrEqual(compactWidthAtMinimumScale, compactDetailSlotWidth)
        XCTAssertTrue(compactDetail.contains("123,456"))
        XCTAssertTrue(compactDetail.contains("777,777"))
    }

    func testHostedRootRemovesActivitySectionWhenIdle() {
        let hosted = hostRoot(
            PlainpostRootView(
                viewModel: inbox(requiresAccountSetup: false),
                accountSetup: accountSetup(status: .connected(accountID: "acc_preview")),
                initialDestination: .settings,
                smartInboxActivityJob: { nil }
            )
        )
        XCTAssertTrue(
            descendants(of: hosted.sidebarView)
                .compactMap { $0 as? NSProgressIndicator }
                .isEmpty
        )
    }
#endif

    @MainActor
    func testInboxSnapshotRefreshesProviderOnlyWhenExplicitlyRequested() async {
        var providerCallCount = 0
        let initialModel = inbox(requiresAccountSetup: false)
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: initialModel,
            provider: { _ in
                providerCallCount += 1
                return self.inbox(requiresAccountSetup: false)
            }
        )

        XCTAssertEqual(snapshot.model.classicRows, initialModel.classicRows)
        XCTAssertEqual(providerCallCount, 0)

        await snapshot.refresh(selectedMessageID: "msg_alice")

        XCTAssertEqual(providerCallCount, 1)
    }

    @MainActor
    func testInboxSnapshotRefreshKeepsThePendingDeleteOverlay() async {
        let overlay = OptimisticMailboxOverlay(rowID: "msg_1", action: .delete)
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: inbox(rows: [unreadRow(id: "msg_1")]),
            provider: { _ in self.inbox(rows: [self.unreadRow(id: "msg_1")]) },
            projector: { OptimisticMailboxProjection.project($0, overlays: ["msg_1": overlay]) }
        )

        await snapshot.refresh(selectedMessageID: "msg_1")

        XCTAssertTrue(snapshot.model.classicRows.isEmpty)
    }

    @MainActor
    func testMailboxReadFailureKeepsCachedRowsUntilExplicitRetrySucceeds() async {
        let cached = inbox(rows: [unreadRow(id: "cached")])
        var fails = true
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: cached,
            provider: { _ in
                fails
                    ? InboxViewModel.loading(requiresAccountSetup: false)
                        .withMailboxLoadFailure("Mail could not be loaded. Retry.")
                    : cached
            }
        )

        await snapshot.refresh(selectedMessageID: "cached")
        XCTAssertEqual(snapshot.model.classicRows.map(\.id), ["cached"])
        XCTAssertEqual(snapshot.model.mailboxLoadFailure, "Mail could not be loaded. Retry.")

        fails = false
        await snapshot.refresh(selectedMessageID: "cached")
        XCTAssertEqual(snapshot.model.classicRows.map(\.id), ["cached"])
        XCTAssertNil(snapshot.model.mailboxLoadFailure)
    }

    func testSentSyncControlsUseSelectedAccountMailboxPath() {
        let account = Account(
            id: AccountID("custom-sent"),
            displayName: "Work",
            email: EmailAddress("work@example.com"),
            sentMailbox: "Sent Items",
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )

        XCTAssertEqual(PlainpostRootView.mailboxSyncPath(for: .sent, account: account, archivePath: nil), "Sent Items")
        XCTAssertEqual(PlainpostRootView.mailboxSyncPath(for: .archive, account: account, archivePath: "Archive"), "Archive")
        // Gmail's archive is All Mail, as the folder directory resolves it.
        let gmail = [("INBOX", nil), ("[Gmail]/All Mail", "\\All"), ("[Gmail]/Sent Mail", "\\Sent")].map { path, use in
            Mailbox(id: MailboxID(path), accountID: account.id, name: path, path: path, specialUse: use)
        }
        let sections = MailboxDirectoryModel.sections(accounts: [account], mailboxes: gmail, unreadCounts: [:])
        XCTAssertEqual(PlainpostRootView.mailboxSyncPath(
            for: .archive, account: account,
            archivePath: MailboxDirectoryModel.archiveMailboxPath(in: sections, forAccount: account.id)
        ), "[Gmail]/All Mail")
    }

    @MainActor
    func testMailboxFailureDoesNotShowPreviousMessageUnderNewSelection() async {
        let base = inbox(rows: [unreadRow(id: "message-a"), unreadRow(id: "message-b")])
        let cached = InboxViewModel(
            chrome: base.chrome,
            sidebarItems: base.sidebarItems,
            classicRows: base.classicRows,
            selectedThread: ThreadDetailModel(
                subject: "Message A", participants: [], summaryStatus: "Not summarized",
                actionItems: [], availableActions: ["Reply"],
                messages: [ThreadMessageModel(
                    id: "message-a", sender: "alice@example.com", body: .plainText("A body")
                )]
            ),
            aiIndexStatus: base.aiIndexStatus
        )
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: cached,
            provider: { _ in
                InboxViewModel.loading(requiresAccountSetup: false)
                    .withMailboxLoadFailure("Mail could not be loaded. Retry.")
            }
        )

        await snapshot.refresh(selectedMessageID: "message-a")
        XCTAssertEqual(snapshot.model.selectedThread.messages.map(\.id), ["message-a"])

        await snapshot.refresh(selectedMessageID: "message-b")

        XCTAssertEqual(snapshot.model.classicRows.map(\.id), ["message-a", "message-b"])
        XCTAssertTrue(snapshot.model.selectedThread.messages.isEmpty)
        XCTAssertEqual(snapshot.model.mailboxLoadFailure, "Mail could not be loaded. Retry.")
    }

    @MainActor
    func testDeleteHidesTheRowAndDismissesSelectionBeforeTheHandlerCompletes() async {
        let handler = ControlledInboxMailActionHandler()
        let presentation = MailboxActionPresentationHarness(
            model: inbox(rows: [unreadRow(id: "msg_1")]),
            handler: handler,
            selectedMessageID: "msg_1"
        )

        presentation.perform(.delete, messageID: "msg_1")
        await handler.waitUntilStarted()

        XCTAssertTrue(presentation.snapshot.model.classicRows.isEmpty)
        XCTAssertNil(presentation.selectedMessageID)

        await handler.succeed(.init(messageID: .init("msg_1"), action: .delete, deleted: true))
    }

    @MainActor
    func testInboxSnapshotLoadsOnePageForRepeatedAutomaticFooterAppearances() async {
        let initial = inbox(requiresAccountSetup: false, hasMoreRows: true)
        let loaded = inbox(requiresAccountSetup: false, hasMoreRows: false, mailboxRevision: 1)
        let provider = SuspendedInboxLoadMoreProvider(model: loaded)
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: initial,
            provider: { _ in initial },
            loadMoreProvider: { _ in await provider.load() }
        )

        let first = Task { await snapshot.loadMore(selectedMessageID: nil) }
        await provider.waitForRequestCount(1)
        await snapshot.loadMore(selectedMessageID: nil)

        XCTAssertTrue(snapshot.isLoadingMore)
        let requestCount = await provider.requestCount
        XCTAssertEqual(requestCount, 1)
        await provider.resume()
        _ = await first.result

        XCTAssertFalse(snapshot.isLoadingMore)
        XCTAssertEqual(snapshot.model.mailboxRevision, 1)
        XCTAssertFalse(snapshot.model.hasMoreRows)
    }

    @MainActor
    func testSentSnapshotCanLoadMoreWhenInboxHasNoMoreRows() async {
        let shell = inbox(requiresAccountSetup: false)
        let initial = InboxViewModel(
            chrome: shell.chrome, sidebarItems: shell.sidebarItems,
            classicRows: shell.classicRows,
            sentRows: [unreadRow(id: "sent-one")], selectedThread: shell.selectedThread,
            aiIndexStatus: shell.aiIndexStatus, hasMoreRows: false, hasMoreSentRows: true
        )
        let provider = SuspendedInboxLoadMoreProvider(model: initial)
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: initial, provider: { _ in initial },
            loadMoreProvider: { _ in await provider.load() }
        )

        let request = Task {
            await snapshot.loadMore(selectedMessageID: nil, destination: .sent)
        }
        await provider.waitForRequestCount(1)
        let requestCount = await provider.requestCount
        XCTAssertEqual(requestCount, 1)
        await provider.resume()
        _ = await request.result
    }

    @MainActor
    func testInboxSnapshotDiscardsAnOlderRefreshThatFinishesLast() async {
        let initialModel = inbox(requiresAccountSetup: false)
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: initialModel,
            provider: { selectedMessageID in
                if selectedMessageID == "slow" {
                    try? await Task.sleep(for: .milliseconds(40))
                }
                return InboxViewModel(
                    chrome: initialModel.chrome,
                    sidebarItems: initialModel.sidebarItems,
                    classicRows: initialModel.classicRows,
                    selectedThread: ThreadDetailModel(
                        subject: selectedMessageID ?? "none",
                        participants: [],
                        summaryStatus: "Not summarized",
                        actionItems: [],
                        availableActions: []
                    ),
                    aiIndexStatus: initialModel.aiIndexStatus
                )
            }
        )

        let slowRefresh = Task { await snapshot.refresh(selectedMessageID: "slow") }
        await Task.yield()
        await snapshot.refresh(selectedMessageID: "fast")
        await slowRefresh.value

        XCTAssertEqual(snapshot.model.selectedThread.subject, "fast")
    }

    func testEmailBodyRenderCacheReusesRenderedHTMLUntilTheMessageChanges() {
        var renderCount = 0
        let cache = EmailBodyRenderCache { input in
            renderCount += 1
            return EmailBodyRenderer.render(input)
        }
        let first = EmailBodyInput.html("<p>Hello</p>")

        _ = cache.renderedBody(messageID: "msg_1", input: first)
        _ = cache.renderedBody(messageID: "msg_1", input: first)
        XCTAssertEqual(renderCount, 1)

        _ = cache.renderedBody(messageID: "msg_1", input: .html("<p>Updated</p>"))
        XCTAssertEqual(renderCount, 2)

        cache.retain(messageIDs: [])
        _ = cache.renderedBody(messageID: "msg_1", input: first)
        XCTAssertEqual(renderCount, 3)
    }

    func testDeferredEmailBodyRenderStoreCachesPreparedHTML() async {
        let store = DeferredEmailBodyRenderStore(capacity: 2)
        let input = EmailBodyInput.html("<p>Hello</p><img src=\"https://example.com/a.jpg\">")

        let first = await store.render(messageID: "msg_1", input: input)
        let second = await store.render(messageID: "msg_1", input: input)

        XCTAssertEqual(first, second)
        XCTAssertEqual(second.blockedRemoteImageURLs, ["https://example.com/a.jpg"])
    }

    func testAIProviderSettingsPresentsSearchableTranslationLanguagePicker() {
        let translationSettings = TranslationLanguageSettingsViewModel(
            options: [
                .init(id: "de", localizedName: "German"),
                .init(id: "en", localizedName: "English"),
            ]
        )
        var isLanguagePickerPresented = true

        evaluate(
            SmartInboxSettingsPage(
                settings: .preview(),
                translation: translationSettings,
                maintenance: .preview()
            )
        )
        translationSettings.query = "German"
        evaluate(
            TranslationLanguagePickerPopover(
                viewModel: translationSettings,
                isPresented: Binding(
                    get: { isLanguagePickerPresented },
                    set: { isLanguagePickerPresented = $0 }
                )
            )
        )

        XCTAssertEqual(translationSettings.filteredOptions.map(\.id), ["de"])
        XCTAssertEqual(translationSettings.selectedOption.localizedName, "English")
    }

    func testTranslatedMessagePresentationReplacesOnlyBodyAndKeepsOriginalRemoteImagePolicy() {
        let message = ThreadMessageModel(
            id: "message-translation",
            sender: "sender@example.com",
            senderDisplayName: "Sender",
            dateLabel: "Today",
            body: .html("<p>Original</p><img src=\"https://example.com/original.png\">")
        )
        let translated = RenderedEmailBody(
            kind: .plainText,
            safeText: "Translated body",
            safeHTML: nil,
            blockedRemoteImageURLs: ["https://tracker.example/translated.png"]
        )

        let displayed = ThreadMessageBlock.bodyOnlyReplacement(
            for: message,
            displayedBody: translated
        )

        XCTAssertEqual(displayed.kind, .plainText)
        XCTAssertEqual(displayed.safeText, "Translated body")
        XCTAssertEqual(displayed.blockedRemoteImageURLs, message.blockedRemoteImageURLs)
        XCTAssertEqual(message.senderDisplayName, "Sender")
        XCTAssertEqual(message.dateLabel, "Today")
    }

    func testSettingsWorkspaceHasBodyForEverySectionAndAccountState() {
        for section in PlainpostSettingsSection.allCases {
            let selectedSection = section
            var selection: PlainpostSettingsDestination? = .section(section)
            let accountSetup = accountSetup(status: .connected(accountID: "acc_preview"))
            let maintenance = MailMaintenanceViewModel.preview(accountSetup: accountSetup)
            evaluate(
                SystemSettingsHero(
                    title: section.title,
                    detail: "",
                    systemImage: section.systemImage,
                    tint: section.settingsTint
                )
            )
            let settings = SettingsWorkspace(
                selection: Binding(get: { selection }, set: { selection = $0 }),
                accountSetup: accountSetup,
                aiProviderSettings: .preview(),
                aiIndexStatus: inbox().aiIndexStatus,
                auditLog: .preview(),
                mailRules: .preview(),
                mailLabels: .preview(),
                mailTemplates: .preview(templates: [MailTemplate(id: "tpl_a", name: "Thanks", createdAt: Date(timeIntervalSince1970: 0))]),
                maintenance: maintenance
            )
            XCTAssertTrue(settings.maintenance === maintenance)
            evaluate(settings)
        }
        evaluate(SnippetEditorView(model: .preview(), draft: SnippetDraft(name: "Thanks", bodyMarkdown: "Hi {{recipient.first_name}},")))
        evaluate(SnippetsSettingsPage(model: .preview()))
        #if os(macOS)
        let signatureStoreURL = SQLiteTestFiles.databaseURL("smoke-signatures")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: signatureStoreURL) }
        let signatureStore = try! SQLiteMailStore(path: signatureStoreURL.path)
        try! signatureStore.migrate()
        let signatures = SignaturesViewModel(store: signatureStore, accounts: { [] })
        evaluate(SignaturesSettingsPage(model: signatures))
        evaluate(SignatureEditorView(model: signatures, draft: SignatureDraft(name: "Work", bodyMarkdown: "Sam")))
        #endif

        evaluate(AddAccountSettingsPage(accountSetup: accountSetup(status: .idle), selection: nil))
        evaluate(AccountSettingsPage(accountID: AccountID("preview"), viewModel: .connectedPreview()))
        evaluate(AccountFoldersPage(viewModel: .connectedPreview()))
        evaluate(AccountServerSettingsPage(viewModel: .connectedPreview()))
        let providerSettings = AIProviderSettingsViewModel.preview()
        evaluate(
            SmartInboxSettingsPage(
                settings: providerSettings,
                translation: TranslationLanguageSettingsViewModel(
                    options: [TranslationLanguageOption(id: "en", localizedName: "English")]
                ),
                maintenance: .preview()
            )
        )
        evaluate(SystemSettingsHero(title: "Notifications", detail: "Choose which Plainpost events can interrupt you.", systemImage: "bell", tint: .red))
        // Both apps list the same sections.
        XCTAssertEqual(PlainpostSettingsSection.allCases.count, 11)
        XCTAssertEqual(PlainpostSettingsSection.syncNode.systemImage, "arrow.triangle.2.circlepath")
        XCTAssertEqual(
            PlainpostSettingsSection.allCases.map(\.rawValue),
            ["accounts", "general", "inbox", "ai", "rulesLabels", "signatures", "snippets", "privacy", "syncNode", "calendars", "advanced"]
        )
        #if os(macOS)
        evaluate(GeneralSettingsPage())
        #endif
        XCTAssertEqual(PlainpostSettingsSection.snippets.title, "Snippets")
        XCTAssertEqual(PlainpostSettingsSection.snippets.systemImage, "doc.text")
    }

    func testSyncNodeSettingsWorkspaceAcceptsTheDeviceAccount() {
        var selection: PlainpostSettingsDestination? = .section(.syncNode)
        let accountSetup = accountSetup(status: .connected(accountID: "acc_preview"))

        evaluate(
            SettingsWorkspace(
                selection: Binding(
                    get: { selection },
                    set: { selection = $0 }
                ),
                accountSetup: accountSetup,
                deviceAccount: DeviceAccountModel(),
                aiProviderSettings: .preview(),
                aiIndexStatus: inbox().aiIndexStatus,
                auditLog: .preview(),
                mailRules: .preview(),
                mailLabels: .preview(),
                maintenance: .preview(accountSetup: accountSetup)
            )
        )
    }

    func testCredentialReplacementRendersProviderPasswordControlsAndDisabledState() throws {
        let gmail = Account(
            id: AccountID("acc_gmail"),
            displayName: "Gmail",
            email: EmailAddress("me@gmail.com"),
            imapHost: "imap.gmail.com",
            smtpHost: "smtp.gmail.com"
        )
        let custom = Account(
            id: AccountID("acc_custom"),
            displayName: "Custom",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        let viewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: gmail,
            accounts: [gmail, custom]
        )
        let panel = CredentialReplacementSection(viewModel: viewModel)
        var structure = try credentialReplacementStructure(in: panel)
        XCTAssertEqual(
            structure.fields,
            [
                CredentialFieldStructure(
                    label: "Google App Password",
                    prompt: "Google App Password",
                    accessibilityLabel: "Google App Password",
                    identifier: "credential-replacement-incoming"
                ),
            ],
            "Gmail asks for its one App Password once"
        )
        XCTAssertNil(structure.help, "The password sheet carries no Keychain or App Password help line")
        XCTAssertEqual(
            structure.update,
            CredentialUpdateStructure(
                title: "Update Password",
                identifier: "credential-replacement-update",
                isDisabled: true
            )
        )

        viewModel.imapPassword = "abcd efgh ijkl mno"
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertTrue(structure.update.isDisabled)

        viewModel.imapPassword = "abcd efgh ijkl mnop"
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertFalse(structure.update.isDisabled)
        viewModel.imapPassword = ""

        viewModel.selectAccount(id: custom.id)
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertEqual(
            structure.fields,
            [
                CredentialFieldStructure(
                    label: "Incoming mail password",
                    prompt: "New password",
                    accessibilityLabel: "Incoming mail password",
                    identifier: "credential-replacement-incoming"
                ),
                CredentialFieldStructure(
                    label: "Outgoing mail password",
                    prompt: "New password",
                    accessibilityLabel: "Outgoing mail password",
                    identifier: "credential-replacement-outgoing"
                ),
            ]
        )
        XCTAssertNil(structure.help)
        XCTAssertTrue(structure.update.isDisabled)

        viewModel.imapPassword = "incoming secret"
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertTrue(structure.update.isDisabled)

        viewModel.smtpPassword = "outgoing secret"
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertFalse(structure.update.isDisabled)

        viewModel.selectAccount(id: gmail.id)
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertEqual(structure.fields.map(\.prompt), ["Google App Password"])
    }

    func testCredentialReplacementAsksICloudForItsAppPasswordOnce() throws {
        let icloud = Account(
            id: AccountID("acc_icloud"),
            displayName: "iCloud",
            email: EmailAddress("me@icloud.com"),
            imapHost: "imap.mail.me.com",
            smtpHost: "smtp.mail.me.com"
        )
        let viewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: icloud,
            accounts: [icloud]
        )
        XCTAssertTrue(viewModel.isSelectedAccountICloud)
        let panel = CredentialReplacementSection(viewModel: viewModel)
        var structure = try credentialReplacementStructure(in: panel)
        XCTAssertEqual(
            structure.fields,
            [
                CredentialFieldStructure(
                    label: "App-specific password",
                    prompt: "App-specific password",
                    accessibilityLabel: "App-specific password",
                    identifier: "credential-replacement-incoming"
                ),
            ]
        )
        XCTAssertEqual(structure.update.title, "Update Password")
        XCTAssertTrue(structure.update.isDisabled)

        viewModel.imapPassword = "abcd-efgh-ijkl-mnop"
        structure = try credentialReplacementStructure(in: panel)
        XCTAssertFalse(structure.update.isDisabled)
    }

    /// Gmail signed in with Google: the row offers "Use an App Password…", never Google sign-in again, whether or
    /// not the build has a Google client (SPEC-H §8.1).
    func testGoogleSignInRowOffersOnlyTheAppPassword() {
        let ada = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))
        let client: @MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode = { _, _ in
            GmailAuthorizationCode(code: "c", verifier: "v", redirectURI: "http://127.0.0.1:5000/oauth/mail/google")
        }
        for hasClient in [true, false] {
            let viewModel = AccountSetupViewModel(
                setup: SmokeAccountSetupService(),
                account: ada,
                accounts: [ada],
                googleAuthorization: hasClient ? client : nil,
                accountAuthenticationProvider: { _ in
                    AccountAuthenticationSummary(method: .googleOAuth, state: .ready)
                }
            )
            guard let row = viewModel.selectedAccountSignIn else { XCTFail("no Sign-in row"); continue }
            XCTAssertEqual(row.method, "Signed in with Google")
            XCTAssertEqual(row.buttons.map { $0.title }, ["Use an App Password…"])
            XCTAssertTrue(viewModel.canSwitchSelectedAccountToAppPassword)

            let strings = reflectedViewNodes(in: AccountSignInRow(presentation: row, perform: { _ in }).body)
                .flatMap { reflectedStrings(in: $0.value) }
            XCTAssertTrue(strings.contains("Signed in with Google"))
            XCTAssertFalse(strings.contains { $0.localizedCaseInsensitiveContains("sign in again") })
            XCTAssertFalse(strings.contains { $0.localizedCaseInsensitiveContains("isn’t available") })
        }
    }

    func testMicrosoftSignInRowNamesTheProviderAndOffersSignInAgainOnlyWithAClient() {
        let ada = MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: EmailAddress("ada@outlook.com"))
        let client: @MainActor @Sendable (String) async throws -> MicrosoftAuthorizationCode = { _ in
            MicrosoftAuthorizationCode(code: "c", verifier: String(repeating: "v", count: 43), redirectURI: "msauth.com.plainpost.mail://auth")
        }
        for hasClient in [true, false] {
            let viewModel = AccountSetupViewModel(
                setup: SmokeAccountSetupService(),
                account: ada,
                accounts: [ada],
                microsoftAuthorization: hasClient ? client : nil,
                accountAuthenticationProvider: { _ in
                    AccountAuthenticationSummary(method: .microsoftOAuth, state: .ready)
                }
            )
            let row = viewModel.selectedAccountSignIn
            XCTAssertEqual(row?.method, "Signed in with Microsoft")
            // A build without a Microsoft client shows no button at all, not a greyed-out one beside a note.
            XCTAssertEqual(row?.buttons.map { $0.title }, hasClient ? ["Sign In Again"] : [])
            XCTAssertNil(row?.detail)
        }
    }

    func testAccountDeletionConfirmationUsesExactLocalOnlyCopy() {
        XCTAssertEqual(
            AccountDeletionConfirmation.message(email: "me@example.com"),
            "This permanently removes me@example.com, its credentials, cached mail, attachments, drafts, queued work, and account rules from Plainpost. Mail on your provider is not deleted."
        )
    }

    func testAccountDeletionDangerSectionRendersAccessibleDestructiveControlAndSafeNotice()
        async throws
    {
        let deleted = smokeDeletionAccount(id: "acc_deleted", email: "deleted@example.com")
        let remaining = smokeDeletionAccount(id: "acc_remaining", email: "remaining@example.com")
        let accounts = SmokeAccountList([remaining])
        let viewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: deleted,
            accounts: [deleted, remaining],
            accountsProvider: accounts.load,
            accountDeleter: { _ in
                throw PlainpostServiceClientError.accountDeletionCleanupPending
            }
        )
        await viewModel.deleteSelectedAccount()
        var requestedConfirmation = false
        let section = AccountDeletionDangerSection(
            viewModel: viewModel,
            requestConfirmation: { requestedConfirmation = true }
        )

        let structure = try accountDeletionDangerStructure(in: section)

        XCTAssertEqual(structure.open.title, "Remove Account…")
        XCTAssertEqual(structure.open.identifier, "account-deletion-open-confirmation")
        XCTAssertFalse(structure.open.isDisabled)
        XCTAssertTrue(structure.open.isDestructive)
        XCTAssertEqual(
            structure.notice,
            AccessibleTextStructure(
                text: "Account deleted from Plainpost. Local audit cleanup will finish automatically.",
                accessibilityLabel: "Account deleted from Plainpost. Local audit cleanup will finish automatically.",
                identifier: "account-deletion-status"
            )
        )
        section.requestConfirmation()
        XCTAssertTrue(requestedConfirmation)

        let failedViewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: deleted,
            accounts: [deleted],
            accountDeleter: { _ in
                throw NSError(domain: "credential-token-leak", code: 17)
            }
        )
        await failedViewModel.deleteSelectedAccount()
        let failedStructure = try accountDeletionDangerStructure(
            in: AccountDeletionDangerSection(viewModel: failedViewModel, requestConfirmation: {})
        )
        XCTAssertEqual(
            failedStructure.notice,
            AccessibleTextStructure(
                text: "Account could not be deleted from Plainpost. Try again.",
                accessibilityLabel: "Account could not be deleted from Plainpost. Try again.",
                identifier: "account-deletion-status"
            )
        )
    }

    func testAccountDeletionConfirmationActionsWireDeleteAndDisableAllDestructiveEntryPoints()
        async throws
    {
        let account = smokeDeletionAccount(id: "acc_delete", email: "delete@example.com")
        let deletion = SuspendedSettingsAccountDeleter()
        let viewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: account,
            accounts: [account],
            accountDeleter: deletion.delete
        )
        let actions = AccountDeletionConfirmationActions(viewModel: viewModel)
        let initial = try accountDeletionConfirmationStructure(in: actions)

        XCTAssertEqual(initial.cancel.title, "Cancel")
        XCTAssertEqual(initial.cancel.identifier, "account-deletion-cancel")
        XCTAssertEqual(initial.cancel.accessibilityLabel, "Cancel account deletion")
        XCTAssertEqual(initial.confirm.title, "Delete from Plainpost")
        XCTAssertEqual(initial.confirm.identifier, "account-deletion-confirm")
        XCTAssertEqual(initial.confirm.accessibilityLabel, "Delete delete@example.com from Plainpost")
        XCTAssertFalse(initial.confirm.isDisabled)
        XCTAssertTrue(initial.confirm.isDestructive)

        actions.deleteAccount()
        await deletion.waitUntilStarted()
        let requestCount = await deletion.requestCount
        XCTAssertEqual(requestCount, 1)

        let executingActions = try accountDeletionConfirmationStructure(
            in: AccountDeletionConfirmationActions(viewModel: viewModel)
        )
        let executingDanger = try accountDeletionDangerStructure(
            in: AccountDeletionDangerSection(viewModel: viewModel, requestConfirmation: {})
        )
        XCTAssertTrue(executingActions.confirm.isDisabled)
        XCTAssertTrue(executingDanger.open.isDisabled)

        await deletion.succeed()
        for _ in 0..<200 where viewModel.isDeletingAccount {
            await Task.yield()
        }
        XCTAssertFalse(viewModel.isDeletingAccount)
    }

    func testAccountDeletionCleanupPendingNoticeSurvivesLastAccountTransition() async throws {
        let account = smokeDeletionAccount(id: "acc_last", email: "last@example.com")
        let viewModel = AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            account: account,
            accounts: [account],
            accountsProvider: SmokeAccountList([]).load,
            accountDeleter: { _ in
                throw PlainpostServiceClientError.accountDeletionCleanupPending
            }
        )

        await viewModel.deleteSelectedAccount()
        XCTAssertFalse(viewModel.hasConnectedAccount)

        let notice = reflectedViewNodes(in: AddAccountSettingsPage(accountSetup: viewModel, selection: nil).body)
            .compactMap { statusMessageStructure(in: $0.value) }
            .first { $0.identifier == "account-deletion-status" }
        XCTAssertEqual(
            notice,
            AccessibleTextStructure(
                text: "Account deleted from Plainpost. Local audit cleanup will finish automatically.",
                accessibilityLabel: "Account deleted from Plainpost. Local audit cleanup will finish automatically.",
                identifier: "account-deletion-status"
            )
        )
    }

    func testMailRulesSettingsMetadata() {
        XCTAssertEqual(PlainpostSettingsSection.rulesLabels.title, "Rules & Labels")
        XCTAssertEqual(
            PlainpostSettingsSection.rulesLabels.systemImage,
            "tag"
        )
        evaluate(MailRulesSettingsPanel(viewModel: .preview()))
    }

    func testRulesAndLabelsShareOnePage() {
        evaluate(RulesLabelsSettingsPage(rules: .preview(), labels: .preview()))
        evaluate(MailLabelsSettingsPanel(viewModel: .preview()))
    }

    func testAccountSetupWorkspaceRendersProviderChooserAndBothProviderForms() {
        evaluate(AccountSetupWorkspace(viewModel: AccountSetupViewModel(setup: SmokeAccountSetupService())))
        evaluate(AccountSetupWorkspace(viewModel: .gmailEmptyPreview()))
        evaluate(AccountSetupWorkspace(viewModel: .gmailPartialPasswordPreview()))
        evaluate(AccountSetupWorkspace(viewModel: .gmailFailurePreview()))
        evaluate(AccountSetupWorkspace(viewModel: .gmailConnectingPreview()))
        evaluate(
            AccountSetupWorkspace(
                viewModel: AccountSetupViewModel(
                    setup: SmokeAccountSetupService(),
                    selectedProvider: .gmail,
                    displayName: "Personal",
                    email: "me@gmail.com",
                    gmailAppPassword: "abcdefghijklmnop"
                )
            )
        )
        evaluate(
            AccountSetupWorkspace(
                viewModel: AccountSetupViewModel(
                    setup: SmokeAccountSetupService(),
                    selectedProvider: .other,
                    displayName: "Personal",
                    email: "me@example.com",
                    imapHost: "imap.example.com",
                    smtpHost: "smtp.example.com",
                    username: "me@example.com"
                )
            )
        )
    }


    func testOtherAccountSetupPreviewSelectsManualProviderAndRenders() {
        let viewModel = AccountSetupViewModel.otherPreview()

        XCTAssertEqual(viewModel.selectedProvider, .other)
        XCTAssertEqual(viewModel.email, "me@example.com")
        XCTAssertEqual(viewModel.imapHost, "imap.example.com")
        XCTAssertEqual(viewModel.smtpHost, "smtp.example.com")
        evaluate(AccountSetupWorkspace(viewModel: viewModel))
    }

    func testInboxViewsHaveBodyForFocusedUnreadAndSimpleStates() {
        let viewModel = inbox()
        let readerActions = InboxMailActionViewModel.preview()
        evaluate(
            ThreadReaderWorkspace(
                thread: viewModel.selectedThread,
                openComposer: {},
                selectedMessageID: viewModel.selectedThread.messages.first?.id,
                mailActions: readerActions,
                dismissReader: {},
                performMessageAction: { _, _ in }
            )
        )
        evaluate(
            ThreadReaderWorkspace(
                thread: ThreadDetailModel(
                    subject: "Empty",
                    participants: [],
                    summaryStatus: "Not summarized",
                    actionItems: [],
                    availableActions: []
                ),
                openComposer: {}
            )
        )
        evaluate(ToolbarIcon("archivebox", "Archive", selected: true))
        for destination in [PlainpostDestination.drafts, .sent, .archive, .trash] {
            evaluate(MailboxDestinationWorkspace(destination: destination, openComposer: {}))
        }
        if let message = viewModel.selectedThread.messages.first {
            evaluate(ThreadMessageBlock(message: message))
            evaluate(
                ConversationMessagePanel(
                    message: message,
                    isSelected: true,
                    allowsRemoteContent: false,
                    allowsReply: true,
                    openComposer: {}
                )
            )
        }
        evaluate(RemoteImagesBanner(blockedCount: 4, imagesLoaded: false))
        evaluate(RemoteImagesBanner(blockedCount: 4, imagesLoaded: true))
        evaluate(RemoteImagesBanner(blockedCount: 4, isDismissed: true))

        XCTAssertFalse(viewModel.classicRows.isEmpty)
    }

    func testNativePaginationUsesSharedFooterSemantics() {
        let available = nativeMessageListColumn(
            searchQuery: "",
            hasMoreRows: true,
            isLoadingMore: false
        )
        let exhausted = nativeMessageListColumn(
            searchQuery: "",
            hasMoreRows: false,
            isLoadingMore: false
        )
        let disabled = nativeMessageListColumn(
            searchQuery: "",
            hasMoreRows: true,
            isLoadingMore: false,
            disabledMailboxSync: DisabledMailboxSyncPresentation(
                title: "Disabled",
                detail: "Disabled",
                actionTitle: "Enable",
                isEnabling: false
            )
        )

        XCTAssertTrue(available.paginationFooterPresentation.isVisible)
        XCTAssertEqual(available.paginationFooterPresentation.label, "Loading more messages")
        XCTAssertFalse(exhausted.paginationFooterPresentation.isVisible)
        XCTAssertFalse(disabled.paginationFooterPresentation.isVisible)
    }

    func testNativeMailboxListSurfacesConstruct() {
        evaluate(nativeMessageListColumn(searchQuery: ""))
        evaluate(nativeMessageListColumn(searchQuery: "availability"))
    }

    func testShippedRootAndNativeMailboxColumnConstructTheSmartInboxList() {
        let viewModel = inbox(requiresAccountSetup: false)
        let root = PlainpostRootView(
            viewModel: viewModel,
            accountSetup: accountSetup(status: .connected(accountID: "acc_preview")),
            inboxMailActions: .preview(),
            initialDestination: .smartInbox
        )
        let column = nativeMessageListColumn(searchQuery: "")

        evaluate(root)
        evaluate(column)
    }

    func testUtilityMailboxStatesDoNotPretendToHaveLiveData() {
        let destinations: [PlainpostDestination] = [.drafts, .sent, .archive, .trash]

        for destination in destinations {
            let state = destination.utilityState
            XCTAssertFalse(state.title.localizedCaseInsensitiveContains("preview"))
            XCTAssertFalse(state.detail.localizedCaseInsensitiveContains("sync"))
            XCTAssertFalse(state.detail.localizedCaseInsensitiveContains("available after"))
        }

        XCTAssertEqual(PlainpostDestination.drafts.utilityState.actionTitle, "New Draft")
        for destination in destinations where destination != .drafts {
            XCTAssertNil(destination.utilityState.actionTitle)
        }
    }

    func testApprovalReviewReadsAtTheReadersMeasure() {
        XCTAssertEqual(ApprovalDetailLayout.maximumContentWidth, PlainpostTokens.Shell.readerTextWidth)
    }

    func testMessageListRowAccessibilityDescribesUnreadAndSelectedState() throws {
        let row = try XCTUnwrap(InboxViewModel.designPreview().classicRows.first)

        let selectedValue = MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue(selected: true)
        XCTAssertTrue(selectedValue.contains(row.isUnread ? "Unread" : "Read"))
        XCTAssertTrue(selectedValue.contains("Selected"))
        XCTAssertTrue(selectedValue.contains(row.categoryLabel))
        XCTAssertTrue(selectedValue.contains(row.dateLabel))
        // The preview as the row shows it (`MailRowText`, cleaned for one line).
        XCTAssertTrue(selectedValue.contains(MailRowText(row: row).preview))

        let unselectedValue = MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue(selected: false)
        XCTAssertFalse(unselectedValue.contains("Selected"))
    }

    func testHeldChangeCardsHaveBodyForTheirTargetsAndEveryEnding() {
        let now = Date().timeIntervalSince1970
        func record(_ state: CoreAPIV1.ActionApprovalState, targets: Int, result: Bool = false) -> CoreAPIV1.ActionApprovalRecord {
            let ids: [String] = (0..<max(targets, 1)).map { "m\($0)" }
            let listed: [CoreAPIV1.ActionApprovalTarget] = ids.map {
                CoreAPIV1.ActionApprovalTarget(messageID: $0, accountID: "acct", subject: "**Bold** \($0)", fromEmail: "a@example.com")
            }
            let undo = CoreAPIV1.ActionUndoPlan(kind: .inverse, actions: [], expiresAt: now + 60, undoEntryID: "e1")
            let done: [CoreAPIV1.ActionTargetResult] = ids.map { CoreAPIV1.ActionTargetResult(id: $0, outcome: .done) }
            let ran: CoreAPIV1.ActionResult? = result
                ? CoreAPIV1.ActionResult(actionID: "mail.label_add", status: .done, verdict: .queue, targets: done, undo: undo, untrusted: false)
                : nil
            return CoreAPIV1.ActionApprovalRecord(
                approvalID: "apr-\(state.rawValue)-\(targets)", actionID: "mail.label_add",
                action: .mailLabelAdd(.init(messageIDs: ids, labelID: "l1")), actor: .init(origin: .agent, surface: .mcp),
                grantLabel: "[Claude](https://example.com)", card: .init(targetCount: ids.count), accountIDs: ["acct"],
                createdAt: now - 60, expiresAt: now + 3_600, state: state, result: ran, targets: listed, labelTitle: "Receipts"
            )
        }
        let records = [record(.waiting, targets: 5), record(.waiting, targets: 0), record(.approved, targets: 2),
                       record(.approved, targets: 4, result: true)]
        for row in records.map(HeldChangeRow.init) {
            evaluate(HeldChangeCard(row: row))
            evaluate(HeldChangeCard(row: row, isActing: true, isBusy: true))
            evaluate(HeldChangeCard(row: row, outcome: ApprovalOutcome(message: "Done.", isFailure: false), canUndo: true))
        }
    }

    func testApprovalViewsHaveBodyForEveryFilterAndRequestState() {
        let viewModel = ApprovalQueueViewModel.preview()
        let items = viewModel.items

        for filter in ApprovalQueueFilter.defaultFilters {
            evaluate(ApprovalsListBody(approvalQueue: viewModel, filter: .constant(filter), selection: nil))
            #if os(macOS)
            evaluate(MailContentRow(content: .approval(items[0]), widthClass: .narrow))
            #endif
            #if os(macOS)
            evaluate(ApprovalsMacWorkspace(viewModel: viewModel, heldChanges: HeldChangesModel(approvals: nil), filter: .constant(filter), selectedRequestID: .constant(items.first?.id)) {
                EmptyView()
            })
            #endif
        }
        for item in items {
            evaluate(ApprovalDetailPane(item: item, viewModel: viewModel))
            evaluate(ApprovalReviewContent(item: item))
            evaluate(ApprovalReviewBar(item: item))
            evaluate(ApprovalReviewBar(item: item, isActing: true, isBusy: true, outcome: ApprovalOutcome(message: "Sending…", isFailure: false)))
            evaluate(ApprovalReviewBar(item: item, outcome: ApprovalOutcome(message: "Couldn't send.", isFailure: true)))
            evaluate(ApprovalStatePill(state: item.state()))
        }
        evaluate(ApprovalDetailPane(item: nil, viewModel: viewModel))

        XCTAssertEqual(ApprovalQueueFilter.defaultFilters, [.pending, .failed, .all])
    }

    func testComposeAIMenuViewsHaveBodies() {
        let composer = ComposerViewModel.preview()
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: false, providerName: "OpenRouter") },
            rewrite: { text, _ in text },
            translationLanguages: { [TranslationLanguageOption(id: "de", localizedName: "German")] }
        ))
        menu.refresh()
        evaluate(ComposeAIBar(model: menu))
        evaluate(ComposeAIStatusRow(model: menu))
        // A modifier's content has no body to evaluate; building both forms is the check.
        _ = Text("Body").composeAIAlerts(menu)
        _ = Text("Body").composeAIAlerts(nil)
        evaluate(ComposerWindow(viewModel: composer, aiMenu: menu, close: {}))
        evaluate(ComposerWindow(viewModel: composer, aiMenu: menu, close: {}, showsEmbeddedChrome: false, showsCommandBar: false))
        #if os(iOS)
        evaluate(ComposerCommandBar(viewModel: composer, aiMenu: menu))
        #endif
        evaluate(ComposeAIBar(model: menu))
        evaluate(ComposeAIBarButton(model: menu))
        evaluate(ComposeAIGhostControls(model: menu))
        // Its body reads State, which warns outside a window; the primary-states test above
        // already evaluates it. Building it with a menu is the check here.
        _ = ComposerBodyEditor(composer: composer, placeholder: "Write…", aiMenu: menu)
    }

    func testComposerAndSharedPanelsHaveBodyForPrimaryStates() {
        let composer = ComposerViewModel.preview()
        let auditLog = AuditLogViewModel.preview()
        let commandCenter = CommandCenterViewModel.preview()

        evaluate(ComposerWindow(viewModel: composer, close: {}))
        #if os(iOS)
        evaluate(ComposerHeader(mode: .reply(recipient: "alex@example.com", subject: "Quarterly planning"), close: {}))
        #endif
        evaluate(ComposerBodyEditor(composer: composer, placeholder: "Write your message..."))
        evaluate(ComposeMetaLineView(composer: composer))
        #if os(iOS)
        evaluate(ComposerCommandBar(viewModel: composer))
        #endif
        evaluate(CommandCenterPanel(viewModel: commandCenter))
        evaluate(PlainpostPaletteSectionHeader(title: "Navigation"))
        evaluate(CommandCenterRow(command: CommandCenterViewModel.defaultCommands[0], highlighted: true, action: {}))
        evaluate(CommandCenterRow(command: CommandCenterViewModel.defaultCommands[2], subtitle: "Navigation", action: {}))
        evaluate(Keycap("↩", on: .overlay))
        evaluate(PlainpostPaletteEmpty(title: "No matching commands"))
        evaluate(PlainpostPaletteCaption(text: "1 label assigned"))
        commandCenter.query = "no matching command"
        evaluate(CommandCenterPanel(viewModel: commandCenter))
        evaluate(PrivacySettingsPage())
        evaluate(AIIndexStatusWorkspace(status: inbox().aiIndexStatus))
        evaluate(IconTile(symbol: "bell", tint: PlainpostTokens.Palette.accent))
        evaluate(
            AdvancedSettingsPage(
                auditLog: auditLog,
                maintenance: .preview(),
                accountSetup: .preview()
            )
        )
        evaluate(TroubleshootingRecentEventsPage(auditLog: auditLog))
        evaluate(EmptyState("No messages", systemImage: "tray", message: "Messages will appear here.", size: .compact))

        XCTAssertTrue(composer.canSaveDraft)
    }

    func testSettingsPanelsConstruct() throws {
        let pagedDiagnostics = AuditLogViewModel(
            log: EmptyDiagnosticsAuditLog(),
            operationRows: [
                OperationActivityRowModel(
                    id: "job_completed_preview",
                    title: "Classified Smart Inbox",
                    state: .completed,
                    phase: "Completed",
                    detail: "Smart Inbox",
                    providerID: "foundation",
                    modelID: "apple-foundation-system",
                    resultDetail: nil,
                    current: 1,
                    total: 1,
                    createdAt: Date(timeIntervalSince1970: 1),
                    updatedAt: Date(timeIntervalSince1970: 2),
                    attempt: 1,
                    maxAttempts: 3,
                    terminalOccurrenceAt: Date(timeIntervalSince1970: 2)
                )
            ]
        )
        evaluate(
            AdvancedSettingsPage(
                auditLog: pagedDiagnostics,
                maintenance: .preview(),
                accountSetup: .preview()
            )
        )

        let source = try plainpostSettingsSource("Settings/AdvancedSettingsPage.swift")
        XCTAssertTrue(source.contains("DiagnosticsRecentEventsScroll"))
        XCTAssertTrue(source.contains("DiagnosticsEventsNewer"))
        XCTAssertTrue(source.contains("DiagnosticsEventsOlder"))
    }

    func testLabelCommandCenterPanelConstructsForEmptyAndPopulatedStates() async throws {
        let emptyModel = MessageLabelCommandCenterViewModel()
        emptyModel.open(
            context: .init(
                messageID: "empty",
                sender: "Sender",
                subject: "No labels yet"
            )
        )
        evaluate(
            MessageLabelCommandCenterPanel(
                viewModel: emptyModel,
                labelActions: .preview(),
                reduceMotion: false
            )
        )

        let populatedActions = MessageLabelActions(
            loadItems: { _ in
                [
                    MessageLabelMenuItem(
                        label: try .validated(
                            id: "news",
                            title: "Newsletters",
                            description: "",
                            isSmartInboxEnabled: false,
                            scope: .allAccounts
                        ),
                        sources: [.user],
                        isExcluded: false,
                        ruleNames: [:]
                    ),
                ]
            },
            mutate: { _, _, _ in }
        )
        _ = activateLabelActions(populatedActions, messageID: "populated")
        await populatedActions.refresh(messageID: "populated")
        let populatedModel = MessageLabelCommandCenterViewModel()
        populatedModel.open(
            context: .init(
                messageID: "populated",
                sender: "Platformatic",
                subject: "A labelled message"
            )
        )
        evaluate(
            MessageLabelCommandCenterPanel(
                viewModel: populatedModel,
                labelActions: populatedActions,
                reduceMotion: true
            )
        )
    }

    func testUndoSendAndToolbarStatusViewsHaveBodiesForAllStates() {
        let snapshot = ComposerRestoreSnapshot.preview()

        evaluate(ComposerToolbarStatusCapsule(isWorking: true, message: "Saving draft"))
        evaluate(ComposerToolbarStatusCapsule(isWorking: false, message: "Sent", kind: .info))
        evaluate(ComposerToolbarStatusCapsule(isWorking: false, message: "Draft could not be saved. Try again.", kind: .error))
        for state: UndoSendSnackbarState in [
            .pending(snapshot: snapshot, deadline: .now.addingTimeInterval(10)), .failed(snapshot: snapshot), .uncertain, .sentLate,
        ] {
            let item = MailToasts.undoSend(state, batch: nil) { _ in }
            XCTAssertNotNil(item, "\(state)")
            if let item { evaluate(PlainpostToast(item: item, presenter: PlainpostToastPresenter())) }
        }
    }

    /// A send going out or gone as expected is no toast: the header's indicator spins while it goes.
    func testUndoSendShowsNoToastForARoutineSend() {
        for state: UndoSendSnackbarState in [.sending, .sent, .queuedForSyncNode] {
            XCTAssertNil(MailToasts.undoSend(state, batch: nil) { _ in }, "\(state)")
        }
    }

    /// Undo Send's toast offers Undo only before its deadline, its countdown in the words.
    func testUndoSendToastOnlyOffersUndoBeforeItsDeadline() throws {
        let snapshot = ComposerRestoreSnapshot.preview()
        let deadline = Date(timeIntervalSinceReferenceDate: 1_000)
        let presenter = PlainpostToastPresenter()

        let pending = try XCTUnwrap(MailToasts.undoSend(.pending(snapshot: snapshot, deadline: deadline), batch: nil) { _ in })
        XCTAssertEqual(pending.action?.title, "Undo")
        XCTAssertEqual(pending.lifetime, .sticky, "it stays until the send moves on")
        XCTAssertTrue(presenter.offersAction(pending, at: deadline.addingTimeInterval(-0.1)))
        XCTAssertFalse(presenter.offersAction(pending, at: deadline))
        let countdown = try XCTUnwrap(pending.countdown)
        XCTAssertEqual(countdown.text(deadline.addingTimeInterval(-4.2)).message, "Sending in 5s")
        XCTAssertEqual(countdown.text(deadline).message, "Sending…")
        XCTAssertEqual(MailToasts.undoSend(.failed(snapshot: snapshot), batch: nil) { _ in }?.action?.title, "Open Draft")

        let beforeDeadline = UndoSendPendingPresentation(
            deadline: deadline,
            date: deadline.addingTimeInterval(-0.1)
        )
        let atDeadline = UndoSendPendingPresentation(deadline: deadline, date: deadline)

        XCTAssertEqual(beforeDeadline.message, "Sending in 1s")
        XCTAssertEqual(beforeDeadline.actionTitle, "Undo")
        XCTAssertEqual(atDeadline.message, "Sending…")
        XCTAssertNil(atDeadline.actionTitle)
    }

    func testUndoSendToastKeepsOneHeightFromCountdownToItsEnd() throws {
        let snapshot = ComposerRestoreSnapshot.preview()
        func height(_ state: UndoSendSnackbarState) throws -> CGFloat {
            let item = try XCTUnwrap(MailToasts.undoSend(state, batch: nil) { _ in })
            let toast = PlainpostToast(item: item, presenter: PlainpostToastPresenter())
            let renderer = ImageRenderer(content: toast.frame(width: 360))
            renderer.scale = 1
            return CGFloat(try XCTUnwrap(renderer.cgImage).height)
        }
        let countdown = try height(.pending(snapshot: snapshot, deadline: .distantFuture))
        XCTAssertGreaterThan(countdown, 0)
        XCTAssertEqual(try height(.pending(snapshot: snapshot, deadline: .distantPast)), countdown, "Sending… once the window ends")
    }

    func testUndoSendToastTimelineStartsAWindowBeforeDeadline() {
        let deadline = Date(timeIntervalSinceReferenceDate: 1_000)

        XCTAssertEqual(
            UndoSendToast.timelineStart(deadline: deadline),
            deadline.addingTimeInterval(-5)
        )
    }

    private func evaluate<V: View>(_ view: V, file: StaticString = #filePath, line: UInt = #line) {
        _ = view.body
        XCTAssertTrue(true, file: file, line: line)
    }

    private func activateLabelActions(
        _ actions: MessageLabelActions,
        messageID: String
    ) -> MessageLabelAppearanceToken {
        actions.transitionMailboxSurface(to: "smartInbox")
        guard let appearance = actions.beginAppearance(messageID: messageID) else {
            preconditionFailure("Expected an active label surface.")
        }
        return appearance
    }

    private struct ReflectedViewNode {
        let typeName: String
        let value: Any
    }

    private struct CredentialFieldStructure: Equatable {
        let label: String
        let prompt: String
        let accessibilityLabel: String
        let identifier: String
    }

    private struct AccessibleTextStructure: Equatable {
        let text: String
        let accessibilityLabel: String
        let identifier: String
    }

    private struct CredentialUpdateStructure: Equatable {
        let title: String
        let identifier: String
        let isDisabled: Bool
    }

    private struct CredentialReplacementStructure {
        let fields: [CredentialFieldStructure]
        let help: AccessibleTextStructure?
        let update: CredentialUpdateStructure
    }

    private struct AccountDeletionButtonStructure {
        let title: String
        let accessibilityLabel: String
        let identifier: String
        let isDisabled: Bool
        let isDestructive: Bool
    }

    private struct AccountDeletionDangerStructure {
        let notice: AccessibleTextStructure?
        let open: AccountDeletionButtonStructure
    }

    private struct AccountDeletionConfirmationStructure {
        let cancel: AccountDeletionButtonStructure
        let confirm: AccountDeletionButtonStructure
    }

    private struct AccessibilityMetadata {
        let label: String?
        let identifier: String?
    }

    private func credentialReplacementStructure(
        in section: CredentialReplacementSection
    ) throws -> CredentialReplacementStructure {
        let nodes = reflectedViewNodes(in: section.body)
        let fields = nodes.compactMap { credentialFieldStructure(in: $0.value) }
        let help = nodes.compactMap { accessibleTextStructure(in: $0.value) }
            .first { $0.identifier == "credential-replacement-help" }
        // Update Password is the sheet's confirmation action, not a row of the section.
        let action = CredentialReplacementSheet(viewModel: section.viewModel, close: {}).update
        let update = CredentialUpdateStructure(
            title: action.title, identifier: action.identifier ?? "", isDisabled: !action.isEnabled)
        return CredentialReplacementStructure(fields: fields, help: help, update: update)
    }

    private func accountDeletionDangerStructure(
        in section: AccountDeletionDangerSection
    ) throws -> AccountDeletionDangerStructure {
        let nodes = reflectedViewNodes(in: section.body)
        let buttons = nodes.compactMap { accountDeletionButtonStructure(in: $0.value) }
        let open = try XCTUnwrap(
            buttons.first { $0.identifier == "account-deletion-open-confirmation" }
        )
        let notice = nodes.compactMap { statusMessageStructure(in: $0.value) }
            .first { $0.identifier == "account-deletion-status" }
        return AccountDeletionDangerStructure(
            notice: notice,
            open: open
        )
    }

    private func accountDeletionConfirmationStructure(
        in actions: AccountDeletionConfirmationActions
    ) throws -> AccountDeletionConfirmationStructure {
        let buttons = reflectedViewNodes(in: actions.body)
            .compactMap { accountDeletionButtonStructure(in: $0.value) }
        return AccountDeletionConfirmationStructure(
            cancel: try XCTUnwrap(
                buttons.first { $0.identifier == "account-deletion-cancel" }
            ),
            confirm: try XCTUnwrap(
                buttons.first { $0.identifier == "account-deletion-confirm" }
            )
        )
    }

    /// A kit `FormButton` (with any `.disabled` on it) or a bare `Button` with its identifier.
    private func accountDeletionButtonStructure(
        in value: Any
    ) -> AccountDeletionButtonStructure? {
        let mirror = Mirror(reflecting: value)
        if let button = value as? FormButton {
            return AccountDeletionButtonStructure(
                title: button.title, accessibilityLabel: button.title, identifier: button.identifier ?? "",
                isDisabled: false, isDestructive: button.role == .destructive)
        }
        if let button = mirror.children.first(where: { $0.label == "content" })?.value as? FormButton,
           let modifier = mirror.children.first(where: { $0.label == "modifier" })?.value,
           String(reflecting: type(of: modifier)).hasPrefix("SwiftUI._EnvironmentKeyTransformModifier") {
            return AccountDeletionButtonStructure(
                title: button.title, accessibilityLabel: button.title, identifier: button.identifier ?? "",
                isDisabled: standardDisabledValue(in: value) ?? false, isDestructive: button.role == .destructive)
        }
        guard
            let button = firstReflectedButton(in: value),
            let titleValue = Mirror(reflecting: button).children
                .first(where: { $0.label == "label" })?.value,
            let title = reflectedStrings(in: titleValue).first,
            let accessibility = accessibilityMetadata(in: value),
            let identifier = accessibility.identifier
        else { return nil }
        // A button without its own accessibility label is read by its title.
        let accessibilityLabel = accessibility.label ?? title
        let roleDescription = Mirror(reflecting: button).children
            .first(where: { $0.label == "role" })
            .map { String(reflecting: $0.value) } ?? ""
        return AccountDeletionButtonStructure(
            title: title,
            accessibilityLabel: accessibilityLabel,
            identifier: identifier,
            isDisabled: standardDisabledValue(in: value) ?? false,
            isDestructive: roleDescription.localizedCaseInsensitiveContains("destructive")
        )
    }

    /// A kit password field (`FormTextField` of a secure kind): its title, prompt and identifier;
    /// VoiceOver reads its title.
    private func credentialFieldStructure(in value: Any) -> CredentialFieldStructure? {
        guard let field = value as? FormTextField, field.kind.isSecure else { return nil }
        return CredentialFieldStructure(
            label: field.title,
            prompt: field.prompt ?? "",
            accessibilityLabel: field.title,
            identifier: field.identifier ?? ""
        )
    }

    private func accessibleTextStructure(in value: Any) -> AccessibleTextStructure? {
        let mirror = Mirror(reflecting: value)
        guard
            let text = mirror.children.first(where: { $0.label == "content" })?.value as? Text,
            let modifier = mirror.children.first(where: { $0.label == "modifier" })?.value,
            String(reflecting: type(of: modifier)) == "SwiftUI.AccessibilityAttachmentModifier",
            let displayedText = reflectedStrings(in: text).first,
            let accessibility = accessibilityMetadata(in: modifier),
            let accessibilityLabel = accessibilityTextLabel(in: text) ?? accessibility.label,
            let identifier = accessibility.identifier
        else { return nil }
        return AccessibleTextStructure(
            text: displayedText,
            accessibilityLabel: accessibilityLabel,
            identifier: identifier
        )
    }

    /// A `StatusMessage` or a kit `FormStatus` with its identifier: VoiceOver reads its words.
    private func statusMessageStructure(in value: Any) -> AccessibleTextStructure? {
        let mirror = Mirror(reflecting: value)
        if let status = mirror.children.first(where: { $0.label == "content" })?.value as? FormStatus,
           let modifier = mirror.children.first(where: { $0.label == "modifier" })?.value,
           String(reflecting: type(of: modifier)) == "SwiftUI.AccessibilityAttachmentModifier",
           let identifier = accessibilityMetadata(in: modifier)?.identifier {
            return AccessibleTextStructure(text: status.text, accessibilityLabel: status.text, identifier: identifier)
        }
        guard
            let message = mirror.children.first(where: { $0.label == "content" })?.value as? StatusMessage,
            let modifier = mirror.children.first(where: { $0.label == "modifier" })?.value,
            String(reflecting: type(of: modifier)) == "SwiftUI.AccessibilityAttachmentModifier",
            let identifier = accessibilityMetadata(in: modifier)?.identifier
        else { return nil }
        return AccessibleTextStructure(text: message.text, accessibilityLabel: message.text, identifier: identifier)
    }

    private func accessibilityTextLabel(in text: Text) -> String? {
        guard let attributes = reflectedViewNodes(in: text).first(where: {
            $0.typeName == "SwiftUI.AccessibilityTextAttributes"
        })?.value else { return nil }
        return Mirror(reflecting: attributes).children
            .first(where: { $0.label == "label" })
            .flatMap { reflectedStrings(in: $0.value).first }
    }

    private func accessibilityMetadata(in value: Any) -> AccessibilityMetadata? {
        let propertyValues = reflectedViewNodes(in: value)
            .filter { $0.typeName == "SwiftUI.AccessibilityProperties" }
            .map(\.value)
        guard !propertyValues.isEmpty else { return nil }
        let propertyChildren = propertyValues.map { Mirror(reflecting: $0).children }
        return AccessibilityMetadata(
            label: propertyChildren.lazy.compactMap { children in
                children.first(where: { $0.label == "label" })
                    .flatMap { self.reflectedStrings(in: $0.value).first }
            }.first ?? accessibilityPropertyEntry("LabelKey", in: propertyValues),
            identifier: propertyChildren.lazy.compactMap { children in
                children.first(where: { $0.label == "identifier" })
                    .flatMap { self.reflectedStrings(in: $0.value).first }
            }.first ?? accessibilityPropertyEntry("IdentifierKey", in: propertyValues)
        )
    }

    /// The macOS 27 SDK's SwiftUI keeps accessibility properties as a list of keyed entries
    /// (`storage: [Entry(key: IdentifierKey.Type, value: AccessibilityIdentifierStorage?)]`)
    /// rather than as named `label`/`identifier` children; read the entry for `keyName`.
    private func accessibilityPropertyEntry(_ keyName: String, in propertyValues: [Any]) -> String? {
        for properties in propertyValues {
            for node in reflectedViewNodes(in: properties)
            where node.typeName.hasPrefix("SwiftUI.AccessibilityProperties.") && node.typeName.hasSuffix(".Entry") {
                let children = Mirror(reflecting: node.value).children
                guard
                    let key = children.first(where: { $0.label == "key" })?.value,
                    String(reflecting: key).hasSuffix(".\(keyName)"),
                    let value = children.first(where: { $0.label == "value" })?.value,
                    let string = reflectedStrings(in: value).first
                else { continue }
                return string
            }
        }
        return nil
    }

    private func standardDisabledValue(in value: Any) -> Bool? {
        guard let modifier = reflectedViewNodes(in: value).first(where: {
            $0.typeName == "SwiftUI._EnvironmentKeyTransformModifier<Swift.Bool>"
        })?.value else { return nil }
        guard let transform = Mirror(reflecting: modifier).children
            .first(where: { $0.label == "transform" })?.value as? (inout Bool) -> Void
        else { return nil }
        var isEnabled = true
        transform(&isEnabled)
        return !isEnabled
    }

    /// The first `Button`, whatever its label's type.
    private func firstReflectedButton(in value: Any, depth: Int = 0) -> Any? {
        if String(reflecting: type(of: value)).hasPrefix("SwiftUI.Button<") {
            return value
        }
        guard depth < 24, !String(reflecting: type(of: value)).contains("AccountSetupViewModel") else {
            return nil
        }
        for child in Mirror(reflecting: value).children {
            if let button = firstReflectedButton(in: child.value, depth: depth + 1) {
                return button
            }
        }
        return nil
    }

    private func firstReflectedValue<T>(of targetType: T.Type, in value: Any, depth: Int = 0) -> T? {
        if let typed = value as? T {
            return typed
        }
        guard depth < 24, !String(reflecting: type(of: value)).contains("AccountSetupViewModel") else {
            return nil
        }
        for child in Mirror(reflecting: value).children {
            if let typed = firstReflectedValue(of: targetType, in: child.value, depth: depth + 1) {
                return typed
            }
        }
        return nil
    }

    private func allReflectedValues<T>(of targetType: T.Type, in value: Any, depth: Int = 0) -> [T] {
        let current = (value as? T).map { [$0] } ?? []
        guard depth < 24, !String(reflecting: type(of: value)).contains("AccountSetupViewModel") else {
            return current
        }
        return current + Mirror(reflecting: value).children.flatMap {
            allReflectedValues(of: targetType, in: $0.value, depth: depth + 1)
        }
    }

    private func reflectedStrings(in value: Any, depth: Int = 0) -> [String] {
        guard depth < 8 else { return [] }
        if let string = value as? String {
            return [string]
        }
        return Mirror(reflecting: value).children.flatMap {
            reflectedStrings(in: $0.value, depth: depth + 1)
        }
    }

    private func reflectedViewNodes(in value: Any, depth: Int = 0) -> [ReflectedViewNode] {
        let typeName = String(reflecting: type(of: value))
        let current = ReflectedViewNode(typeName: typeName, value: value)
        guard depth < 40, !typeName.contains("AccountSetupViewModel") else {
            return [current]
        }
        return [current] + Mirror(reflecting: value).children.flatMap {
            reflectedViewNodes(in: $0.value, depth: depth + 1)
        }
    }

#if os(macOS)
    private struct HostedRoot {
        let sidebarView: NSView
        let window: NSWindow
        let hostingView: NSHostingView<AnyView>
    }

    private struct HostedView {
        let containerView: NSView
        let hostingView: NSHostingView<AnyView>
    }

    private func descendants(of view: NSView) -> [NSView] {
        view.subviews.flatMap { [$0] + descendants(of: $0) }
    }

    private func readerPanel(id: String, in hosted: HostedView) -> NSView? {
        descendants(of: hosted.hostingView).first {
            $0.identifier?.rawValue == id
        }
    }

    /// The window's AppKit toolbar view, found in the frame view's hierarchy
    /// (not through accessibility, whose children depend on window state).
    private func nativeToolbarView(in window: NSWindow) -> NSView? {
        guard let frameView = window.contentView?.superview else { return nil }
        return descendants(of: frameView).first {
            String(describing: type(of: $0)).contains("NSToolbarView")
        }
    }





    private func hostRoot<V: View>(
        _ view: V,
        size: NSSize = NSSize(width: 900, height: 640)
    ) -> HostedRoot {
        let hostingView = NSHostingView(
            rootView: AnyView(view.frame(width: size.width, height: size.height))
        )
        hostingView.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.animationBehavior = .none
        window.contentView = hostingView
        window.orderFront(nil)
        window.layoutIfNeeded()
        hostingView.layoutSubtreeIfNeeded()
        Self.retainedHostedWindows.append(window)

        let sidebarView = descendants(of: hostingView).first {
            String(describing: type(of: $0)).contains("SidebarStyleContext")
        } ?? NSView()

        return HostedRoot(
            sidebarView: sidebarView,
            window: window,
            hostingView: hostingView
        )
    }

    private func hostFixedWidth<V: View>(_ view: V, width: CGFloat) -> HostedView {
        let size = NSSize(width: width, height: 640)
        let hostingView = NSHostingView(
            rootView: AnyView(view.frame(width: size.width, height: size.height))
        )
        hostingView.translatesAutoresizingMaskIntoConstraints = false
        let containerView = NSView(frame: NSRect(origin: .zero, size: size))
        containerView.autoresizingMask = [.width, .height]
        containerView.addSubview(hostingView)
        NSLayoutConstraint.activate([
            hostingView.leadingAnchor.constraint(equalTo: containerView.leadingAnchor),
            hostingView.trailingAnchor.constraint(equalTo: containerView.trailingAnchor),
            hostingView.topAnchor.constraint(equalTo: containerView.topAnchor),
            hostingView.bottomAnchor.constraint(equalTo: containerView.bottomAnchor)
        ])
        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.borderless],
            backing: .buffered,
            defer: false
        )
        window.animationBehavior = .none
        window.contentMinSize = size
        window.contentMaxSize = size
        window.contentView = containerView
        window.setContentSize(size)
        window.orderFront(nil)
        window.layoutIfNeeded()
        containerView.layoutSubtreeIfNeeded()
        hostingView.layoutSubtreeIfNeeded()
        Self.retainedHostedWindows.append(window)
        return HostedView(
            containerView: containerView,
            hostingView: hostingView
        )
    }

    private func plainpostNativeViewsSource() throws -> String {
        let repositoryRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        return try String(
            contentsOf: repositoryRoot
                .appendingPathComponent("Sources/PlainpostUI/PlainpostNativeViews.swift"),
            encoding: .utf8
        )
    }

    private func plainpostSharedViewsSource() throws -> String {
        let repositoryRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        return try String(
            contentsOf: repositoryRoot
                .appendingPathComponent("Sources/PlainpostUI/PlainpostSharedViews.swift"),
            encoding: .utf8
        )
    }






    private func drainNativeLayout(for hosted: HostedRoot) {
        RunLoop.current.run(until: Date().addingTimeInterval(0.05))
        hosted.window.layoutIfNeeded()
        hosted.hostingView.layoutSubtreeIfNeeded()
    }

    private func sendNativeKey(
        _ characters: String,
        modifiers: NSEvent.ModifierFlags,
        keyCode: UInt16,
        to window: NSWindow
    ) {
        let down = NSEvent.keyEvent(
            with: .keyDown,
            location: .zero,
            modifierFlags: modifiers,
            timestamp: 0,
            windowNumber: window.windowNumber,
            context: nil,
            characters: characters,
            charactersIgnoringModifiers: characters,
            isARepeat: false,
            keyCode: keyCode
        )!
        let up = NSEvent.keyEvent(
            with: .keyUp,
            location: .zero,
            modifierFlags: modifiers,
            timestamp: 0.01,
            windowNumber: window.windowNumber,
            context: nil,
            characters: characters,
            charactersIgnoringModifiers: characters,
            isARepeat: false,
            keyCode: keyCode
        )!
        window.sendEvent(down)
        window.sendEvent(up)
    }

    private func splitViewFrames<V: View>(for view: V, size: NSSize) -> [NSRect] {
        let hostingView = NSHostingView(
            rootView: view.frame(width: size.width, height: size.height)
        )
        hostingView.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
            backing: .buffered,
            defer: false
        )
        window.animationBehavior = .none
        window.contentView = hostingView
        window.layoutIfNeeded()
        hostingView.layoutSubtreeIfNeeded()
        return descendants(of: hostingView).compactMap { ($0 as? NSSplitView)?.frame }
    }

#endif

    private func plainpostSettingsSource(_ relativePath: String) throws -> String {
        let repositoryRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        return try String(
            contentsOf: repositoryRoot
                .appendingPathComponent("Sources/PlainpostUI")
                .appendingPathComponent(relativePath),
            encoding: .utf8
        )
    }

    private func inbox(
        requiresAccountSetup: Bool = false,
        hasMoreRows: Bool = false,
        mailboxRevision: UInt64 = 0
    ) -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(
            chrome: preview.chrome,
            sidebarItems: preview.sidebarItems,
            classicRows: preview.classicRows,
            selectedThread: preview.selectedThread,
            aiIndexStatus: preview.aiIndexStatus,
            requiresAccountSetup: requiresAccountSetup,
            hasMoreRows: hasMoreRows,
            mailboxRevision: mailboxRevision
        )
    }

    private func inbox(rows: [MessageRowModel]) -> InboxViewModel {
        let base = InboxViewModel.loading(requiresAccountSetup: false)
        return InboxViewModel(
            chrome: base.chrome,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: SidebarUnreadCounts(rows: rows),
                pendingApprovalCount: 0
            ),
            classicRows: rows,
            selectedThread: base.selectedThread,
            aiIndexStatus: base.aiIndexStatus
        )
    }

    func testNativeMessageRowForwardsItsContextActionToTheProvidedSharedHandler() {
        var received: (InboxMailAction, String)?
        let row = MailMessageListRow(
            row: unreadRow(id: "msg_1"),
            selected: false,
            mailActions: .preview(),
            performMessageAction: { action, id in received = (action, id) }
        )

        row.perform(.archive)

        XCTAssertEqual(received?.0, .archive)
        XCTAssertEqual(received?.1, "msg_1")
    }

    func testNativeRowAccessibilityPresentationUsesThePrecomputedSenderIdentity() {
        let row = unreadRow(id: "msg_accessibility")
        let senderIdentity = MailSenderIdentity(
            sender: row.sender,
            displayName: row.senderDisplayName
        )

        let presentation = MessageRowPersistentAccessibilityPresentation.resolve(
            row: row,
            senderIdentity: senderIdentity,
            selected: false
        )

        XCTAssertEqual(
            presentation.label,
            "\(senderIdentity.displayName), \(row.subject)"
        )
        XCTAssertEqual(
            presentation.value,
            MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue(selected: false)
        )
    }

    func testOrdinaryRowRoutesActivationAndQuickActionsIndependently() {
        var openedMessageIDs: [String] = []
        var openedLabelMessageIDs: [String] = []
        var performedActions: [(InboxMailAction, String)] = []
        let row = MailMessageListRow(
            row: unreadRow(id: "msg_routing"),
            selected: true,
            widthClass: .wide,
            mailActions: .preview(),
            openMessage: { openedMessageIDs.append($0) },
            openLabelCommandCenter: { openedLabelMessageIDs.append($0.id) },
            performMessageAction: { performedActions.append(($0, $1)) }
        )

        row.perform(.archive)

        XCTAssertTrue(openedMessageIDs.isEmpty)
        XCTAssertEqual(performedActions.map(\.0), [.archive])
        XCTAssertEqual(performedActions.map(\.1), ["msg_routing"])

        row.openLabels()

        XCTAssertTrue(openedMessageIDs.isEmpty)
        XCTAssertEqual(openedLabelMessageIDs, ["msg_routing"])
        XCTAssertEqual(performedActions.map(\.0), [.archive])

        row.activate()

        XCTAssertEqual(openedMessageIDs, ["msg_routing"])
        XCTAssertEqual(performedActions.map(\.0), [.archive])
        XCTAssertEqual(
            row.controlPresentation,
            .siblingActivationReadStateAndQuickActions
        )
        XCTAssertFalse(row.controlPresentation.hasNestedButtons)
        XCTAssertFalse(row.controlPresentation.usesParentTapGesture)
        XCTAssertTrue(row.controlPresentation.supportsKeyboardActivation)
        XCTAssertTrue(row.controlPresentation.quickActionsAreKeyboardReachable)
    }

    func testUnreadToggleRoutesReadStateWithoutOpeningTheMessage() {
        var openedMessageIDs: [String] = []
        var performedActions: [(InboxMailAction, String)] = []
        let row = MailMessageListRow(
            row: unreadRow(id: "msg_toggle"),
            selected: false,
            widthClass: .wide,
            mailActions: .preview(),
            openMessage: { openedMessageIDs.append($0) },
            performMessageAction: { performedActions.append(($0, $1)) }
        )

        row.toggleReadState()

        XCTAssertTrue(openedMessageIDs.isEmpty)
        XCTAssertEqual(performedActions.map(\.0), [.markRead])
        XCTAssertEqual(performedActions.map(\.1), ["msg_toggle"])

        row.activate()

        XCTAssertEqual(openedMessageIDs, ["msg_toggle"])
        XCTAssertEqual(performedActions.map(\.0), [.markRead])
        XCTAssertEqual(
            row.controlPresentation,
            .siblingActivationReadStateAndQuickActions
        )
        XCTAssertFalse(row.controlPresentation.hasNestedButtons)
    }

    @MainActor
    func testUnreadToggleIsDisabledWhileTheMessageActionIsPending() async {
        let handler = ControlledInboxMailActionHandler()
        let actions = InboxMailActionViewModel(handler: handler)
        let actionTask = Task {
            await actions.perform(.markRead, messageID: "msg_pending_toggle")
        }
        await handler.waitUntilStarted()

        let row = MailMessageListRow(
            row: unreadRow(id: "msg_pending_toggle"),
            selected: false,
            mailActions: actions,
            performMessageAction: { _, _ in }
        )

        XCTAssertTrue(row.readStateToggleIsDisabled)

        await handler.succeed(
            .init(
                messageID: .init("msg_pending_toggle"),
                action: .markRead,
                seen: true
            )
        )
        _ = await actionTask.value

        XCTAssertFalse(row.readStateToggleIsDisabled)
    }

    func testLedgerMessageRowsRenderAtBothWidthClasses() {
        let model = unreadRow(id: "msg_ledger")
        for widthClass in [MailboxListWidthClass.wide, .narrow] {
            let row = MailMessageListRow(
                row: model,
                selected: widthClass == .wide,
                widthClass: widthClass,
                mailActions: .preview(),
                performMessageAction: { _, _ in }
            )
            evaluate(row)
            XCTAssertEqual(row.metadataSignals.items, [])
        }
    }

    func testSelectedLedgerRowsReplaceMetadataInsideAStableTrailingSlot() {
        let model = MessageRowModel(
            id: "msg_metadata",
            sender: "sender@example.com",
            subject: "Keep every trailing item",
            preview: "Actions must not replace metadata",
            category: .personal,
            categoryLabel: "Personal",
            smartPriority: .high,
            requiresAction: true,
            isUnread: true,
            isPinned: true,
            dateLabel: "10:45",
            actions: MessageRowActionModel.defaultActions(isUnread: true),
            threadMessageCount: 3
        )

        for widthClass in [MailboxListWidthClass.wide, .narrow] {
            let row = MailMessageListRow(
                row: model,
                selected: true,
                widthClass: widthClass,
                mailActions: .preview(),
                performMessageAction: { _, _ in }
            )

            // Selection alone keeps the resting state; the actions come under the pointer.
            XCTAssertFalse(row.trailingMetadataPresentation.showsQuickActions)
            XCTAssertEqual(
                row.trailingMetadataPresentation.signals.items.map(\.accessibilityLabel),
                ["High priority", "Needs action"]
            )
            XCTAssertTrue(row.trailingMetadataPresentation.isPinned)
            XCTAssertEqual(row.trailingMetadataPresentation.threadMessageCount, 3)
            XCTAssertEqual(row.trailingMetadataPresentation.dateLabel, "10:45")
            evaluate(row)
        }

        let doneLabel = "Done"
        XCTAssertEqual(
            MailMessageListRow.quickActionAccessibilityLabels(hasEffectiveLabels: false),
            [doneLabel, "Add a label", "Delete"]
        )
        XCTAssertEqual(
            MailMessageListRow.quickActionAccessibilityLabels(hasEffectiveLabels: true),
            [doneLabel, "Add or remove labels", "Delete"]
        )
        XCTAssertTrue(
            MailMessageListRow.resolveShowsQuickActions(
                hovered: false,
                hasQuickActionFocus: true
            )
        )
        XCTAssertEqual(
            MailMessageListRow.accessibilityHierarchy,
            .containActionControls
        )
    }

    #if os(macOS)
    @MainActor
    func testLedgerRowBuildsQuickActionControlsOnlyWhenActive() {
        let inactiveRow = MailMessageListRow(
            row: unreadRow(id: "msg_inactive_actions"),
            selected: false,
            widthClass: .wide,
            mailActions: .preview(),
            performMessageAction: { _, _ in }
        )
        // Selection alone shows the resting state; the keyboard asking for the actions (the
        // label center's close) builds them.
        let focus = MailboxRowQuickActionFocusCoordinator()
        focus.requestLabelFocus(for: "msg_active_actions")
        let activeRow = MailMessageListRow(
            row: unreadRow(id: "msg_active_actions"),
            selected: true,
            widthClass: .wide,
            mailActions: .preview(),
            quickActionFocus: focus,
            performMessageAction: { _, _ in }
        )
        let quickActionType = String(
            reflecting: MailboxRowHoverActionBar.self
        )
        let inactiveTypes = reflectedViewNodes(in: inactiveRow.body)
            .map(\.typeName)
        let activeTypes = reflectedViewNodes(in: activeRow.body).map(\.typeName)

        XCTAssertFalse(
            inactiveTypes.contains(quickActionType),
            "An inactive row must not construct its hidden quick-action controls."
        )
        XCTAssertTrue(
            activeTypes.contains(quickActionType),
            "An active row must construct its quick-action controls."
        )
    }
    #endif

    #if os(macOS)
    @MainActor
    func testRequestedLabelFocusBuildsActionsAndConsumesTheRequest() {
        let focus = MailboxRowQuickActionFocusCoordinator()
        focus.requestLabelFocus(for: "msg_restore_label_focus")
        let row = MailMessageListRow(
            row: unreadRow(id: "msg_restore_label_focus"),
            selected: false,
            widthClass: .wide,
            mailActions: .preview(),
            quickActionFocus: focus,
            performMessageAction: { _, _ in }
        )

        let hosted = hostFixedWidth(row, width: 1_000)
        RunLoop.current.run(until: Date().addingTimeInterval(0.05))
        hosted.hostingView.layoutSubtreeIfNeeded()
        XCTAssertNil(focus.requestedLabelMessageID)
    }
    #endif

    #if os(macOS)
    @MainActor
    func testSelectedMacRowDrawsAccentFillAndLeadingBarOnly() throws {
        func pixels(selected: Bool) throws -> NSBitmapImageRep {
            let renderer = ImageRenderer(
                content: MailMessageListRow(
                    row: unreadRow(id: "msg_selection"), selected: selected, widthClass: .wide,
                    mailActions: .preview(), performMessageAction: { _, _ in }
                )
                .frame(width: 600, height: 36)
            )
            renderer.scale = 1
            let image = try XCTUnwrap(renderer.cgImage)
            return NSBitmapImageRep(cgImage: image)
        }
        let selected = try pixels(selected: true)
        let plain = try pixels(selected: false)
        func alpha(_ rep: NSBitmapImageRep, _ x: Int) -> CGFloat { rep.colorAt(x: x, y: 4)?.alphaComponent ?? 0 }
        let barWidth = Int(PlainpostTokens.Shell.selectionBarWidth)
        XCTAssertGreaterThan(alpha(selected, barWidth - 1), 0.95, "the bar is opaque accent")
        XCTAssertGreaterThan(alpha(selected, 300), 0.05, "the fill covers the row")
        XCTAssertLessThan(alpha(selected, 300), 0.5)
        XCTAssertLessThan(alpha(selected, barWidth - 1) - alpha(selected, 300), 1)
        XCTAssertEqual(alpha(plain, barWidth - 1), 0, accuracy: 0.01)
        XCTAssertEqual(alpha(plain, 300), 0, accuracy: 0.01)
    }
    #endif

    func testSelectedSoftLedgerRowsKeepAdaptiveAndSemanticForegroundRoles() {
        let presentation = MailboxRowForegroundPresentation.resolve(
            selected: true
        )

        XCTAssertEqual(presentation.primary, .adaptivePrimary)
        XCTAssertEqual(presentation.secondary, .adaptiveSecondary)
        XCTAssertEqual(presentation.unread, .accent)
        XCTAssertEqual(presentation.pinned, .warning)
        XCTAssertTrue(presentation.preservesSemanticSignalColors)
    }

    func testNativeMessageRowExposesTheSameVisibleSignalsAsItsAccessibilityValue() {
        let row = MessageRowModel(
            id: "msg_priority",
            sender: "sender@example.com",
            subject: "Review today",
            preview: "Please respond",
            category: .personal,
            categoryLabel: "Personal",
            smartPriority: .high,
            requiresAction: true,
            isUnread: true,
            isPinned: false,
            dateLabel: "10:00",
            actions: []
        )
        let nativeRow = MailMessageListRow(
            row: row,
            selected: false,
            mailActions: .preview(),
            performMessageAction: { _, _ in }
        )

        XCTAssertEqual(
            nativeRow.metadataSignals.items.map(\.accessibilityLabel),
            ["High priority", "Needs action"]
        )
        XCTAssertTrue(MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue(selected: false).contains("High priority"))
        XCTAssertTrue(MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: []).accessibilityValue(selected: false).contains("Needs action"))
    }

    private func nativeMessageListColumn(
        searchQuery: String,
        hasMoreRows: Bool = false,
        isLoadingMore: Bool = false,
        disabledMailboxSync: DisabledMailboxSyncPresentation? = nil
    ) -> MailMessageListColumn {
        MailMessageListColumn(
            viewModel: inbox(requiresAccountSetup: false, hasMoreRows: hasMoreRows),
            destination: .smartInbox,
            searchQuery: searchQuery,
            selectedMessageID: .constant(nil),
            mailActions: .preview(),
            performMessageAction: { _, _ in },
            isLoadingMore: isLoadingMore,
            loadMore: {},
            disabledMailboxSync: disabledMailboxSync,
            enableMailboxSync: {}
        )
    }

    func testNativeMessageListExposesToolbarHeaderPresentation() {
        let column = nativeMessageListColumn(
            searchQuery: ""
        )

        XCTAssertEqual(column.headerPresentation.title, "Smart Inbox")
        XCTAssertTrue(
            column.headerPresentation.conversationCountLabel
                .hasSuffix(" conversations")
        )
    }

    func testCompactMailboxToolbarPiecesConstructIndependently() {
        let presentation = MailboxHeaderPresentation(
            title: "Smart Inbox",
            conversationCountLabel: "480 conversations"
        )

        evaluate(MailboxHeaderIdentity(presentation: presentation))
    }

    private func unreadRow(id: String) -> MessageRowModel {
        MessageRowModel(
            id: id,
            sender: "sender@example.com",
            subject: id,
            preview: id,
            category: .personal,
            categoryLabel: "Personal",
            isUnread: true,
            isPinned: false,
            dateLabel: "",
            actions: MessageRowActionModel.defaultActions(isUnread: true)
        )
    }

    private func accountSetup(status: AccountSetupStatus) -> AccountSetupViewModel {
        AccountSetupViewModel(
            setup: SmokeAccountSetupService(),
            displayName: "Personal",
            email: "me@example.com",
            imapHost: "imap.example.com",
            imapPort: "993",
            smtpHost: "smtp.example.com",
            smtpPort: "587",
            username: "me@example.com",
            status: status,
            lastConnectedEmail: status == .connected(accountID: "acc_preview") ? "me@example.com" : nil,
            account: status == .connected(accountID: "acc_preview")
                ? Account(
                    id: AccountID("acc_preview"),
                    displayName: "Personal",
                    email: EmailAddress("me@example.com"),
                    imapHost: "imap.example.com",
                    imapPort: 993,
                    smtpHost: "smtp.example.com",
                    smtpPort: 587
                )
                : nil
        )
    }
}

@MainActor
private final class MailboxActionPresentationHarness {
    let actions: InboxMailActionViewModel
    let mutations = OptimisticMutationCoordinator<String>()
    let snapshot: InboxViewModelSnapshotStore
    private let overlayState: MailboxOverlayState
    private(set) var selectedMessageID: String?

    init(model: InboxViewModel, handler: InboxMailActionHandling, selectedMessageID: String?) {
        let overlayState = MailboxOverlayState()
        self.actions = InboxMailActionViewModel(handler: handler)
        self.overlayState = overlayState
        self.snapshot = InboxViewModelSnapshotStore(
            initialModel: model,
            provider: { _ in model },
            projector: { OptimisticMailboxProjection.project($0, overlays: overlayState.overlays) }
        )
        self.selectedMessageID = selectedMessageID
    }

    func perform(_ action: InboxMailAction, messageID: String) {
        let token = mutations.begin(for: messageID)
        let priorSelection = selectedMessageID
        overlayState.overlays[messageID] = .init(rowID: messageID, action: action)
        if action == .archive || action == .delete {
            selectedMessageID = nil
        }
        snapshot.reproject()

        Task {
            switch await actions.perform(action, messageID: messageID) {
            case .succeeded:
                guard mutations.resolve(token, as: .committed) == .committed else { return }
                overlayState.overlays[messageID] = nil
            case .failed:
                guard mutations.resolve(token, as: .rolledBack) == .rolledBack else { return }
                overlayState.overlays[messageID] = nil
                if selectedMessageID == nil {
                    selectedMessageID = priorSelection
                }
                snapshot.reproject()
            }
        }
    }
}

private final class MailboxOverlayState {
    var overlays: [String: OptimisticMailboxOverlay] = [:]
}

private actor ControlledInboxMailActionHandler: InboxMailActionHandling {
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var resultContinuation: CheckedContinuation<InboxMailActionResult, Error>?
    private var hasStarted = false

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        hasStarted = true
        let waiters = startWaiters
        startWaiters.removeAll()
        waiters.forEach { $0.resume() }
        return try await withCheckedThrowingContinuation { resultContinuation = $0 }
    }

    func waitUntilStarted() async {
        guard !hasStarted else { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func succeed(_ result: InboxMailActionResult) {
        resultContinuation?.resume(returning: result)
        resultContinuation = nil
    }
}

private actor SuspendedInboxLoadMoreProvider {
    let model: InboxViewModel
    private(set) var requestCount = 0
    private var requestWaiters: [(Int, CheckedContinuation<Void, Never>)] = []
    private var resultContinuation: CheckedContinuation<InboxViewModel, Never>?

    init(model: InboxViewModel) {
        self.model = model
    }

    func load() async -> InboxViewModel {
        requestCount += 1
        resumeRequestWaiters()
        return await withCheckedContinuation { resultContinuation = $0 }
    }

    func waitForRequestCount(_ expected: Int) async {
        guard requestCount < expected else { return }
        await withCheckedContinuation { requestWaiters.append((expected, $0)) }
    }

    func resume() {
        resultContinuation?.resume(returning: model)
        resultContinuation = nil
    }

    private func resumeRequestWaiters() {
        let ready = requestWaiters.filter { requestCount >= $0.0 }
        requestWaiters.removeAll { requestCount >= $0.0 }
        ready.forEach { $0.1.resume() }
    }
}

private func smokeDeletionAccount(id: String, email: String) -> Account {
    Account(
        id: AccountID(id),
        displayName: id,
        email: EmailAddress(email),
        username: email,
        imapHost: "imap.example.com",
        smtpHost: "smtp.example.com"
    )
}

private final class SmokeAccountList: @unchecked Sendable {
    private let lock = NSLock()
    private let accounts: [Account]

    init(_ accounts: [Account]) {
        self.accounts = accounts
    }

    func load() -> [Account] {
        lock.withLock { accounts }
    }
}

private actor SuspendedSettingsAccountDeleter {
    private(set) var requestCount = 0
    private var started = false
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var completion: CheckedContinuation<Void, Never>?

    func delete(_ accountID: AccountID) async {
        _ = accountID
        requestCount += 1
        started = true
        let waiters = startWaiters
        startWaiters.removeAll()
        waiters.forEach { $0.resume() }
        await withCheckedContinuation { completion = $0 }
    }

    func waitUntilStarted() async {
        guard !started else { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func succeed() {
        completion?.resume()
        completion = nil
    }
}

private struct SmokeRouteDetector: ProviderDetecting {
    let route: MailSetupRoute
    func route(for email: EmailAddress) async -> MailSetupRoute { route }
}

private struct SmokeAccountSetupService: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest,
        progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        AccountSetupResult(
            account: Account(
                id: AccountID("acc_preview"),
                displayName: request.displayName,
                email: request.email,
                imapHost: request.imapHost,
                imapPort: request.imapPort,
                smtpHost: request.smtpHost,
                smtpPort: request.smtpPort
            ),
            imapVerified: true,
            smtpVerified: true
        )
    }

    func syncInbox(
        for account: Account,
        progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}
