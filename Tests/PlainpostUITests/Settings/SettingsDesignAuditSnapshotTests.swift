import CryptoKit
import Foundation
import PlainpostAI
import PlainpostAccounts
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostCore
@testable import PlainpostCoreBridge
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostNodeTransport
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostTestSupport
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI
#if os(macOS)
import AppKit
#else
import UIKit
#endif

/// Every Settings page as each app hosts it, rendered off screen to PNG, light and dark, for a design audit (a
/// before/after harness for the settings form redesign). The Mac renders the Settings window (the sidebar beside the
/// page, `SettingsWorkspace`); the iPhone renders the pushed page under its inline title (`SettingsDetailWorkspace` in a
/// `NavigationStack`, as `MobileSettingsDestinationScreen` hosts it) and the Settings list. Each page is rendered at its
/// full content height, so nothing scrolls out of the picture.
///
/// Runs only with `PLAINPOST_SETTINGS_AUDIT_DIR` set to where the PNGs go (on the simulator,
/// `TEST_RUNNER_PLAINPOST_SETTINGS_AUDIT_DIR` through xcodebuild).
@MainActor
final class SettingsDesignAuditSnapshotTests: XCTestCase {
    private var directory: URL!
    #if os(macOS)
    private static let platform = "mac"
    #else
    private static let platform = "ios"
    #endif

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_SETTINGS_AUDIT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_SETTINGS_AUDIT_DIR to render the Settings design-audit snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    // MARK: Pages

    func testGeneral() async throws { try await renderPage("general", .section(.general)) }
    func testInbox() async throws { try await renderPage("inbox", .section(.inbox)) }
    func testAddAccount() async throws { try await renderPage("accounts-add", .section(.accounts)) }
    func testDirectIMAPAccount() async throws { try await renderPage("accounts-direct-imap", .account(Self.directAccountID)) }
    func testNodeMailAccount() async throws {
        try await renderPage("accounts-node-ready", .nodeAccount(Self.nodeMailboxID))
        try await renderPage("accounts-node-signin-again", .nodeAccount(Self.brokenMailboxID))
    }
    func testRulesLabels() async throws { try await renderPage("rules-labels", .section(.rulesLabels)) }
    func testSignatures() async throws { try await renderPage("signatures", .section(.signatures)) }
    func testSnippets() async throws { try await renderPage("snippets", .section(.snippets)) }
    func testPrivacy() async throws { try await renderPage("privacy", .section(.privacy), mcpClients: true) }
    func testCalendars() async throws { try await renderPage("calendars", .section(.calendars)) }
    func testAdvanced() async throws { try await renderPage("advanced", .section(.advanced)) }

    /// The subpages and sheets the pages open: AI › Usage, Advanced › Recent Events, the iPhone's Customize Actions,
    /// and on the Mac Privacy's approved client and its approval sheet.
    func testSubpages() async throws {
        let usage = InMemoryModelUsageStore()
        let now = Date()
        // A month of use: Smart Inbox most days, the rest now and then, a few that didn't finish; long model names.
        for daysAgo in 0..<30 {
            let busy = [3, 9, 14, 6, 22, 31, 18, 4, 0, 12, 27, 35, 16, 8, 11, 24, 19, 2, 0, 15, 29, 21, 13, 7, 26, 33, 17, 10, 5, 20][daysAgo]
            for (feature, model, count) in [
                (ModelFeature.smartInbox, "claude-haiku-5-5", busy), (.askMail, "claude-sonnet-5-5", busy / 6),
                (.translate, "claude-haiku-5-5", daysAgo % 5 == 0 ? 1 : 0), (.writingHelp, "claude-sonnet-5-5", daysAgo % 9 == 0 ? 1 : 0),
            ] {
                for index in 0..<count {
                    await usage.append(ModelUsage(
                        at: now.addingTimeInterval(-Double(daysAgo) * 86_400 - 600), feature: feature, dataClass: .mailContent,
                        priority: .interactive, provider: "anthropic", model: model,
                        tokens: ModelTokenUsage(inputTokens: 2_200, outputTokens: 140), durationMilliseconds: 900, actor: .person,
                        runID: nil, accountID: nil, billing: .byok, outcome: index % 11 == 10 ? .failed : .completed))
                }
            }
        }
        let usageModel = AIUsageSettingsModel(store: usage, now: { now })
        await usageModel.refresh()
        let ended = now.addingTimeInterval(-5_400)
        func finished(_ id: String, _ title: String, _ state: PlainpostOperationState, result: String?) -> OperationActivityRowModel {
            OperationActivityRowModel(
                id: id, title: title, state: state, phase: state == .failed ? "Stopped" : "Finished", detail: "", providerID: nil,
                modelID: nil, resultDetail: result, current: 0, total: nil, createdAt: ended, updatedAt: ended, terminalOccurrenceAt: ended)
        }
        let events = AuditLogViewModel(log: AuditEmptyLog(), operationRows: [
            finished("job_a", "Sending “Dinner on Saturday?”", .completed, result: nil),
            finished("job_b", "Organizing Smart Inbox", .failed, result: "The model didn't answer. Plainpost tries again later."),
        ])
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: true)
            try await render(fixture.wrap(Self.stack(AIUsageSettingsPage(model: usageModel))), name: "ai-usage", dark: dark)
            try await render(fixture.wrap(Self.stack(TroubleshootingRecentEventsPage(auditLog: events))), name: "advanced-recent-events", dark: dark)
            #if os(iOS)
            try await render(fixture.wrap(Self.stack(MobileCustomizeActionsScreen())), name: "inbox-customize-actions", dark: dark)
            #else
            if let clients = fixture.host.mcpClients, let client = clients.rows.first {
                try await render(fixture.wrap(Self.stack(MCPClientPage(model: clients, id: client.id))), name: "privacy-client", dark: dark)
                var approval = MCPClientApproval()
                approval.pairingCodeText = try XCTUnwrap(AgentClientPairingCode(
                    clientName: "cursor", agentKey: Base64URL.encode(P256.Signing.PrivateKey().publicKey.x963Representation))).text
                approval.allAccounts = false
                try await render(fixture.wrap(MCPClientApprovalSheet(model: clients, approval: approval, dismiss: {})),
                                 name: "privacy-approve-sheet", dark: dark)
            }
            #endif
        }
    }

    private static func stack<V: View>(_ view: V) -> some View {
        NavigationStack { view }
            #if os(macOS)
            .frame(width: SettingsWorkspace.windowWidth - 260)
            #endif
    }

    func testAI() async throws {
        try await renderPage("ai-anthropic-nokey", .section(.ai), ai: .vendor(.anthropic, key: ""))
        try await renderPage("ai-openai-key", .section(.ai), ai: .vendor(.openAI, key: "sk-test-key"))
        try await renderPage("ai-openrouter-nokey", .section(.ai), ai: .vendor(.openRouter, key: ""))
        try await renderPage("ai-apple", .section(.ai), ai: .provider("foundation"))
        try await renderPage("ai-off", .section(.ai), ai: .provider(AIProviderSelection.offProviderID))
    }

    /// The design kit's Forms page (every form kit component in every state), in the kit's form as each app draws it.
    func testFormKitGallery() async throws {
        for dark in [false, true] {
            let view = NavigationStack { DesignKitGalleryForms() }
                #if os(macOS)
                .frame(width: SettingsWorkspace.windowWidth)
                #endif
            try await render(AnyView(view), name: "form-kit", dark: dark)
        }
    }

    func testSyncNode() async throws {
        try await renderPage("syncnode-entry", .section(.syncNode), node: .entry)
        try await renderPage("syncnode-member-notifications-off", .section(.syncNode), node: .member(.init(available: true, state: .off)))
        try await renderPage("syncnode-member-notifications-on", .section(.syncNode),
                             node: .member(.init(available: true, state: .on, features: [CentralLinkCapability.push])))
        try await renderPage("syncnode-member-notifications-needs-server", .section(.syncNode),
                             node: .member(.init(available: true, state: .off), origin: nil))
        try await renderPage("syncnode-member-notifications-stopped", .section(.syncNode),
                             node: .member(.init(available: true, state: .stopped)))
    }

    /// A hosted Node: Settings › Plainpost Sync's own sections in place of the self-host status and Erase.
    func testPlainpostSyncHosted() async throws {
        NodeWordingStore.shared.wording = .hosted
        defer { NodeWordingStore.shared.wording = .selfHost }
        try await renderPage("syncnode-hosted", .section(.syncNode), node: .hosted)
    }

    /// A Node device's page (Devices › a device), as each app shows it in its sheet.
    func testTrustedDeviceDetail() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            let view = NavigationStack {
                TrustedDeviceDetailPage(
                    device: .init(id: "d2", platform: "ios", label: "Olha’s iPhone", isThisDevice: false, role: "member"),
                    isWorking: false, errorMessage: nil, showsRole: true, changeRole: { _ in }, remove: {})
            }
            #if os(macOS)
            .frame(width: 460, height: 420)
            #endif
            try await render(fixture.wrap(view), name: "syncnode-device-detail", dark: dark)
        }
    }

    /// "Use an App Password": an account page's switch to a Google app password and a Sync Node
    /// account's Sign In Again, in their sheets.
    func testAppPasswordSheets() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            let account = GoogleAppPasswordSwitchSheet(viewModel: .connectedPreview()) {}
            let node = SyncNodeAppPasswordSheet(
                email: "work@gmail.com", nodeAccounts: SyncNodeAccountsModel(read: { nil }),
                model: SyncNodeSignInAgainModel { _, _ in .failed("Not in a snapshot") }) {}
            #if os(macOS)
            try await render(fixture.wrap(account.frame(width: 520, height: 640)), name: "accounts-app-password-sheet", dark: dark)
            try await render(fixture.wrap(node.frame(width: 520, height: 640)), name: "syncnode-app-password-sheet", dark: dark)
            #else
            try await render(fixture.wrap(account), name: "accounts-app-password-sheet", dark: dark)
            try await render(fixture.wrap(node), name: "syncnode-app-password-sheet", dark: dark)
            #endif
        }
    }

    #if os(iOS)
    /// The iPhone's Settings list (the Mac's is the sidebar in every Mac render).
    func testSettingsList() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            let view = NavigationStack {
                SettingsRootList(
                    selection: .constant(nil),
                    accountRows: SettingsAccountRow.rows(accountSetup: fixture.accountSetup, host: fixture.host),
                    navigation: .push
                )
                .navigationTitle("Settings")
                .navigationBarTitleDisplayMode(.large)
            }
            try await render(fixture.wrap(view), name: "list", dark: dark)
        }
    }
    #endif

    // MARK: Fixture

    static let directAccountID = AccountID("acc_preview")
    static let nodeMailboxID = LogicalMailboxID(rawValue: Data(repeating: 0x5A, count: 32))!
    static let brokenMailboxID = LogicalMailboxID(rawValue: Data(repeating: 0x5B, count: 32))!

    enum AIScenario {
        case vendor(RemoteAIVendor, key: String)
        case provider(String)
    }

    enum NodeScenario {
        case entry
        case member(PlainpostNodeNotifications, origin: URL? = URL(string: "https://plainpost-api.example.com"))
        /// A hosted Node (Plainpost Sync), its account active, with search settings and data export.
        case hosted
    }

    private func renderPage(
        _ name: String, _ destination: PlainpostSettingsDestination, ai: AIScenario = .vendor(.anthropic, key: ""),
        node: NodeScenario = .member(.init(available: true, state: .off)), mcpClients: Bool = false
    ) async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: ai, node: node, mcpClients: mcpClients)
            try await render(fixture.page(destination), name: name, dark: dark)
        }
    }

    /// One set of models for a render, as each host builds them.
    @MainActor
    struct Fixture {
        let accountSetup: AccountSetupViewModel
        let aiSettings: AIProviderSettingsViewModel
        let translation: TranslationLanguageSettingsViewModel
        let auditLog: AuditLogViewModel
        let maintenance: MailMaintenanceViewModel
        let mailRules: MailRulesViewModel
        let mailLabels: MailLabelsViewModel
        let snippets: SnippetsViewModel
        let splits: InboxSplitsModel
        let nodeSettings: SyncNodeSettingsViewModel?
        let calendar: (any AccountCalendar)?
        let host: PlainpostSettingsHost
        /// Inbox › Alerts' permission row: allowed, as on a device that said yes.
        let notificationPermission: NotificationPermissionModel
        let keepAlive: [AnyObject]

        static func make(
            test: XCTestCase, ai: AIScenario, node: NodeScenario, mcpClients: Bool,
            accountSetup: AccountSetupViewModel? = nil, hasCalendar: Bool = true
        ) async throws -> Fixture {
            let accountSetup = accountSetup ?? AccountSetupViewModel.connectedPreview()
            var keepAlive: [AnyObject] = []

            // AI: the chosen provider, with Drafts, About You and Writing Style as the runtime attaches them.
            let stores = Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map {
                ($0, InMemoryRemoteAIConfigurationStore() as any RemoteAIConfigurationStoring)
            })
            let aiSettings = AIProviderSettingsViewModel.production(preferenceStore: nil, aiGenerationAvailable: true, remoteStores: stores)
            switch ai {
            case .vendor(let vendor, let key):
                aiSettings.selectProvider(vendor.providerID)
                aiSettings.remote(vendor).apiKey = key
                if !key.isEmpty { aiSettings.remote(vendor).save() }
            case .provider(let id):
                aiSettings.selectProvider(id)
            }
            let suite = "settings-audit-\(UUID().uuidString)"
            let defaults = UserDefaults(suiteName: suite)!
            test.addTeardownBlock { UserDefaults().removePersistentDomain(forName: suite) }
            aiSettings.autoDrafts = AutoDraftSettingsModel(defaults: defaults, usedToday: { 3 }, didChange: {})
            aiSettings.writerProfile = WriterProfileEditorModel(
                load: { WriterProfile(name: "Sam Rivera", jobTitle: "Founder", company: "Rivera Studio",
                                      companyDescription: "A small design studio.", updatedAt: Date()) },
                save: { _ in })
            #if os(macOS)
            let platform = WritingStylePlatform.mac
            #else
            let platform = WritingStylePlatform.iPhone
            #endif
            aiSettings.writingStyle = WritingStyleCoordinator(dependencies: .init(
                loadStyle: { nil },
                loadState: { WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: true, lastFailure: nil) },
                saveStyle: { _ in }, clearStyle: {}, recordAutomaticAttempt: { _ in }, recordFailure: { _ in },
                enqueue: { "job" },
                activeJob: { nil }, job: { _ in nil }, cancelJob: { _ in },
                providerID: { aiSettings.selectedProviderID }, providerName: { "Anthropic" }, isNodeUser: { false },
                platform: platform, now: Date.init, backgroundTask: .system, pollInterval: .milliseconds(10),
                didChangeStyle: {}
            ))

            // Mail store: the Inbox's splits and notification rows, and Signatures.
            let url = SQLiteTestFiles.databaseURL("settings-audit")
            test.addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
            let store = try SQLiteMailStore(path: url.path)
            try store.migrate()
            try store.cacheAccounts([Account(
                id: directAccountID, displayName: "Personal", email: EmailAddress("me@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")])
            let splits = InboxSplitsModel(store: store, defaults: defaults)
            await splits.load(accountFilter: .all)
            let signatures = SignaturesViewModel(
                store: store, accounts: { [(id: directAccountID, address: "me@example.com", title: "Personal")] },
                hasNodeAccount: { false })
            try signatures.save(SignatureDraft(name: "Work", bodyMarkdown: "Sam Rivera\nRivera Studio · rivera.example"))
            try signatures.save(SignatureDraft(name: "Short", bodyMarkdown: "Sam"))

            let epoch = Date(timeIntervalSince1970: 1_790_000_000)
            let snippets = SnippetsViewModel.preview(templates: [
                MailTemplate(id: "tpl_a", name: "Thanks", subject: "Thanks!", bodyMarkdown: "Thanks for getting back to me.", createdAt: epoch),
                MailTemplate(id: "tpl_b", name: "Intro call", to: "", subject: "Quick call?",
                             bodyMarkdown: "Would you have 20 minutes this week for a quick call?", createdAt: epoch),
            ])

            // The Sync Node page, its notifications, and the Node's mail accounts.
            var host = PlainpostSettingsHost()
            host.signatures = signatures
            // Advanced › Mail engine: an empty diagnostics directory (no crashes).
            let diagnostics = FileManager.default.temporaryDirectory.appendingPathComponent("settings-audit-core-\(UUID().uuidString)")
            try FileManager.default.createDirectory(at: diagnostics, withIntermediateDirectories: true)
            test.addTeardownBlock { try? FileManager.default.removeItem(at: diagnostics) }
            host.coreDiagnosticsDirectory = diagnostics
            let nodeAccounts = [
                NodeMailAccount(logicalMailboxID: nodeMailboxID, providerIdentity: "oleh@example.com", providerKind: "gmail",
                                isPrimary: true, state: .ready,
                                mailboxes: [SyncNodeProviderMailbox(displayName: "Inbox", mailboxHandle: "INBOX", role: "inbox",
                                                                    logicalMailboxID: nodeMailboxID)]),
                NodeMailAccount(logicalMailboxID: brokenMailboxID, providerIdentity: "work@gmail.com", providerKind: "gmail",
                                isPrimary: false, state: .authenticationRequired, mailboxes: []),
            ]
            host.nodeMailAccounts = nodeAccounts
            let accountsModel = SyncNodeAccountsModel(read: { nodeAccounts })
            await accountsModel.refresh()
            host.syncNodeAccounts = accountsModel
            host.syncNodeSignInAgain = SyncNodeSignInAgainModel { _, _ in .failed("Not in a snapshot") }
            var nodeSettings: SyncNodeSettingsViewModel?
            switch node {
            case .entry:
                let page = NodeAccountPageModel(dependencies: .init(
                    performer: AuditNodeRunner(state: .none, notifications: .unavailable),
                    authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha’s MacBook Pro",
                    profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
                await page.refresh()
                host.nodeAccountPage = page
            case .member(let notifications, let origin):
                let state = PlainpostNodeAccountState(
                    membership: .member, hasSession: true, host: "node.example.ts.net",
                    devices: [
                        .init(id: "d1", platform: "macos", label: "Olha’s MacBook Pro", isThisDevice: true),
                        .init(id: "d2", platform: "ios", label: "Olha’s iPhone", isThisDevice: false),
                    ],
                    sync: .current)
                let page = NodeAccountPageModel(dependencies: .init(
                    performer: AuditNodeRunner(state: state, notifications: notifications),
                    authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha’s MacBook Pro",
                    profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
                page.notificationsDriver = .init(
                    configuredOrigin: { origin },
                    signIn: { _ in throw CancellationError() },
                    verify: { _ in throw CancellationError() })
                await page.refresh()
                await page.loadNotifications()
                host.nodeAccountPage = page
                nodeSettings = SyncNodeSettingsViewModel(
                    snapshot: SyncNodeSettingsSnapshot(
                        version: "node-9.4.1", reachability: "reachable", syncLag: "2s",
                        storage: "1500000000/10000000000 bytes", provider: "gmail-identity",
                        mailboxAssignments: ["Inbox"], backup: "verified",
                        endpoint: "https://node.example", updateStatus: "Current"),
                    operationsController: SyncNodeOperationsController(client: AuditInertOperationsClient()))
            case .hosted:
                let state = PlainpostNodeAccountState(
                    membership: .member, hasSession: true, host: "plainpost-sync.example",
                    devices: [
                        .init(id: "d1", platform: "macos", label: "Olha’s MacBook Pro", isThisDevice: true),
                        .init(id: "d2", platform: "ios", label: "Olha’s iPhone", isThisDevice: false),
                    ],
                    sync: .current)
                let search = PlainpostNodeSearchSettings(bodyIndex: false, accounts: [])
                let page = NodeAccountPageModel(dependencies: .init(
                    performer: AuditNodeRunner(state: state, notifications: .init(available: true, state: .on, features: [CentralLinkCapability.push]),
                                               search: search),
                    authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha’s MacBook Pro",
                    profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)))
                page.notificationsDriver = .init(
                    configuredOrigin: { URL(string: "https://plainpost-api.example.com") },
                    signIn: { _ in throw CancellationError() },
                    verify: { _ in throw CancellationError() })
                await page.refresh()
                await page.loadNotifications()
                host.nodeAccountPage = page
                #if os(macOS)
                let platform = AccountPlatform.macos
                #else
                let platform = AccountPlatform.ios
                #endif
                let central = AuditCentral()
                let hostedState = try? NodeSyncHostedState(state: "active")
                let sync = PlainpostSyncModel(page: page, dependencies: .init(
                    central: { central }, centralOrigin: { nil },
                    appleSignIn: { _ in throw HostedCentralError.untrusted }, linkVerify: { _ in throw HostedCentralError.untrusted },
                    localNodeID: { "11111111-1111-4111-8111-111111111111" }, hostedNodeState: { hostedState },
                    journal: AuditJournal(), platform: platform, turnOnOffered: true,
                    sleep: { _ in throw CancellationError() }, moves: nil))
                host.plainpostSync = sync
                host.nodeMailAccounts = nodeAccounts
                keepAlive.append(sync)
                let node = SyncNodeSettingsViewModel(
                    snapshot: SyncNodeSettingsSnapshot(
                        version: "node", reachability: "reachable", syncLag: "2s", storage: "1500000000/10000000000 bytes",
                        provider: "p", mailboxAssignments: [], backup: "verified", endpoint: "https://node.example",
                        updateStatus: "Current"),
                    refreshFeatures: { ["data_export.v1", "hosted.v1"] })
                await node.refresh()
                nodeSettings = node
            }

            // Settings › Privacy › Connected clients: the Mac's, over a real writer core with one approved client.
            #if os(macOS)
            if mcpClients {
                let dir = FileManager.default.temporaryDirectory.appendingPathComponent("settings-audit-mcp-\(UUID().uuidString)", isDirectory: true)
                let core = try PlainpostCore(configuration: .init(dataDirectory: dir, role: .writer, debugHooks: true))
                test.addTeardownBlock { core.close(); try? FileManager.default.removeItem(at: dir) }
                let model = MCPClientsModel(
                    client: CoreAgentGrants(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) }),
                    accounts: { [MCPClientAccount(id: directAccountID.rawValue, name: "me@example.com")] })
                let key = P256.Signing.PrivateKey()
                let code = try XCTUnwrap(AgentClientPairingCode(
                    clientName: "claude", agentKey: Base64URL.encode(key.publicKey.x963Representation)))
                var approval = MCPClientApproval()
                approval.pairingCodeText = code.text
                approval.label = "Claude Desktop"
                _ = await model.approve(approval)
                model.refresh()
                host.mcpClients = model
                keepAlive.append(core)
            }
            #endif

            // Calendars: a Node account and a Direct one, the Direct one with a CalDAV calendar.
            let core = AuditCalendarCore()
            let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
            let calendar = await service.merged(accounts: [
                .init(accountID: "acc_node", route: .node), .init(accountID: directAccountID.rawValue, route: .direct),
            ])
            keepAlive.append(core)

            let notificationPermission = NotificationPermissionModel(center: AuditNotificationCenter(), defaults: defaults)
            await notificationPermission.refresh()

            return Fixture(
                accountSetup: accountSetup, aiSettings: aiSettings,
                translation: TranslationLanguageSettingsViewModel(options: [.init(id: "en", localizedName: "English")]),
                auditLog: .preview(), maintenance: .preview(accountSetup: accountSetup), mailRules: .preview(),
                mailLabels: .preview(), snippets: snippets, splits: splits, nodeSettings: nodeSettings,
                calendar: hasCalendar ? calendar : nil, host: host, notificationPermission: notificationPermission,
                keepAlive: keepAlive)
        }

        /// The page at `destination`, as each app hosts it.
        func page(_ destination: PlainpostSettingsDestination) -> AnyView {
            #if os(macOS)
            wrap(SettingsWorkspace(
                selection: .constant(destination), accountSetup: accountSetup, nodeSettings: nodeSettings,
                aiProviderSettings: aiSettings, translationSettings: translation,
                aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus, auditLog: auditLog, mailRules: mailRules,
                mailLabels: mailLabels, mailTemplates: snippets, maintenance: maintenance, inboxSplits: splits))
            #else
            wrap(NavigationStack {
                SettingsDetailWorkspace(
                    destination: destination, accountSetup: accountSetup, deviceAccount: nil, nodeSettings: nodeSettings,
                    aiProviderSettings: aiSettings, translationSettings: translation,
                    aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus, auditLog: auditLog, mailRules: mailRules,
                    mailLabels: mailLabels, mailTemplates: snippets, maintenance: maintenance, inboxSplits: splits)
                .navigationTitle(destination.title(accountSetup: accountSetup, nodeAccounts: host.nodeMailAccounts))
                .navigationBarTitleDisplayMode(.inline)
            })
            #endif
        }

        /// The hosts' environment: the post-blue accent, the settings host, the calendar.
        func wrap<V: View>(_ view: V) -> AnyView {
            AnyView(view
                .environment(\.plainpostCalendarAuthority, calendar)
                .plainpostSettingsHost(host)
                .environment(\.notificationPermissionModel, notificationPermission)
                .mailContactDirectory(ContactDirectoryModel.designPreview())
                .tint(PlainpostTokens.Palette.accent))
        }
    }

    // MARK: Rendering

    #if os(macOS)
    private func render(_ view: AnyView, name: String, dark: Bool) async throws {
        let width = SettingsWorkspace.windowWidth
        var height: CGFloat = 900
        let appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        let hosting = NSHostingView(rootView: view
            // Off-screen capture can't draw Liquid Glass; the kit's glass buttons draw bordered.
            .environment(\.formGlassDrawsFlat, true)
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.sizingOptions = []
        hosting.appearance = appearance
        hosting.frame = NSRect(x: 0, y: 0, width: width, height: height)
        let window = NSWindow(contentRect: NSRect(x: -30_000, y: -30_000, width: width, height: height),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = appearance
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        try await settle(hosting)
        // Grow the window until the page's scroll view holds its whole content.
        for _ in 0..<4 {
            let overflow = Self.scrollViews(in: hosting).map { ($0.documentView?.frame.height ?? 0) - $0.contentView.bounds.height }.max() ?? 0
            guard overflow > 1, height < 8_000 else { break }
            height = min(8_000, height + overflow.rounded(.up))
            window.setContentSize(NSSize(width: width, height: height))
            hosting.frame = NSRect(x: 0, y: 0, width: width, height: height)
            try await settle(hosting)
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        try data.write(to: directory.appendingPathComponent("\(Self.platform)-\(name)-\(dark ? "dark" : "light").png"))
    }

    private func settle(_ hosting: NSView) async throws {
        for _ in 0..<40 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
    }

    private static func scrollViews(in view: NSView) -> [NSScrollView] {
        ((view as? NSScrollView).map { [$0] } ?? []) + view.subviews.flatMap { scrollViews(in: $0) }
    }
    #else
    private func render(_ view: AnyView, name: String, dark: Bool) async throws {
        let width: CGFloat = 393
        var height: CGFloat = 852
        let scene = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first
        let window = scene.map { UIWindow(windowScene: $0) } ?? UIWindow()
        window.overrideUserInterfaceStyle = dark ? .dark : .light
        window.frame = CGRect(x: 0, y: 0, width: width, height: height)
        // Off-screen capture can't draw Liquid Glass; the kit's glass buttons draw bordered.
        let host = UIHostingController(rootView: view.environment(\.formGlassDrawsFlat, true))
        window.rootViewController = host
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        try await settle(host.view)
        // Grow the window until the page's scroll view holds its whole content.
        for _ in 0..<4 {
            let overflow = Self.scrollViews(in: host.view).map { scroll in
                scroll.contentSize.height - (scroll.bounds.height - scroll.adjustedContentInset.top - scroll.adjustedContentInset.bottom)
            }.max() ?? 0
            guard overflow > 1, height < 8_000 else { break }
            height = min(8_000, height + overflow.rounded(.up))
            window.frame = CGRect(x: 0, y: 0, width: width, height: height)
            host.view.frame = window.bounds
            try await settle(host.view)
        }
        // A list that grew with the window can keep the offset it scrolled to; capture from the top.
        for scroll in Self.scrollViews(in: host.view) {
            scroll.setContentOffset(CGPoint(x: 0, y: -scroll.adjustedContentInset.top), animated: false)
        }
        try await settle(host.view)
        let bounds = host.view.bounds
        let format = UIGraphicsImageRendererFormat()
        format.scale = 2
        let png = UIGraphicsImageRenderer(bounds: bounds, format: format).pngData { context in
            if !host.view.drawHierarchy(in: bounds, afterScreenUpdates: true) {
                host.view.layer.render(in: context.cgContext)
            }
        }
        XCTAssertGreaterThan(png.count, 10_000, "an empty capture")
        try png.write(to: directory.appendingPathComponent("\(Self.platform)-\(name)-\(dark ? "dark" : "light").png"))
    }

    private func settle(_ view: UIView) async throws {
        for _ in 0..<20 {
            try await Task.sleep(for: .milliseconds(25))
            view.setNeedsLayout()
            view.layoutIfNeeded()
        }
    }

    private static func scrollViews(in view: UIView) -> [UIScrollView] {
        ((view as? UIScrollView).map { [$0] } ?? []) + view.subviews.flatMap { scrollViews(in: $0) }
    }
    #endif
}

// MARK: Editors and sheets

/// Rules & Labels' pushed editors, and the settings sheets (Signatures, Snippets, Splits, Change Password, the label
/// confirmation), as each app shows them.
extension SettingsDesignAuditSnapshotTests {
    func testRuleEditor() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            fixture.mailRules.reload()
            fixture.mailRules.selectRule(id: "preview-global")
            try await render(fixture.page(.section(.rulesLabels)), name: "rules-editor", dark: dark)
        }
    }

    /// AI › Translate messages to: the iPhone's pushed searchable list, the Mac's popover.
    func testTranslationLanguagePicker() async throws {
        let translation = TranslationLanguageSettingsViewModel(
            options: TranslationLanguageCatalog.options(locale: Locale(identifier: "en")), preferenceStore: nil,
            preferredLanguageIDs: ["uk", "de"])
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            #if os(iOS)
            try await render(fixture.wrap(Self.stack(TranslationLanguagePage(viewModel: translation))), name: "ai-translation-language", dark: dark)
            #else
            try await render(fixture.wrap(AnyView(TranslationLanguagePickerPopover(viewModel: translation, isPresented: .constant(true)))),
                             name: "ai-translation-language", dark: dark)
            #endif
        }
    }

    func testLabelEditor() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            await fixture.mailLabels.load()
            if let first = fixture.mailLabels.labels.first { fixture.mailLabels.selectLabel(id: first.id) }
            try await render(fixture.page(.section(.rulesLabels)), name: "labels-editor", dark: dark)
        }
    }

    func testSheets() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            let signatures = try XCTUnwrap(fixture.host.signatures)
            let signature = try XCTUnwrap(signatures.signatures.first)
            try await render(fixture.wrap(SignatureEditorView(
                model: signatures,
                draft: SignatureDraft(id: signature.id, name: signature.name, bodyMarkdown: signature.bodyMarkdown))),
                name: "sheet-signature", dark: dark)
            let template = try XCTUnwrap(fixture.snippets.templates.first)
            fixture.snippets.beginEditing(template)
            try await render(fixture.wrap(SnippetEditorView(model: fixture.snippets, draft: try XCTUnwrap(fixture.snippets.editor))),
                             name: "sheet-snippet", dark: dark)
            let library = SplitLibraryModel(splits: fixture.splits)
            try await render(fixture.wrap(SplitLibrarySheet(library: library, route: .library, close: {})),
                             name: "sheet-split-library", dark: dark)
            try await render(fixture.wrap(SplitLibrarySheet(
                library: library, route: .filter(library.draftFilter(prefillSender: "anna@example.com")), close: {})),
                name: "sheet-split-filter", dark: dark)
            try await render(fixture.wrap(CredentialReplacementSheet(viewModel: fixture.accountSetup, close: {})),
                             name: "sheet-change-password", dark: dark)
            // Delete's preview, as the editor asks for it (the design-preview state is the Mac's).
            let labels = MailLabelsViewModel.preview(state: .standard)
            await labels.load()
            labels.selectLabel(id: MailLabelDefinition.globalSmart.id)
            await labels.previewDeletion()
            XCTAssertNotNil(labels.confirmation)
            try await render(fixture.wrap(MailLabelConfirmationDesignPreview(viewModel: labels)),
                             name: "sheet-label-delete", dark: dark)
        }
    }
}

// MARK: Stand-ins

private struct AuditEmptyLog: AuditLogHandling {
    func rows() throws -> [AuditLogRowModel] { [] }
}


/// Answers every Node-account command with `state`, Notifications with `notifications`, and search settings with `search`.
private struct AuditNodeRunner: PlainpostNodeTrustPerforming {
    let state: PlainpostNodeAccountState
    let notifications: PlainpostNodeNotifications
    var search = PlainpostNodeSearchSettings(bodyIndex: false, accounts: [])
    /// Add a Device's code, and what waiting for a request answers (nil: still waiting).
    var code: PlainpostNodeTrustReply.JoinCode?
    var waitReply: PlainpostNodeTrustReply?

    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        if case .createCode = command, let code {
            return PlainpostNodeTrustReply(state: state, outcome: .code(code))
        }
        if case .waitForJoinRequest = command, let waitReply {
            return waitReply
        }
        if case .notificationsState = command {
            return PlainpostNodeTrustReply(state: state, outcome: .notifications(notifications))
        }
        if case .searchSettings = command {
            return PlainpostNodeTrustReply(state: state, outcome: .searchSettings(search))
        }
        return PlainpostNodeTrustReply(state: state)
    }
}

private final class AuditJournal: PlainpostSyncJournalStoring, @unchecked Sendable {
    private var value = PlainpostSyncJournal()
    func load() -> PlainpostSyncJournal { value }
    func save(_ journal: PlainpostSyncJournal) { value = journal }
}

/// Plainpost Sync's server for a render: an active account with a ready tenant; everything else refused.
private final class AuditCentral: HostedCentralServing, @unchecked Sendable {
    private func tenant() -> HostedTenant {
        HostedTenant(
            id: "t-1", state: .ready, step: nil, failure: nil, origin: nil, nodeID: "11111111-1111-4111-8111-111111111111",
            bootstrap: nil, erase: nil, eraseScheduledAt: nil, createdAt: Date(timeIntervalSince1970: 0))
    }
    func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.untrusted }
    func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession { throw HostedCentralError.untrusted }
    func hasSession() async -> Bool { true }
    func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
    func status() async throws -> HostedStatus { HostedStatus(account: .active, entitlements: [], tenant: tenant(), trialEndsAt: nil, renewsAt: nil) }
    func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
    func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
    func tenant(id: String) async throws -> HostedTenant { tenant() }
    func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
    func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
    func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
    func signOut() async {}
}

private struct AuditInertOperationsClient: SyncNodeOperationsClient {
    func status() async throws -> SyncNodeStatus { throw AccountRuntimeError.secretUnavailable }
    func backup() async throws -> SyncNodeStatus { throw AccountRuntimeError.secretUnavailable }
}

/// A scripted core for the calendar: the Node account offers CalDAV, the Direct account has one CalDAV calendar.
private final class AuditCalendarCore: @unchecked Sendable {
    func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
        switch request {
        case .calendarAccess(let read):
            let route: CoreAPIV1.CalendarRoute = read.accountID == "acc_node" ? .node : .direct
            return .init(ok: true, result: .calendarAccessResult(.init(accountID: read.accountID, route: route, state: .connect)))
        case .calendarCapabilities:
            return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                enabled: true, version: 1, providers: [.caldav], google: .init(configured: false))))
        case .calendarConnections(let read):
            return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                .init(accountID: $0, route: $0 == "acc_node" ? .node : .direct,
                      connections: $0 == "acc_node" ? [] : [Self.connection])
            })))
        case .calendarRefresh(let refresh):
            return .init(ok: true, result: .calendarRefreshResult(.init(accounts: refresh.accountIDs.map {
                .init(accountID: $0, route: .direct, stale: false)
            })))
        case .calendarWindow(let read):
            return .init(ok: true, result: .calendarWindowResult(.init(events: [], accounts: read.accountIDs.map {
                .init(accountID: $0, route: .direct, stale: false, coverage: "complete")
            })))
        default:
            return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
        }
    }

    private static let connection = CoreAPIV1.CalendarWireConnection(
        id: "conn-a", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .caldavServer, enabled: true,
        calendars: [.init(id: "work", name: "Work", color: "#3366CC", timezone: "UTC", writable: true, scheduling: false, meet: false)])
}

// MARK: Part D: the Node sheets, sign in again, no calendar, AI Index, Plainpost Sync's search step

extension SettingsDesignAuditSnapshotTests {
    private static let memberState = PlainpostNodeAccountState(
        membership: .member, hasSession: true, host: "node.example.ts.net",
        devices: [
            .init(id: "d1", platform: "macos", label: "Olha’s MacBook Pro", isThisDevice: true),
            .init(id: "d2", platform: "ios", label: "Olha’s iPhone", isThisDevice: false),
        ],
        sync: .current)

    /// A connected Node page whose Add a Device answers with `waitReply` once its code shows.
    private func addDevicePage(waitReply: PlainpostNodeTrustReply?) async -> NodeAccountPageModel {
        let page = NodeAccountPageModel(dependencies: .init(
            performer: AuditNodeRunner(
                state: Self.memberState, notifications: .init(available: true, state: .off),
                code: .init(url: "plainpost-join:v1?h=node.example.ts.net&c=AUDIT", expiresAt: Date().addingTimeInterval(540)),
                waitReply: waitReply),
            authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Olha’s MacBook Pro",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil),
            pollInterval: .milliseconds(20)))
        await page.refresh()
        await page.startAddDevice()
        // The request (or the expiry) arrives on the code's own wait.
        for _ in 0..<50 where waitReply != nil {
            if case .showing = page.addDevice { try? await Task.sleep(for: .milliseconds(20)) } else { break }
        }
        return page
    }

    func testNodeSheets() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .member(.init(available: true, state: .off)),
                                                 mcpClients: false)
            // Add a Device: the code, a device asking, the code run out.
            let showing = await addDevicePage(waitReply: nil)
            XCTAssertTrue(showing.addDevice.isCodeStage, "\(showing.addDevice)")
            try await render(fixture.wrap(NodeAccountAddDeviceSheet(model: showing)), name: "sheet-add-device", dark: dark)
            showing.cancelAddDevice()
            let request = PlainpostNodeTrustReply.JoinRequest(deviceID: "d3", platform: "ios", label: "Sam’s iPhone", existingMember: false)
            let requested = await addDevicePage(waitReply: .init(state: Self.memberState, outcome: .joinRequest(request)))
            try await render(fixture.wrap(NodeAccountAddDeviceSheet(model: requested)), name: "sheet-add-device-request", dark: dark)
            let expired = await addDevicePage(waitReply: .init(state: Self.memberState, failure: .expired))
            try await render(fixture.wrap(NodeAccountAddDeviceSheet(model: expired)), name: "sheet-add-device-expired", dark: dark)

            // Join with a Code: the code to paste, a link to confirm, a code that isn't one.
            let entry = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            let page = try XCTUnwrap(entry.host.nodeAccountPage)
            page.presentJoin()
            try await render(entry.wrap(NodeAccountJoinSheet(model: page)), name: "sheet-join", dark: dark)
            page.openJoinLink(try XCTUnwrap(URL(string: "plainpost-join:v1?h=node.example.ts.net&c=AUDIT")))
            try await render(entry.wrap(NodeAccountJoinSheet(model: page)), name: "sheet-join-confirm", dark: dark)
            page.presentJoin()
            await page.join(code: "not a code")
            try await render(entry.wrap(NodeAccountJoinSheet(model: page)), name: "sheet-join-failed", dark: dark)
        }
    }

    /// An account page whose account must sign in again: Gmail still signed in with Google, and a password set aside.
    func testAccountSignInAgain() async throws {
        let gmail = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))
        let imap = Account(id: AccountID("acc_imap"), displayName: "Work", email: EmailAddress("ada@example.com"),
                           imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        for (name, account, method) in [("accounts-reauth-google", gmail, AccountAuthenticationMethod.googleOAuth),
                                         ("accounts-reauth-password", imap, .password)] {
            for dark in [false, true] {
                let setup = AccountSetupViewModel(
                    setup: AuditAccountSetupService(), account: account, accounts: [account],
                    accountAuthenticationProvider: { _ in AccountAuthenticationSummary(method: method, state: .reauthorizationRequired) })
                let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false,
                                                     accountSetup: setup)
                try await render(fixture.page(.account(account.id)), name: name, dark: dark)
            }
        }
    }

    /// Calendars with no calendar to show, and the same page with Try Again (a device account's).
    func testCalendarsUnavailable() async throws {
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false,
                                                 hasCalendar: false)
            try await render(fixture.page(.section(.calendars)), name: "calendars-unavailable", dark: dark)
            let retry = NavigationStack { CalendarSettingsDetail.unavailablePage(retry: {}) }
                #if os(macOS)
                .frame(width: SettingsWorkspace.windowWidth)
                #endif
            try await render(fixture.wrap(retry), name: "calendars-unavailable-retry", dark: dark)
        }
    }

    /// The AI index's status (Advanced › AI Index Status), and Plainpost Sync's search step in its flow.
    func testAIIndexAndSearchStep() async throws {
        NodeWordingStore.shared.wording = .hosted
        defer { NodeWordingStore.shared.wording = .selfHost }
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .hosted, mcpClients: false)
            let index = NavigationStack { AIIndexStatusWorkspace(status: InboxViewModel.designPreview().aiIndexStatus) }
                #if os(macOS)
                .frame(width: SettingsWorkspace.windowWidth)
                #endif
            try await render(fixture.wrap(index), name: "ai-index", dark: dark)
            let sync = try XCTUnwrap(fixture.host.plainpostSync)
            let search = PlainpostSyncStepView(model: sync, step: .search)
                #if os(macOS)
                .frame(width: 520)
                #endif
            try await render(fixture.wrap(search), name: "sync-search-step", dark: dark)
        }
    }

    /// What both apps now share: a thread's invitation cards, Remind Me's typed time ("fri 3pm", and one the core
    /// doesn't understand), and Plainpost Sync's Google Calendar row (to connect, and refused).
    func testSharedSurfaces() async throws {
        let now = Date(timeIntervalSince1970: 1_790_000_000)
        let suite = "settings-audit-remind-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        addTeardownBlock { UserDefaults().removePersistentDomain(forName: suite) }
        #if os(macOS)
        let platform = PlainpostSyncCopy.Platform.mac
        #else
        let platform = PlainpostSyncCopy.Platform.iPhone
        #endif
        for dark in [false, true] {
            let fixture = try await Fixture.make(test: self, ai: .vendor(.anthropic, key: ""), node: .entry, mcpClients: false)
            for scenario in ["default", "multi", "pending"] {
                let cards = ThreadInvitationDesignPreview.view(scenario: scenario)
                    #if os(macOS)
                    .frame(width: 700, height: 640)
                    #endif
                try await render(fixture.wrap(cards), name: "invitation-\(scenario)", dark: dark)
            }

            for (name, typed) in [("remind-typed", "fri 3pm"), ("remind-typed-unparsed", "when the moon is full")] {
                let picker = RemindMePickerModel.forCompose(
                    setFollowUp: { _ in }, parser: TestCoreGrammar.reminderDateParser, now: { now },
                    calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_US"), defaults: defaults)
                picker.text = typed
                #if os(macOS)
                let view = RemindMePopover(model: picker, close: {}).fixedSize().padding(40)
                #else
                let view = RemindMeSheet(picker: picker, close: {})
                #endif
                try await render(fixture.wrap(view), name: name, dark: dark)
            }

            let moves = SyncNodeAccountMoveModel { _ in .moved }
            moves.refresh(directAccounts: [.init(id: AccountID("audit-icloud"), email: "ada@icloud.example", kind: .password)])
            let open = PlainpostSyncChecklistModel(moves: moves, connectCalendar: { .connected }, journal: AuditJournal())
            let refusedMoves = SyncNodeAccountMoveModel { _ in .moved }
            refusedMoves.refresh(directAccounts: [.init(id: AccountID("audit-icloud"), email: "ada@icloud.example", kind: .password)])
            let refused = PlainpostSyncChecklistModel(
                moves: refusedMoves, connectCalendar: { .failed("Google Calendar access was denied.") }, journal: AuditJournal())
            await refused.connectCalendar()
            let checklists = ScrollView {
                VStack(alignment: .leading, spacing: 32) {
                    PlainpostSyncChecklistView(checklist: open, platform: platform, onContinue: {})
                    PlainpostSyncChecklistView(checklist: refused, platform: platform, onContinue: {})
                }
                .padding(20)
            }
            .background(PlainpostTokens.Palette.canvas)
            #if os(macOS)
            .frame(width: 520, height: 600)
            #endif
            try await render(fixture.wrap(checklists), name: "sync-calendar-row", dark: dark)
        }
    }
}

private struct AuditAccountSetupService: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult {
        throw CancellationError()
    }

    func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}

/// The system's notification permission for a render: allowed.
private struct AuditNotificationCenter: SystemNotificationCenterAdapting {
    func authorizationStatus() async -> LocalNotificationAuthorization { .authorized }
    func requestAuthorization() async throws -> LocalNotificationAuthorization { .authorized }
    func add(_ notification: PlainpostNotification) async throws {}
    func remove(identifiers: [String]) async {}
}
