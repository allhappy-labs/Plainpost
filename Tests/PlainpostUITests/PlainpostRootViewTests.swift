#if os(macOS)
import AppKit
#endif
import SwiftUI
import XCTest
import PlainpostAI
import PlainpostCore
import PlainpostOperations
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class PlainpostRootViewTests: XCTestCase {
    func testSettingsWorkspaceRequiresRealRulesAndLabels() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostRootViewTests.swift",
            with: "Sources/PlainpostUI/PlainpostSettingsViews.swift"))
        XCTAssertFalse(source.contains("mailRules: MailRulesViewModel = .preview()"))
        XCTAssertFalse(source.contains("mailLabels: MailLabelsViewModel = .preview()"))
        let app = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostRootViewTests.swift",
            with: "Sources/PlainpostApp/PlainpostApp.swift"))
        XCTAssertTrue(app.contains(".notificationPermission("))
    }

    #if os(macOS)
    /// While onboarding shows its pages the window is onboarding, not the mail shell; when it
    /// finishes, the shell appears.
    func testRootShowsOnboardingInsteadOfShellWhilePages() async throws {
        let suite = "root-onboarding-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        var hasAccounts = false
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { hasAccounts })
        onboarding.start()
        var inputs = PlainpostRootView.Inputs(settingsSection: nil, destination: nil, viewModel: .designPreview())
        inputs.onboarding = onboarding
        let root = PlainpostRootView(session: MailSession.make(viewModel: .designPreview()), inputs: inputs)
        let host = AcceptanceHost(root, size: NSSize(width: 1_200, height: 800))
        defer { host.close() }

        let welcome = await host.waitFor(seconds: 4) { $0.contains { HostedAX.identifier($0) == "onboarding.welcome.start" } }
        XCTAssertTrue(welcome, host.axDump().joined(separator: "\n"))
        XCTAssertNil(host.element(identifier: "shell.rail.mail"), "no mail shell behind onboarding")

        try await host.press(identifier: "onboarding.welcome.start")
        let addEmail = await host.waitFor(seconds: 4) { elements in
            ["setup.provider.google", "setup.provider.microsoft", "setup.provider.other", "onboarding.back", "onboarding.dots"].allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(addEmail, host.axDump().joined(separator: "\n"))
        XCTAssertEqual(onboarding.step, .addEmail)
        XCTAssertNil(host.element(identifier: "onboarding.skip"), "Add your email can't be skipped")
        XCTAssertNil(host.element(identifier: "onboarding.addEmail.continue"), "no Continue without an account")

        // An account appears (the store's account change reaches the gate).
        hasAccounts = true
        onboarding.accountsChanged()
        try await host.press(identifier: "onboarding.back")
        try await host.press(identifier: "onboarding.welcome.start")
        let continues = await host.waitFor(seconds: 4) { $0.contains { HostedAX.identifier($0) == "onboarding.addEmail.continue" } }
        XCTAssertTrue(continues, host.axDump().joined(separator: "\n"))
        try await host.press(identifier: "onboarding.addEmail.continue")
        XCTAssertEqual(onboarding.step, .ai)
        let skip = await host.waitFor(seconds: 4) { $0.contains { HostedAX.identifier($0) == "onboarding.skip" } }
        XCTAssertTrue(skip, host.axDump().joined(separator: "\n"))

        onboarding.finish()
        let shell = await host.waitFor(seconds: 6) { elements in
            elements.contains { HostedAX.identifier($0) == "shell.rail.mail" }
                && !elements.contains { HostedAX.identifier($0)?.hasPrefix("onboarding.") == true }
        }
        XCTAssertTrue(shell, host.axDump().joined(separator: "\n"))
    }
    #endif

    func testSettingsReceivesTheDeviceAccount() throws {
        let session = DeviceAccountModel()
        let root = PlainpostRootView(
            viewModel: .designPreview(),
            deviceAccount: session,
            initialDestination: .settings,
            initialSettingsSection: .syncNode
        )

        let mailSession = try XCTUnwrap(
            Mirror(reflecting: root).children.first {
                $0.label == "_session"
            }?.value as? StateObject<MailSession>
        ).wrappedValue
        let stored = try XCTUnwrap(mailSession.deviceAccount)
        XCTAssertTrue(stored === session)
    }

    #if os(macOS)
    func testSettingsWindowLanguageChangeImmediatelyResetsExistingReaderTranslation() async {
        let languageSettings = TranslationLanguageSettingsViewModel(
            options: [
                .init(id: "de", localizedName: "German"),
                .init(id: "en", localizedName: "English"),
            ]
        )
        let message = ThreadMessageModel(
            id: "shared-settings-translation",
            sender: "sender@example.com",
            body: .plainText("Original")
        )
        let translation = ThreadTranslationViewModel(
            handler: RootTranslationHandler(
                providerID: "foundation",
                modelID: "apple-foundation-system",
                cachedBodies: [message.id: "Translated"]
            )
        )
        let applicationState = PlainpostAppTranslationState(
            languageSettings: languageSettings
        )
        await translation.prepare(
            messages: [message],
            configuration: ThreadTranslationConfiguration(
                targetLanguageID: "en",
                targetLanguageName: "English"
            )
        )
        XCTAssertEqual(translation.actionTitle, "Show Translation")

        let root = PlainpostRootView(
            translationSettings: applicationState.languageSettings,
            threadTranslation: translation
        )
        let readerTranslationIdentity = ObjectIdentifier(translation)
        let hostingView = NSHostingView(
            rootView: AnyView(root.frame(width: 900, height: 640))
        )
        hostingView.frame = NSRect(x: 0, y: 0, width: 900, height: 640)
        hostingView.layoutSubtreeIfNeeded()

        applicationState.languageSettings.selectLanguage("de")
        for _ in 0..<20 where translation.actionTitle != "Translate" {
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(10))
        }

        XCTAssertEqual(applicationState.languageSettings.selectedLanguageID, "de")
        XCTAssertEqual(translation.actionTitle, "Translate")
        XCTAssertEqual(
            ObjectIdentifier(translation),
            readerTranslationIdentity
        )
    }
    #endif

    func testProviderAndLanguageChangesKeepTranslationConfigurationScoped() async {
        let message = ThreadMessageModel(
            id: "root-translation",
            sender: "sender@example.com",
            body: .plainText("Original")
        )
        let configuration = ThreadTranslationConfiguration(
            targetLanguageID: "de",
            targetLanguageName: "German"
        )
        let cachedHandler = RootTranslationHandler(
            providerID: "foundation",
            modelID: "apple-foundation-system",
            cachedBodies: [message.id: "Übersetzt"]
        )
        let replacementHandler = RootTranslationHandler(
            providerID: "ollama",
            modelID: "ollama:qwen3:8b"
        )
        let translation = ThreadTranslationViewModel(handler: cachedHandler)
        await translation.prepare(messages: [message], configuration: configuration)
        XCTAssertEqual(translation.actionTitle, "Show Translation")

        var assistantProviders: [String] = []
        var askMailProviders: [String] = []
        var translationProviders: [String] = []
        PlainpostRootView.applyAIProviderChange(
            providerID: "ollama",
            aiAssistant: .preview(),
            askMail: .preview(),
            threadTranslation: translation,
            configureAIAssistant: { _, providerID in
                assistantProviders.append(providerID)
            },
            configureAskMail: { _, providerID in
                askMailProviders.append(providerID)
            },
            configureThreadTranslation: { viewModel, providerID in
                translationProviders.append(providerID)
                viewModel.configure(handler: replacementHandler)
            }
        )

        XCTAssertEqual(assistantProviders, ["ollama"])
        XCTAssertEqual(askMailProviders, ["ollama"])
        XCTAssertEqual(translationProviders, ["ollama"])
        XCTAssertEqual(translation.actionTitle, "Translate")

        translation.configure(handler: cachedHandler)
        await translation.prepare(messages: [message], configuration: configuration)
        XCTAssertEqual(translation.actionTitle, "Show Translation")
        PlainpostRootView.applyTranslationLanguageChange(
            threadTranslation: translation
        )

        XCTAssertEqual(translation.actionTitle, "Translate")
        XCTAssertEqual(assistantProviders, ["ollama"])
        XCTAssertEqual(askMailProviders, ["ollama"])
        XCTAssertEqual(translationProviders, ["ollama"])
    }

    func testTranslationPreparationIdentityIncludesMessageOrderLanguageProviderAndModel() {
        let base = ThreadTranslationPreparationID(
            orderedMessageIDs: ["first", "second"],
            orderedSourceFingerprints: ["source-first", "source-second"],
            targetLanguageID: "de",
            providerID: "foundation",
            modelID: "apple-foundation-system"
        )

        XCTAssertNotEqual(
            base,
            ThreadTranslationPreparationID(
                orderedMessageIDs: ["second", "first"],
                orderedSourceFingerprints: ["source-second", "source-first"],
                targetLanguageID: "de",
                providerID: "foundation",
                modelID: "apple-foundation-system"
            )
        )
        XCTAssertNotEqual(
            base,
            ThreadTranslationPreparationID(
                orderedMessageIDs: ["first", "second"],
                orderedSourceFingerprints: ["source-first", "source-second"],
                targetLanguageID: "fr",
                providerID: "foundation",
                modelID: "apple-foundation-system"
            )
        )
        XCTAssertNotEqual(
            base,
            ThreadTranslationPreparationID(
                orderedMessageIDs: ["first", "second"],
                orderedSourceFingerprints: ["source-first", "source-second"],
                targetLanguageID: "de",
                providerID: "ollama",
                modelID: "ollama:qwen3:8b"
            )
        )
        XCTAssertNotEqual(
            base,
            ThreadTranslationPreparationID(
                orderedMessageIDs: ["first", "second"],
                orderedSourceFingerprints: ["source-first", "source-second-refreshed"],
                targetLanguageID: "de",
                providerID: "foundation",
                modelID: "apple-foundation-system"
            )
        )
    }

    @MainActor
    func testScopedLabelCenterOwnsTheModalAndRestoresSourceFocusOnClose() {
        let global = CommandCenterViewModel.preview()
        let labels = MessageLabelCommandCenterViewModel()
        let focus = MailboxRowQuickActionFocusCoordinator()
        let lifecycle = MailboxCommandSurfaceLifecycle(
            globalCommandCenter: global,
            labelCommandCenter: labels,
            quickActionFocus: focus
        )
        global.open()

        lifecycle.openLabels(
            for: MessageRowModel(
                id: "m1",
                sender: "sender@example.com",
                subject: "Subject",
                preview: "Preview",
                category: .personal,
                categoryLabel: "Personal",
                isUnread: true,
                isPinned: false,
                dateLabel: "10:00",
                actions: []
            )
        )

        XCTAssertTrue(labels.isPresented)
        XCTAssertFalse(global.isPresented)

        lifecycle.closeLabels(restoringFocus: true)

        XCTAssertFalse(labels.isPresented)
        XCTAssertEqual(focus.requestedLabelMessageID, "m1")
    }

    @MainActor
    func testGlobalCenterAndMailboxInvalidationDismissScopedLabelsWithoutStaleFocus() {
        let global = CommandCenterViewModel.preview()
        let labels = MessageLabelCommandCenterViewModel()
        let focus = MailboxRowQuickActionFocusCoordinator()
        let lifecycle = MailboxCommandSurfaceLifecycle(
            globalCommandCenter: global,
            labelCommandCenter: labels,
            quickActionFocus: focus
        )
        let row = MessageRowModel(
            id: "m1",
            sender: "sender@example.com",
            subject: "Subject",
            preview: "Preview",
            category: .personal,
            categoryLabel: "Personal",
            isUnread: true,
            isPinned: false,
            dateLabel: "10:00",
            actions: []
        )

        lifecycle.openLabels(for: row)
        lifecycle.openGlobalCommandCenter()

        XCTAssertFalse(labels.isPresented)
        XCTAssertTrue(global.isPresented)
        XCTAssertNil(focus.requestedLabelMessageID)

        global.close()
        lifecycle.openLabels(for: row)
        lifecycle.invalidateMailboxSource(
            availableMessageIDs: ["another-message"]
        )

        XCTAssertFalse(labels.isPresented)
        XCTAssertNil(focus.requestedLabelMessageID)
    }

    func testScopedCommandCenterTransitionHonorsReducedMotion() {
        XCTAssertEqual(
            MailboxCommandSurfaceTransition.resolve(reduceMotion: true),
            .opacityOnly
        )
        XCTAssertEqual(
            MailboxCommandSurfaceTransition.resolve(reduceMotion: false),
            .scaleAndOpacity
        )
    }

    func testDesignPreviewCanSelectARealListRowWithoutOpeningTheReader() {
        let listSelection = PlainpostDesignPreviewMailboxSelection.resolve(
            initialReaderMessageID: nil,
            initialListSelectedMessageID: "jessica-intro"
        )
        let readerSelection = PlainpostDesignPreviewMailboxSelection.resolve(
            initialReaderMessageID: "reader-message",
            initialListSelectedMessageID: "list-message"
        )

        XCTAssertEqual(listSelection.selectedMessageID, "jessica-intro")
        XCTAssertNil(listSelection.readerMessageID)
        XCTAssertEqual(readerSelection.selectedMessageID, "reader-message")
        XCTAssertEqual(readerSelection.readerMessageID, "reader-message")
    }

    func testDesignPreviewCanTargetOneMailboxRowForDeterministicHover() {
        XCTAssertNil(
            MailAccessibilityPreviewOverrides().hoveredMailboxRowID
        )
        XCTAssertNil(
            MailAccessibilityPreviewOverrides().hoveredReadStateMessageID
        )
        XCTAssertEqual(
            MailAccessibilityPreviewOverrides(
                hoveredMailboxRowID: "message-hovered",
                hoveredReadStateMessageID: "read-state-hovered"
            ).hoveredMailboxRowID,
            "message-hovered"
        )
        XCTAssertEqual(
            MailAccessibilityPreviewOverrides(
                hoveredReadStateMessageID: "read-state-hovered"
            ).hoveredReadStateMessageID,
            "read-state-hovered"
        )
    }

    #if os(macOS)
    func testMailMessageListRowConsumesTargetedPreviewHoverOverride() throws {
        let row = MessageRowModel(
            id: "message-hovered",
            sender: "sender@example.com",
            subject: "Keep the preview visible",
            preview: "Quick actions belong only to this row.",
            category: .personal,
            categoryLabel: "Personal",
            isUnread: true,
            isPinned: false,
            dateLabel: "10:24",
            actions: MessageRowActionModel.defaultActions(isUnread: true)
        )

        func renderedRow(hoveredMailboxRowID: String?) throws -> Data {
            let renderer = ImageRenderer(
                content: MailMessageListRow(
                    row: row,
                    selected: false,
                    widthClass: .wide,
                    mailActions: .preview(),
                    performMessageAction: { _, _ in }
                )
                .mailAccessibilityPreview(
                    hoveredMailboxRowID: hoveredMailboxRowID
                )
                .frame(width: 1_000, height: 52)
            )
            renderer.proposedSize = ProposedViewSize(width: 1_000, height: 52)
            return try XCTUnwrap(renderer.nsImage?.tiffRepresentation)
        }

        let targeted = try renderedRow(hoveredMailboxRowID: row.id)
        let untargeted = try renderedRow(hoveredMailboxRowID: "another-message")

        XCTAssertNotEqual(
            targeted,
            untargeted,
            "The actual row must consume the environment override and render its Archive/Snooze/Star hover bar (MailboxRowHoverActionBar) only for its ID."
        )
    }
    #endif

    #if os(macOS)
    /// Under ⌘K (or any palette) the hovered row shows no actions: the r2 capture had ✓ ⏱ ☆
    /// on the Priya row behind the palette. A selected row shows its resting state anyway.
    func testAPaletteOverTheListHidesTheHoveredRowsActions() throws {
        let row = MessageRowModel(
            id: "message-focused", sender: "sender@example.com", subject: "S", preview: "P",
            category: .personal, categoryLabel: "Personal", isUnread: true, isPinned: false,
            dateLabel: "10:24", actions: MessageRowActionModel.defaultActions(isUnread: true)
        )
        func pixels(_ overrides: MailAccessibilityPreviewOverrides, selected: Bool) throws -> NSBitmapImageRep {
            let renderer = ImageRenderer(
                content: MailMessageListRow(
                    row: row, selected: selected, widthClass: .wide, mailActions: .preview(),
                    performMessageAction: { _, _ in }
                )
                .environment(\.mailAccessibilityPreviewOverrides, overrides)
                // Pinned, so no render reads the machine: the selected fill is a dynamic color.
                .environment(\.colorScheme, .light)
                .frame(width: 1_000, height: 36)
            )
            renderer.scale = 1
            return NSBitmapImageRep(cgImage: try XCTUnwrap(renderer.cgImage))
        }
        let covered = MailAccessibilityPreviewOverrides(hoveredMailboxRowID: row.id).suppressingRowHover()
        XCTAssertTrue(covered.suppressesRowHover)
        XCTAssertFalse(MailAccessibilityPreviewOverrides(hoveredMailboxRowID: row.id).suppressesRowHover)
        let hovered = try pixels(MailAccessibilityPreviewOverrides(hoveredMailboxRowID: row.id), selected: true)
        let underPalette = try pixels(covered, selected: true)
        // At rest: the pointer on another row, stated rather than read from the live hover
        // (`onHover`), which every other render here overrides.
        let resting = try pixels(MailAccessibilityPreviewOverrides(hoveredMailboxRowID: "another-row"), selected: true)
        let slot = Int(MailboxListMetrics.trailingActionSlotWidth)
        let actions = (1_000 - 12 - slot)..<(1_000 - 12)
        func differs(_ a: NSBitmapImageRep, _ b: NSBitmapImageRep) -> Bool {
            RenderedRowPixels.differ(a, b, columns: actions, rows: 0..<36)
        }
        // All three rows are selected (the same fill): only the actions come and go.
        XCTAssertTrue(differs(hovered, underPalette), "the hovered row's actions go while a palette covers the list")
        XCTAssertFalse(differs(resting, underPalette), "under the palette the row shows its resting state")
    }

    func testTargetedHoverShowsTheActionsInPlaceOfTheTime() throws {
        let row = MessageRowModel(
            id: "message-hovered", sender: "sender@example.com", subject: "S", preview: "P",
            category: .personal, categoryLabel: "Personal", isUnread: true, isPinned: false,
            dateLabel: "10:24", actions: MessageRowActionModel.defaultActions(isUnread: true)
        )
        func pixels(hovered: String) throws -> NSBitmapImageRep {
            let renderer = ImageRenderer(
                content: MailMessageListRow(
                    // Selected in both: an unselected row under the pointer also gets the
                    // hover fill across its width, which is meant to change; the selected fill
                    // is the same either way, so only the slot's content can differ.
                    row: row, selected: true, widthClass: .wide, mailActions: .preview(),
                    performMessageAction: { _, _ in }
                )
                .mailAccessibilityPreview(hoveredMailboxRowID: hovered)
                .frame(width: 1_000, height: 36)
            )
            renderer.scale = 1
            return NSBitmapImageRep(cgImage: try XCTUnwrap(renderer.cgImage))
        }
        let on = try pixels(hovered: row.id)
        let off = try pixels(hovered: "another")
        func differs(_ xs: Range<Int>) -> Bool {
            RenderedRowPixels.differ(on, off, columns: xs, rows: 0..<36)
        }
        // The actions take the state slot (star and time) at the trailing edge; the count lane
        // and everything left of it stay put.
        let slot = Int(MailboxListMetrics.trailingActionSlotWidth)
        XCTAssertTrue(differs((1_000 - 12 - slot)..<(1_000 - 12)), "MailboxRowHoverActionBar shows in the state slot")
        XCTAssertFalse(differs(0..<(1_000 - 12 - slot - 2)), "nothing left of the state slot changes")
    }
    #endif

    #if os(macOS)
    func testMailMessageListRowConsumesTargetedReadStateHoverOverride() throws {
        let row = MessageRowModel(
            id: "read-state-hovered",
            sender: "sender@example.com",
            subject: "Preview the read-state action",
            preview: "The unread dot should become an eye.",
            category: .personal,
            categoryLabel: "Personal",
            isUnread: true,
            isPinned: false,
            dateLabel: "10:25",
            actions: MessageRowActionModel.defaultActions(isUnread: true)
        )

        func renderedRow(hoveredReadStateMessageID: String?) throws -> Data {
            let renderer = ImageRenderer(
                content: MailMessageListRow(
                    row: row,
                    selected: false,
                    widthClass: .wide,
                    mailActions: .preview(),
                    performMessageAction: { _, _ in },
                    // A row that shows the read state previews its toggle's hover.
                    showsReadState: true
                )
                .mailAccessibilityPreview(
                    hoveredReadStateMessageID: hoveredReadStateMessageID
                )
                .frame(width: 1_000, height: 52)
            )
            renderer.proposedSize = ProposedViewSize(width: 1_000, height: 52)
            return try XCTUnwrap(renderer.nsImage?.tiffRepresentation)
        }

        let targeted = try renderedRow(hoveredReadStateMessageID: row.id)
        let untargeted = try renderedRow(
            hoveredReadStateMessageID: "another-message"
        )

        // The Mac row leads with a plain read dot (`MailboxUnreadDot`), not the read-state
        // toggle: U and the row's menu mark read or unread, so a targeted read-state hover has
        // no eye preview to draw and the row renders the same.
        XCTAssertEqual(
            targeted,
            untargeted,
            "the Mac's read dot is not a hover control"
        )
        XCTAssertTrue(MailboxListMetrics.showsReadDot, "the Mac's rows lead with the read dot's gutter; there is no avatar")
    }
    #endif

    func testUnavailableAIGenerationSkipsAutomaticSmartInboxRefresh() {
        XCTAssertFalse(
            PlainpostAIGenerationPolicy.isAvailable(
                isIOS: true, foundationAvailability: .requiresNewerOS
            )
        )
        XCTAssertTrue(
            PlainpostAIGenerationPolicy.isAvailable(
                isIOS: true, foundationAvailability: .available
            )
        )
        XCTAssertTrue(
            PlainpostAIGenerationPolicy.isAvailable(
                isIOS: false, foundationAvailability: .requiresNewerOS
            )
        )
        XCTAssertFalse(
            PlainpostRootView.shouldRefreshSmartInboxAfterAccountConnection(
                isRerunActive: false,
                aiGenerationAvailable: false
            )
        )
        XCTAssertTrue(
            PlainpostRootView.shouldRefreshSmartInboxAfterAccountConnection(
                isRerunActive: false,
                aiGenerationAvailable: true
            )
        )
    }

    func testMailboxUsesTwoColumnsWhileUtilitiesKeepThree() {
        #if os(macOS)
        XCTAssertEqual(PlainpostRootWorkspacePresentation.resolve(for: .scheduledMail), .sidebarAndWorkspace, "one list across the work area")
        #endif
        XCTAssertEqual(
            PlainpostRootWorkspacePresentation.resolve(for: .mailbox),
            .sidebarAndWorkspace
        )
        XCTAssertEqual(
            PlainpostRootWorkspacePresentation.resolve(for: .settings),
            .sidebarContentAndDetail
        )
        #if os(macOS)
        XCTAssertEqual(PlainpostRootWorkspacePresentation.resolve(for: .approvalQueue), .sidebarAndWorkspace,
                       "the requests and the review in the mail shell's work area")
        #else
        XCTAssertEqual(
            PlainpostRootWorkspacePresentation.resolve(for: .approvalQueue),
            .sidebarContentAndDetail
        )
        #endif
    }

    /// On the Mac both layouts lead with the shell's rail-and-drawer column, and the floating
    /// drawer opens over the mail (the workspace, or the utilities' content column).
    func testMacSplitViewsLeadWithTheShellSidebar() throws {
        let source = try rootViewSource()
        let start = try XCTUnwrap(source.range(of: "private func mailboxSplitView(viewModel: InboxViewModel)"))
        let end = try XCTUnwrap(source.range(of: "private var shellLayout: MailShellLayout", range: start.upperBound..<source.endIndex))
        let split = String(source[start.upperBound..<end.lowerBound])
        // The mailbox's stack draws the rail's chrome itself (`drawsChrome: true`); the
        // utilities' split view leaves it to the sidebar column.
        XCTAssertEqual(split.components(separatedBy: "shellSidebar(viewModel: viewModel, drawsChrome: true)").count - 1, 1,
                       "the mailbox's stack starts with the shell sidebar")
        XCTAssertEqual(split.components(separatedBy: "shellSidebar(viewModel: viewModel)").count - 1, 1,
                       "the utilities' three columns start with the shell sidebar")
        XCTAssertEqual(split.components(separatedBy: ".mailDrawerOverlay(isPresented: drawerOverlayPresentation").count - 1, 2,
                       "the floating drawer opens over the mail in both layouts")
        // The mailbox's window stack: the drawer lies over the rail and pushes the mail aside
        // (narrowed, undimmed); the utilities' content column keeps the overlay drawer.
        XCTAssertEqual(split.components(separatedBy: ".mailDrawerOverlay(isPresented: drawerOverlayPresentation, pushes: true").count - 1, 1)
        XCTAssertEqual(split.components(separatedBy: ".mailDrawerOverlay(isPresented: drawerOverlayPresentation)").count - 1, 1)
        XCTAssertEqual(split.components(separatedBy: ".modifier(shellTracking)").count - 1, 2)
        XCTAssertEqual(split.components(separatedBy: ".modifier(accountScopeTracking)").count - 1, 2)
        XCTAssertTrue(source.contains("""
                MailDrawer(pinnedButTooNarrow: drawerPinned && !shellLayout.showsPinnedDrawer) {
                    mailboxSidebar(viewModel: viewModel)
                }
        """), "the drawer holds the account directory's contents, fed by the scheduled and snoozed hosts")
        let toggle = try XCTUnwrap(source.range(of: "private func toggleDrawer()"))
        XCTAssertTrue(source[toggle.upperBound...].prefix(400).contains("MailShellLayout.drawerToggleAction("),
                      "⌘⌥S follows MailShellLayout.drawerToggleAction")
        // On the Mac the account directory fills the drawer with the switcher and the scope's
        // sections; the iPad keeps PlainpostSidebar.
        let directory = try XCTUnwrap(source.range(of: "private func accountSidebar(viewModel: InboxViewModel"))
        let directoryBody = source[directory.upperBound...].prefix(500)
        XCTAssertTrue(directoryBody.contains("""
                    #if os(macOS)
                    // The Mac shell's drawer: the account switcher and the scope's mailboxes.
                    accountDrawer(viewModel: viewModel, scheduled: scheduled, accounts: sections)
                    #else
                    PlainpostSidebar(
        """))
        XCTAssertFalse(source.contains("inShellDrawer"))
        XCTAssertTrue(source.contains("MailDrawerList("))
    }

    /// The rail's Mail returns to the last mail selection (folder and account Starred included)
    /// through `MailDrawerModel.railMailReturn`, so an account scope survives a Calendar trip.
    func testRailMailReturnsToTheLastSelectionInTheScope() throws {
        let source = try rootViewSource()
        let rail = try XCTUnwrap(source.range(of: "private func selectRailItem(_ item: MailRailItem)"))
        let body = source[rail.upperBound...].prefix(1_200)
        XCTAssertTrue(body.contains("MailDrawerModel.railMailReturn("))
        XCTAssertTrue(body.contains("selectDrawerItem("))
        XCTAssertFalse(source.contains("railMailDestination"))
        let thread = try XCTUnwrap(source.range(of: "private func returnToThread(_ context: ThreadCalendarReturn)"))
        XCTAssertTrue(source[thread.upperBound...].prefix(700).contains("mailbox.restoreRowsSource("))
    }

    /// ⌃0 to ⌃9 choose the account scope, which each window keeps; search looks in the scope's
    /// account.
    func testAccountShortcutsChooseTheWindowsScope() throws {
        let source = try rootViewSource()
        XCTAssertTrue(source.contains("@SceneStorage(\"Mail.accountScope\") private var accountScopeRawValue = MailAccountScope.all.rawValue"))
        let start = try XCTUnwrap(source.range(of: "private func handleAppCommand(_ command: PlainpostAppCommand?)"))
        let body = source[start.upperBound...].prefix(1_400)
        XCTAssertTrue(body.contains("""
                        if let index = command.accountShortcutIndex,
                           let scope = MailAccountScope.forShortcut(index, accounts: session.directory.sections.map(\\.id)) {
                            selectAccountScope(scope)
                        }
        """))
        let select = try XCTUnwrap(source.range(of: "private func selectAccountScope(_ scope: MailAccountScope)"))
        let selectBody = source[select.upperBound...].prefix(500)
        XCTAssertTrue(selectBody.contains("accountScopeRawValue = scope.rawValue"))
        XCTAssertTrue(selectBody.contains("notificationAccountInboxScope = nil"))
        XCTAssertTrue(selectBody.contains("MailDrawerModel.inbox("))
        let search = try XCTUnwrap(source.range(of: "private var searchAccountScope: [AccountID]"))
        XCTAssertTrue(source[search.upperBound...].prefix(300).contains("if let accountID = currentAccountScope.accountID { return [accountID] }"))
    }

    /// The shell's commands act only in the key mailbox window, since every window receives them.
    func testWindowScopedCommandsActOnlyInTheKeyMailboxWindow() throws {
        let source = try rootViewSource()
        let start = try XCTUnwrap(source.range(of: "private func handleAppCommand(_ command: PlainpostAppCommand?)"))
        let body = source[start.upperBound...].prefix(1_200)
        XCTAssertTrue(body.contains("if command.isWindowScoped {"))
        XCTAssertTrue(body.contains("guard mailWindowRef.window?.isKeyWindow == true else { return }"))
        for command: PlainpostAppCommand in [.toggleDrawer, .toggleRightPanel, .allAccounts, .account9] {
            XCTAssertTrue(command.isWindowScoped, "\(command)")
        }
        for command: PlainpostAppCommand in [.compose, .commandCenter, .focusSearch, .smartInbox, .approvalQueue, .settings] {
            XCTAssertFalse(command.isWindowScoped, "\(command)")
        }
    }

    /// ⌘2 "Agent Approvals" leaves the menu bar; ⌘K still opens it.
    func testApprovalsLeaveTheNavigateMenu() throws {
        let app = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostRootViewTests.swift",
            with: "Sources/PlainpostApp/PlainpostApp.swift"))
        XCTAssertFalse(app.contains(#".keyboardShortcut("2""#))
        XCTAssertFalse(app.contains("PlainpostAppCommand.approvalQueue.post()"))
        let source = try rootViewSource()
        XCTAssertTrue(source.contains("""
                case "open_approval_queue":
                    handleAppCommand(.approvalQueue)
        """))
    }

    func testMenusOfferTheShellShortcuts() throws {
        let app = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostRootViewTests.swift",
            with: "Sources/PlainpostApp/PlainpostApp.swift"))
        XCTAssertTrue(app.contains("""
                        Button(MailShellMenuState.foldersTitle(shellMenuState), systemImage: "sidebar.left") {
                            PlainpostAppCommand.toggleDrawer.post()
                        }
                        .keyboardShortcut("s", modifiers: [.command, .option])
        """))
        XCTAssertTrue(app.contains("ForEach(PlainpostAppCommand.accountShortcuts, id: \\.self)"))
        XCTAssertTrue(app.contains(#"Button(index == 0 ? "All Accounts" : "Account \(index)")"#))
        XCTAssertTrue(app.contains(".keyboardShortcut(KeyEquivalent(Character(\"\\(index)\")), modifiers: [.control])"))
        XCTAssertTrue(app.contains("""
                        Button(MailShellMenuState.rightPanelTitle(shellMenuState), systemImage: "sidebar.right") {
                            PlainpostAppCommand.toggleRightPanel.post()
                        }
                        .keyboardShortcut("0", modifiers: [.command, .option])
        """))
        XCTAssertTrue(app.contains("@FocusedValue(\\.mailShellMenuState) private var shellMenuState"))
        // The hint strip's setting is app-wide, so the menu sets it whichever window is key.
        XCTAssertTrue(app.contains("Toggle(\"Show Shortcut Hints\", isOn: $hintStripVisible)"))
        XCTAssertTrue(app.contains("@AppStorage(\"Plainpost.hintStrip.visible\") private var hintStripVisible = true"))
        XCTAssertEqual(HintStripContent.visibleStorageKey, "Plainpost.hintStrip.visible")
        let root = try rootViewSource()
        XCTAssertEqual(root.components(separatedBy: ".focusedSceneValue(\\.mailShellMenuState, shellMenuState)").count - 1, 2,
                       "both Mac layouts publish the menu state")
    }

    private func rootViewSource() throws -> String {
        try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/PlainpostRootViewTests.swift",
            with: "Sources/PlainpostUI/PlainpostRootView.swift"))
    }

    func testLateFailureDoesNotRestorePriorReaderAfterInterveningNavigation() {
        let optimistic = MailboxNavigationIntent(
            destination: .smartInbox,
            route: .list(.mailbox(destination: .smartInbox)),
            selectedMessageID: nil,
            revision: 12
        )
        let transition = MailboxOptimisticNavigationTransition(
            optimisticIntent: optimistic
        )
        let openedAnotherMessage = MailboxNavigationIntent(
            destination: .allInboxes,
            route: .reader(
                messageID: "message-2",
                returnContext: .mailbox(destination: .allInboxes)
            ),
            selectedMessageID: "message-2",
            revision: 13
        )
        let returnedToSameAppearance = MailboxNavigationIntent(
            destination: optimistic.destination,
            route: optimistic.route,
            selectedMessageID: optimistic.selectedMessageID,
            revision: 14
        )

        XCTAssertFalse(
            transition.shouldRestoreNavigation(currentIntent: openedAnotherMessage)
        )
        XCTAssertFalse(
            transition.shouldRestoreNavigation(currentIntent: returnedToSameAppearance)
        )
    }

    func testUnchangedOptimisticNavigationAllowsFailureRecovery() {
        let optimistic = MailboxNavigationIntent(
            destination: .smartInbox,
            route: .list(.mailbox(destination: .smartInbox)),
            selectedMessageID: nil,
            revision: 12
        )
        let transition = MailboxOptimisticNavigationTransition(
            optimisticIntent: optimistic
        )

        XCTAssertTrue(
            transition.shouldRestoreNavigation(currentIntent: optimistic)
        )
    }

    func testActivityCoordinatorKeepsIdleQuietAndRefreshesRunningWork() throws {
        var durableJob: PlainpostDurableJob?
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { durableJob },
            pause: { _ in },
            resume: { _ in }
        )

        XCTAssertNil(coordinator.presentation)
        XCTAssertNil(coordinator.actionMessage)

        durableJob = activityJob(state: .running)
        coordinator.refresh(locale: Locale(identifier: "en_US"))

        XCTAssertEqual(coordinator.presentation?.id, "activity-running")
        XCTAssertEqual(coordinator.presentation?.title, "Organizing Smart Inbox")
        XCTAssertEqual(coordinator.presentation?.detail, "2,340 processed · 6,916 left")
    }

    func testCompletedActivityDisappearsWithoutSuccessChatter() {
        var durableJob: PlainpostDurableJob? = activityJob(state: .running)
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { durableJob },
            pause: { _ in },
            resume: { _ in }
        )
        XCTAssertNotNil(coordinator.presentation)

        durableJob = activityJob(state: .completed)
        coordinator.refresh(locale: Locale(identifier: "en_US"))

        XCTAssertNil(coordinator.presentation)
        XCTAssertNil(coordinator.actionMessage)
    }

    func testRerunGateDoesNotSuppressAutomaticRefreshForIncrementalActivity() {
        var durableJob = activityJob(state: .running, runMode: .incremental)
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { durableJob },
            pause: { _ in },
            resume: { _ in }
        )

        XCTAssertFalse(coordinator.isRerunActive)

        durableJob = activityJob(state: .paused, runMode: .rerunAll)
        coordinator.refresh()

        XCTAssertTrue(coordinator.isRerunActive)
    }

    func testSidebarKeepsActivityIndependentOfSelectedDestination() throws {
        let runningJob = activityJob(state: .running)
        let presentation = try XCTUnwrap(
            SmartInboxActivityPresentation(job: runningJob, locale: Locale(identifier: "en_US"))
        )

        for destination in [PlainpostDestination.smartInbox, .settings] {
            let root = PlainpostRootView(
                viewModel: .designPreview(),
                initialDestination: destination,
                smartInboxActivityJob: { runningJob }
            )
            let sidebar = PlainpostSidebar(
                selection: .constant(destination),
                viewModel: .designPreview(),
                smartInboxActivity: root.smartInboxActivityCoordinator.presentation,
                smartInboxActivityActionInFlight: false,
                smartInboxActivityActionMessage: nil,
                pauseSmartInbox: { _ in },
                resumeSmartInbox: { _ in }
            )
            XCTAssertEqual(sidebar.smartInboxActivity?.id, presentation.id)
            XCTAssertEqual(sidebar.smartInboxActivity?.title, presentation.title)
            XCTAssertEqual(sidebar.smartInboxActivity?.processed, presentation.processed)
            XCTAssertEqual(sidebar.smartInboxActivity?.remaining, presentation.remaining)
        }
    }

    func testActivitySectionRoutesPauseAndResumeByPresentationJobID() throws {
        var received: [(String, String)] = []
        let running = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: activityJob(state: .running),
                locale: Locale(identifier: "en_US")
            )
        )
        let paused = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: activityJob(state: .paused, pauseReason: "user-requested"),
                locale: Locale(identifier: "en_US")
            )
        )

        SmartInboxActivitySection(
            presentation: running,
            isActionInFlight: false,
            actionMessage: nil,
            pause: { received.append(("pause", $0)) },
            resume: { received.append(("resume", $0)) }
        ).performControl()
        SmartInboxActivitySection(
            presentation: paused,
            isActionInFlight: false,
            actionMessage: nil,
            pause: { received.append(("pause", $0)) },
            resume: { received.append(("resume", $0)) }
        ).performControl()

        XCTAssertEqual(received.map(\.0), ["pause", "resume"])
        XCTAssertEqual(received.map(\.1), [running.id, paused.id])
    }

    func testActivitySectionSuppressesRepeatedControlWhileActionIsInFlight() throws {
        var actionCount = 0
        let presentation = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: activityJob(state: .running),
                locale: Locale(identifier: "en_US")
            )
        )
        let section = SmartInboxActivitySection(
            presentation: presentation,
            isActionInFlight: true,
            actionMessage: nil,
            pause: { _ in actionCount += 1 },
            resume: { _ in actionCount += 1 }
        )

        section.performControl()

        XCTAssertTrue(section.isControlDisabled)
        XCTAssertEqual(actionCount, 0)
    }

    func testActivitySectionAccessibilityIncludesDisplayedActionFailure() throws {
        let presentation = try XCTUnwrap(
            SmartInboxActivityPresentation(
                job: activityJob(state: .running),
                locale: Locale(identifier: "en_US")
            )
        )
        let section = SmartInboxActivitySection(
            presentation: presentation,
            isActionInFlight: false,
            actionMessage: "Couldn't pause—try again.",
            pause: { _ in },
            resume: { _ in }
        )
        XCTAssertEqual(
            section.descriptiveAccessibilityLabel,
            "\(presentation.accessibilityLabel), Couldn't pause—try again."
        )
    }

    func testPauseFailureRetainsRunningPresentationAndShowsRetryCopy() {
        let running = activityJob(state: .running)
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { running },
            pause: { _ in throw ActivityTestError.writeFailed },
            resume: { _ in }
        )

        coordinator.pause(running.id, locale: Locale(identifier: "en_US"))

        XCTAssertEqual(coordinator.presentation?.title, "Organizing Smart Inbox")
        XCTAssertEqual(coordinator.actionMessage, "Couldn't pause—try again.")
        XCTAssertFalse(coordinator.isActionInFlight)
    }

    func testResumeFailureRetainsPausedPresentationAndShowsRetryCopy() async {
        let paused = activityJob(state: .paused, pauseReason: "user-requested")
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { paused },
            pause: { _ in },
            resume: { _ in throw ActivityTestError.writeFailed }
        )

        await coordinator.resume(paused.id, locale: Locale(identifier: "en_US"))

        XCTAssertEqual(coordinator.presentation?.title, "Smart Inbox paused")
        XCTAssertEqual(coordinator.actionMessage, "Couldn't resume—try again.")
        XCTAssertFalse(coordinator.isActionInFlight)
    }

    func testResumeDuringLowPowerModeSaysSoInsteadOfFailing() async {
        let paused = activityJob(state: .paused, pauseReason: "user-requested")
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { paused },
            pause: { _ in },
            resume: { _ in throw SmartInboxPowerGateError.lowPowerMode }
        )

        await coordinator.resume(paused.id, locale: Locale(identifier: "en_US"))

        XCTAssertEqual(coordinator.actionMessage, "Paused in Low Power Mode")
    }

    func testCommittedResumeSignalFailureRefreshesQueuedState() async {
        var durableJob = activityJob(state: .paused, pauseReason: "user-requested")
        let coordinator = SmartInboxActivityCoordinator(
            jobProvider: { durableJob },
            pause: { _ in },
            resume: { _ in
                durableJob = self.activityJob(state: .queued)
                throw SmartInboxActivityActionError(didCommitResume: true)
            }
        )

        await coordinator.resume(durableJob.id, locale: Locale(identifier: "en_US"))

        XCTAssertEqual(coordinator.presentation?.title, "Waiting to organize")
        XCTAssertNotEqual(coordinator.presentation?.title, "Smart Inbox paused")
        XCTAssertEqual(coordinator.actionMessage, "Waiting to resume")
        XCTAssertFalse(coordinator.isActionInFlight)
    }

    func testTheListUsesTheActualContextMenuActionOrder() {
        XCTAssertEqual(
            MailMessageListRow.actionSurface.contextMenuActions,
            [.archive, .notDone, .readState, .flag, .snooze, .move, .labels, .spam, .separator, .delete]
        )
    }

    func testActualNativeRowPersistentAccessibilityUsesOnlyMessageModelFields() {
        let row = MessageRowModel(
            id: "m1",
            sender: "sender@example.com",
            subject: "Trip details",
            preview: "Your itinerary",
            category: .personal,
            categoryLabel: "Personal",
            isUnread: true,
            isPinned: false,
            dateLabel: "10:00",
            actions: []
        )
        let nativeRow = MailMessageListRow(
            row: row,
            selected: false,
            mailActions: .preview(),
            labelActions: .preview(),
            performMessageAction: { _, _ in }
        )
        let presentation = nativeRow.persistentAccessibilityPresentation
        let actualModelFields = Set(
            Mirror(reflecting: nativeRow.row).children.compactMap(\.label)
        )

        XCTAssertEqual(
            presentation.label,
            "\(MailSenderIdentity(sender: row.sender, displayName: row.senderDisplayName).displayName), Trip details"
        )
        XCTAssertTrue(presentation.value.contains("Your itinerary"))
        XCTAssertFalse(presentation.label.contains("Travel"))
        XCTAssertFalse(presentation.value.contains("Travel"))
        XCTAssertFalse(actualModelFields.contains("labels"))
        XCTAssertFalse(actualModelFields.contains("mailLabels"))
    }

    func testLabelActionSurfaceSessionTracksMailboxDestinationOnly() {
        XCTAssertEqual(
            PlainpostRootView.messageLabelSurfaceDestination(for: .smartInbox),
            PlainpostDestination.smartInbox.rawValue
        )
        XCTAssertEqual(
            PlainpostRootView.messageLabelSurfaceDestination(for: .sent),
            PlainpostDestination.sent.rawValue
        )
        XCTAssertNil(PlainpostRootView.messageLabelSurfaceDestination(for: .settings))
    }

    func testExistingDestinationBehaviorRemainsUnchanged() {
        XCTAssertEqual(PlainpostDestination.smartInbox.workAreaKind, .mailbox)
        XCTAssertEqual(PlainpostDestination.settings.workAreaKind, .settings)
    }

    func testDeterministicLabelManagerPreviewCoversAccountAndEmptyStates() async {
        let accountModel = MailLabelsViewModel.preview(state: .accountScope)
        await accountModel.load()
        XCTAssertEqual(accountModel.selection, .account(AccountID("a")))
        XCTAssertTrue(accountModel.labels.contains { $0.scope == .allAccounts })
        XCTAssertTrue(accountModel.labels.contains {
            $0.scope == .account(AccountID("a"))
        })

        let emptyModel = MailLabelsViewModel.preview(state: .empty)
        await emptyModel.load()
        XCTAssertTrue(emptyModel.labels.isEmpty)
        XCTAssertNil(emptyModel.selectedLabelID)
        XCTAssertNil(emptyModel.draft)
    }

    func testDeterministicMessageLabelsSubmenuPreviewCoversEveryOwnershipState() {
        let items = MessageLabelsSubmenuDesignPreview.items

        XCTAssertEqual(items.map(\.title), [
            "Added manually",
            "Added by rule",
            "Added by Smart Inbox",
            "Combined ownership",
            "Excluded from Smart Inbox",
        ])
        XCTAssertEqual(items[0].sources, [.user])
        XCTAssertEqual(items[1].sources, [.rule(ruleID: "travel-rule")])
        XCTAssertEqual(items[2].sources, [.smartInbox])
        XCTAssertEqual(
            items[3].sources,
            [.user, .rule(ruleID: "travel-rule"), .smartInbox]
        )
        XCTAssertTrue(items[4].sources.isEmpty)
        XCTAssertTrue(items[4].isExcluded)
    }

    private func activityJob(
        state: PlainpostOperationState,
        pauseReason: String? = nil,
        runMode: PlainpostSmartInboxRunMode = .incremental
    ) -> PlainpostDurableJob {
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "smart-inbox",
            providerID: "foundation",
            smartInboxRunMode: runMode
        )
        let payloadJSON = String(
            decoding: try! JSONEncoder().encode(input),
            as: UTF8.self
        )
        return PlainpostDurableJob(
            id: "activity-\(state.rawValue)",
            kind: .aiOperation,
            payloadJSON: payloadJSON,
            state: state,
            idempotencyKey: "activity-\(state.rawValue)",
            pauseReason: pauseReason,
            progress: PlainpostOperationProgress(
                current: 2_340,
                total: 9_256,
                phase: state.rawValue,
                label: "Smart Inbox"
            )
        )
    }

    /// An open account folder is that account's inbox for notifications only when it is the
    /// Inbox; any other folder hides no inbox's mail.
    func testAnOpenFolderOnlyCoversItsOwnInboxForNotifications() {
        let all: Set<String> = ["home-token", "work-token"]
        let token: (String) -> String = { "\($0)-token" }
        let list = MailboxWorkspaceRoute.list(.mailbox(destination: .allInboxes))
        XCTAssertEqual(PlainpostRootView.visibleAccountInboxTokens(
            destination: .allInboxes, route: list, scopeAccountID: nil, folder: nil,
            allTokens: all, token: token), all)
        XCTAssertEqual(PlainpostRootView.visibleAccountInboxTokens(
            destination: .allInboxes, route: list, scopeAccountID: nil,
            folder: MailFolderRef(accountID: AccountID("work"), path: "INBOX", name: "Inbox", role: .inbox),
            allTokens: all, token: token), ["work-token"])
        XCTAssertEqual(PlainpostRootView.visibleAccountInboxTokens(
            destination: .allInboxes, route: list, scopeAccountID: nil,
            folder: MailFolderRef(accountID: AccountID("work"), path: "Sent", name: "Sent", role: .sent),
            allTokens: all, token: token), [])
    }
}

private enum ActivityTestError: Error {
    case writeFailed
}

private final class RootTranslationHandler: ThreadTranslationHandling, @unchecked Sendable {
    let providerID: String
    let modelID: String
    private let cachedBodies: [String: String]

    init(
        providerID: String,
        modelID: String,
        cachedBodies: [String: String] = [:]
    ) {
        self.providerID = providerID
        self.modelID = modelID
        self.cachedBodies = cachedBodies
    }

    func cachedTranslation(
        messageID: MessageID,
        targetLanguageID: String
    ) throws -> MessageTranslationResult? {
        guard let body = cachedBodies[messageID.rawValue] else { return nil }
        return result(
            messageID: messageID,
            targetLanguageID: targetLanguageID,
            body: body
        )
    }

    func translate(
        messageID: MessageID,
        targetLanguageID: String,
        targetLanguageName _: String
    ) async throws -> MessageTranslationResult {
        result(
            messageID: messageID,
            targetLanguageID: targetLanguageID,
            body: cachedBodies[messageID.rawValue] ?? "Translated"
        )
    }

    private func result(
        messageID: MessageID,
        targetLanguageID: String,
        body: String
    ) -> MessageTranslationResult {
        MessageTranslationResult(
            messageID: messageID,
            renderedBody: RenderedEmailBody(
                kind: .plainText,
                safeText: body,
                safeHTML: nil,
                blockedRemoteImageURLs: []
            ),
            sourceFingerprint: MailTranslationFingerprint.source(
                messageID: messageID,
                body: .plainText("Original")
            ),
            providerID: providerID,
            modelID: modelID,
            targetLanguageID: targetLanguageID,
            wasCached: true
        )
    }

}

#if os(macOS)
/// Whether two renders of a row differ in a region, by what the row draws rather than by the last bit of a glyph's
/// antialiasing. Text rasterized into `ImageRenderer` can come out one step (1/255) apart between two renders of the
/// same text in one process, depending on what the process drew before: a full-suite or whole-class run had 3 such
/// pixels in the action slot in about one run in three (the test alone never did), while a row's actions coming or
/// going changes about 2,000 of them by up to 255. A channel counts as different past `tolerance` steps.
enum RenderedRowPixels {
    static func differ(
        _ a: NSBitmapImageRep, _ b: NSBitmapImageRep, columns: Range<Int>, rows: Range<Int>, tolerance: Int = 8
    ) -> Bool {
        var p = [Int](repeating: 0, count: max(a.samplesPerPixel, b.samplesPerPixel))
        var q = p
        return columns.contains { x in
            rows.contains { y in
                a.getPixel(&p, atX: x, y: y)
                b.getPixel(&q, atX: x, y: y)
                return zip(p, q).contains { abs($0 - $1) > tolerance }
            }
        }
    }
}
#endif
