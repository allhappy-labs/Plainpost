#if os(macOS)
import AppKit
import SwiftUI
import XCTest
import PlainpostCore
import PlainpostTestSupport
import PlainpostDB
@_spi(DesignPreview) @testable import PlainpostUI
import PlainpostNodeTransport

/// Design snapshots of the Mac's side screens, rendered off screen to PNG in light and dark:
/// the calendar week with the Ask panel (AI off) beside it, Settings on an account page, and
/// search results. Runs only with `PLAINPOST_DESIGN_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class MacSideScreensSnapshotTests: XCTestCase {
    private var directory: URL!

    override func tearDown() async throws { CalendarModeTestDefaults.restore() }

    override func setUpWithError() throws {
        CalendarModeTestDefaults.isolate()
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_DESIGN_SNAPSHOT_DIR to render the Mac side-screen snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    func testCalendarWithAskPanel() async throws {
        for dark in [false, true] {
            let model = CalendarDesignPreview.model(scenario: "normal")
            await model.load(refresh: true)
            let chat = AgentChatModel(title: "Ask Mail", aiIsOff: { true })
            let view = HStack(spacing: 0) {
                Color.gray.opacity(0.08).frame(width: PlainpostTokens.Shell.railWidth + 1)
                CalendarWeekView(model: model)
                    .mailTitleBarBand()
            }
            .askMailSidePanel(isPresented: true) {
                MailRightPanel(slot: .constant(.ask), offersContact: false, contact: nil, chat: chat, close: {}) {
                    AgentChatView(model: chat, close: {}, showsHeader: false)
                }
            }
            try await render(view, size: CGSize(width: 1440, height: 900), to: "calendar-ask-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
            model.stop()
        }
    }

    /// The busy calendar (overlapping meetings every day, leave over several days) in Week, 3 Days and Day.
    func testCalendarBusyGrids() async throws {
        for mode in [CalendarViewMode.week, .threeDay, .day] {
            for dark in [false, true] {
                UserDefaults.standard.set(mode.rawValue, forKey: CalendarViewMode.storageKey)
                let model = CalendarDesignPreview.model(scenario: "busy")
                model.mode = mode
                await model.load(refresh: true)
                let view = CalendarWeekView(model: model).mailTitleBarBand()
                try await render(view, size: CGSize(width: 1200, height: 800), to: "calendar-busy-\(mode.rawValue)-\(dark ? "dark" : "light").png",
                                 dark: dark, titled: true)
                model.stop()
            }
        }
    }

    /// Ask over Calendar with AI on: the week's question and suggestion rows above the field.
    func testCalendarWithAskPanelAIOn() async throws {
        for dark in [false, true] {
            let model = CalendarDesignPreview.model(scenario: "normal")
            await model.load(refresh: true)
            let chat = AgentChatModel(title: "Ask Mail", aiIsOff: { false })
            chat.isBesideCalendar = true
            let view = HStack(spacing: 0) {
                Color.gray.opacity(0.08).frame(width: PlainpostTokens.Shell.railWidth + 1)
                CalendarWeekView(model: model)
                    .mailTitleBarBand()
            }
            .askMailSidePanel(isPresented: true) {
                MailRightPanel(slot: .constant(.ask), offersContact: false, contact: nil, chat: chat, close: {}) {
                    AgentChatView(model: chat, close: {}, showsHeader: false)
                }
            }
            try await render(view, size: CGSize(width: 1440, height: 900), to: "calendar-ask-on-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
            model.stop()
        }
    }

    func testCalendarAllDay() async throws {
        let model = CalendarDesignPreview.model(scenario: "all-day")
        await model.load(refresh: true)
        let view = HStack(spacing: 0) {
            Color.gray.opacity(0.08).frame(width: PlainpostTokens.Shell.railWidth + 1)
            CalendarWeekView(model: model).mailTitleBarBand()
        }
        try await render(view, size: CGSize(width: 1200, height: 600), to: "calendar-all-day-dark.png", dark: true, titled: true)
        // A week with nothing all day: the band is a thin strip.
        await model.moveWeek(by: 2)
        try await render(view, size: CGSize(width: 1200, height: 600), to: "calendar-empty-all-day-dark.png", dark: true, titled: true)
        model.stop()
    }

    /// Six all-day events on one day: the week's band shows three rows and half the fourth, and scrolls the rest.
    func testCalendarManyAllDay() async throws {
        let model = CalendarDesignPreview.model(scenario: "all-day-many")
        await model.load(refresh: true)
        let view = HStack(spacing: 0) {
            Color.gray.opacity(0.08).frame(width: PlainpostTokens.Shell.railWidth + 1)
            CalendarWeekView(model: model).mailTitleBarBand()
        }
        for dark in [false, true] {
            try await render(view, size: CGSize(width: 1200, height: 600), to: "calendar-many-all-day-\(dark ? "dark" : "light").png", dark: dark, titled: true)
        }
        model.stop()
    }

    /// The event popover over the busy day's detailed cases: a Zoom call with notes, a family calendar's event, an
    /// invitation to answer.
    func testCalendarEventDetails() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        await model.load(refresh: true)
        defer { model.stop() }
        let events = ["sync-2026-09-16", "physio-2026-09-16", "invite-2026-09-16"].compactMap { id in model.events.first { $0.id == id } }
        XCTAssertEqual(events.count, 3)
        for dark in [false, true] {
            let view = HStack(alignment: .top, spacing: 24) {
                ForEach(events, id: \.id) { event in
                    let look = CalendarEventLook(event: event, model: model)
                    CalendarEventPopover(
                        event: event, calendarName: look.calendarName, calendar: model.calendar, tint: look.tint, account: look.account,
                        openThread: { _, _ in }, edit: {}
                    )
                    .background(PlainpostTokens.Elevation.overlaySurface(dark ? .dark : .light), in: RoundedRectangle(cornerRadius: 12))
                    .overlay(RoundedRectangle(cornerRadius: 12).stroke(PlainpostTokens.Elevation.overlayStroke(dark ? .dark : .light)))
                }
            }
            .padding(24)
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            try await render(view, size: CGSize(width: 1140, height: 560), to: "calendar-event-details-\(dark ? "dark" : "light").png",
                             dark: dark, titled: false)
        }
    }

    func testSettingsAccountPage() async throws {
        for dark in [false, true] {
            let accountSetup = AccountSetupViewModel.connectedPreview()
            let view = SettingsWorkspace(
                selection: .constant(nil),
                accountSetup: accountSetup,
                aiProviderSettings: .preview(),
                aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
                auditLog: .preview(),
                mailRules: .preview(),
                mailLabels: .preview(),
                maintenance: .preview(accountSetup: accountSetup)
            )
            .tint(PlainpostTokens.Palette.accent)
            try await render(view, size: CGSize(width: 1120, height: 760), to: "settings-account-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
        }
    }

    func testSettingsGeneralPage() async throws {
        let accountSetup = AccountSetupViewModel.connectedPreview()
        let view = SettingsWorkspace(
            selection: .constant(.section(.general)),
            accountSetup: accountSetup,
            aiProviderSettings: .preview(),
            aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
            auditLog: .preview(),
            mailRules: .preview(),
            mailLabels: .preview(),
            maintenance: .preview(accountSetup: accountSetup)
        )
        .tint(PlainpostTokens.Palette.accent)
        try await render(view, size: CGSize(width: 1120, height: 760), to: "settings-general-dark.png", dark: true, titled: true)
    }

    /// Settings › Inbox › Splits: Important, All with its switch, then the default splits.
    func testSettingsInboxPage() async throws {
        let url = SQLiteTestFiles.databaseURL("settings-inbox-snapshot")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let suite = "settings-inbox-snapshot-\(UUID().uuidString)"
        addTeardownBlock { UserDefaults().removePersistentDomain(forName: suite) }
        let splits = InboxSplitsModel(store: store, defaults: UserDefaults(suiteName: suite)!)
        await splits.load(accountFilter: .all)
        for dark in [false, true] {
            let accountSetup = AccountSetupViewModel.connectedPreview()
            let view = SettingsWorkspace(
                selection: .constant(.section(.inbox)),
                accountSetup: accountSetup,
                aiProviderSettings: .preview(),
                aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
                auditLog: .preview(),
                mailRules: .preview(),
                mailLabels: .preview(),
                maintenance: .preview(accountSetup: accountSetup),
                inboxSplits: splits
            )
            .tint(PlainpostTokens.Palette.accent)
            try await render(view, size: CGSize(width: 1120, height: 900), to: "settings-inbox-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
        }
    }

    /// The Mac Inbox on its All tab, right after Important, with the split tabs' counts read from a store
    /// (the rows are the design preview's).
    func testInboxWithAllSelected() async throws {
        let url = SQLiteTestFiles.databaseURL("inbox-all-snapshot")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = AccountID("acc")
        try store.cacheAccounts([Account(id: account, displayName: "Me", email: EmailAddress("me@example.com"),
                                         imapHost: "imap.example.com", smtpHost: "smtp.example.com")])
        let mail: [(String, SmartCategory)] = [("ada", .personal), ("bob", .personal), ("alert", .notification),
                                                ("news-1", .newsletter), ("news-2", .newsletter), ("receipt", .receipt)]
        for (index, (id, category)) in mail.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress("\(id)@example.com"),
                               subject: id, preview: "", smartCategory: category, labels: [], isSeen: false,
                               mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: Double(index + 1))),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        for dark in [false, true] {
            let session = MailSession.make(viewModel: .designPreview())
            session.connectSplits(store: store, didWrite: {})
            await session.splits.load(accountFilter: .all)
            session.mailbox.setDestination(.smartInbox)
            session.mailbox.selectedSplitID = .all
            let view = PlainpostRootView(session: session, inputs: PlainpostRootView.Inputs())
            try await render(view, size: CGSize(width: 1440, height: 900), to: "mac-inbox-all-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
        }
    }

    func testSearchResults() async throws {
        for dark in [false, true] {
            let view = HStack(spacing: 0) {
                Color.gray.opacity(0.08).frame(width: PlainpostTokens.Shell.railWidth + 1)
                MailSearchWorkspace(viewModel: .designResults(), close: {}, openResult: { _ in },
                                    forceSearchFocusAppearance: true, besideRail: true)
                    .mailTitleBarBand()
            }
            try await render(view, size: CGSize(width: 1440, height: 400), to: "search-\(dark ? "dark" : "light").png",
                             dark: dark, titled: true)
        }
    }

    /// The design kit (`DesignKitGallery`), tall enough to show it whole: the Mac twin of the
    /// iPhone's `ParityCaptureUITests.testCaptureDesignKit`.
    func testDesignKitGallery() async throws {
        for dark in [false, true] {
            try await render(DesignKitGallery(), size: CGSize(width: 1400, height: 4200),
                             to: "design-kit-\(dark ? "dark" : "light").png", dark: dark, titled: false)
        }
    }

    private func render<V: View>(_ view: V, size: CGSize, to name: String, dark: Bool, titled: Bool) async throws {
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .background(PlainpostTokens.Palette.canvas)
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.frame = NSRect(origin: .zero, size: size)
        let style: NSWindow.StyleMask = titled ? [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView] : [.borderless]
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: style, backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        if titled {
            window.titlebarAppearsTransparent = true
            window.titleVisibility = .hidden
            let toolbar = NSToolbar(identifier: "snapshot")
            window.toolbar = toolbar
            window.toolbarStyle = .unifiedCompact
        }
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.setFrame(NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size), display: false)
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        for _ in 0..<60 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        let target = window.contentView?.superview ?? hosting
        target.displayIfNeeded()
        let bitmap = try XCTUnwrap(target.bitmapImageRepForCachingDisplay(in: target.bounds))
        target.cacheDisplay(in: target.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        let url = directory.appendingPathComponent(name)
        try data.write(to: url)
        print("snapshot: \(url.path)")
    }
}
#endif
