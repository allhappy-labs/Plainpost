import Foundation
import XCTest
import PlainpostCoreBridge
import PlainpostAccountProtocol
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostSecrets
import PlainpostCoreTestSupport
import PlainpostTestSupport
@testable import PlainpostUI
import PlainpostCoreNodeStore
import PlainpostProtocolTypes

private actor RecordingNotificationCenter: SystemNotificationCenterAdapting {
    private(set) var addedNotifications: [PlainpostNotification] = []

    func authorizationStatus() async -> LocalNotificationAuthorization { .authorized }
    func requestAuthorization() async throws -> LocalNotificationAuthorization { .authorized }
    func add(_ notification: PlainpostNotification) async throws { addedNotifications.append(notification) }
}

private extension Array {
    var only: Element? { count == 1 ? first : nil }
}

/// The iPhone's background refresh with its mail on its writer core (P4-f1): a Direct
/// account registered with the core, synced over TLS from the core's own IMAP fixture
/// (`DebugStartIMAPFixture`), the new message's alert queued from the core's change log
/// (`newMail`) and delivered. The pull-to-refresh pass before it alerts for nothing.
final class IOSCoreMailBackgroundRefreshTests: XCTestCase {
    @MainActor func testCoreBackgroundRefreshAlertsForNewMailAndRefreshDoesNot() async throws {
        // As on the phone: the app DB, and its writer core in `Core/` beside it (a short folder: the
        // Mac runtime's local API socket path is derived from the database's).
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("icr-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let vault = InMemoryCredentialVault()
        let host = CoreSecretHost(vault: vault)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true,
                                 newMailWindow: .seconds(24 * 60 * 60)),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        defer { core.close() }
        let email = "reader@example.test"
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: email, password: "incoming", messageCount: 3))) else { return XCTFail("no IMAP fixture") }

        let url = root.appendingPathComponent("p.sqlite")
        // It seeds moved tables through the store: a test seeding attach (P4-f3).
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(
            id: AccountID("acc_core_refresh_example_test"), displayName: "Reader", email: EmailAddress(email),
            imapHost: fixture.host, imapPort: UInt16(fixture.port), smtpHost: fixture.host, smtpPort: fixture.smtpPort ?? 465)
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try await vault.store(Data("incoming".utf8), for: MailCredentialKeys.imapPassword(account.id))
        try await vault.store(Data("incoming".utf8), for: MailCredentialKeys.smtpPassword(account.id))

        let engine = IOSCoreMailEngine.shared(core: core)
        try CoreTestRegistry.register(account, on: core, imap: .ssl, smtp: .implicitTLS)
        let center = RecordingNotificationCenter()
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: url,
                runtimeDependencies: IOSLocalMailRuntimeDependencies(credentials: vault, coreMail: engine)),
            notificationScheduler: NoopLocalNotificationScheduler(),
            macNewMailDeliveryFactory: { store in
                MacNewMailDelivery(store: store, center: center, previewEnabled: { true }, soundsEnabled: { false })
            })
        await engine.prepare(store: store)

        // The user's refresh: the first import, silent.
        XCTAssertEqual(store.deviceDirectSyncAccounts().map(\.id), [account.id])
        let results = await runtime.syncAllDirectMailNow()
        XCTAssertEqual(results.count, 1)
        XCTAssertNoThrow(try results[account.id]?.get())
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "INBOX").count, 3)
        let silent = await center.addedNotifications
        XCTAssertEqual(silent, [])

        // A background window with nothing new alerts for nothing.
        let quiet = await runtime.refreshDirectMailInBackground()
        XCTAssertTrue(quiet)
        let stillSilent = await center.addedNotifications
        XCTAssertEqual(stillSilent, [])

        // New mail on the server; the BGTask's window (RunFor) finds it and alerts.
        let anchor = try XCTUnwrap(fixture.certificateDER.flatMap { Data(base64Encoded: $0) })
        try await FixtureIMAPAppender.append(
            host: fixture.host, port: UInt16(fixture.port), anchorDER: anchor, username: email, password: "incoming",
            message:
            "From: Sender <post@example.test>\r\nTo: \(email)\r\nSubject: Core arrival\r\nDate: \(Self.rfc822(Date().addingTimeInterval(-60)))\r\nMessage-ID: <core-arrival@example.test>\r\n\r\nArrived\r\n")
        let synced = await runtime.refreshDirectMailInBackground()
        await runtime.shutdown()

        XCTAssertTrue(synced)
        XCTAssertTrue(try store.mailboxListMessages(inMailboxPath: "INBOX").map(\.subject).contains("Core arrival"))
        let added = await center.addedNotifications
        XCTAssertEqual(added.count, 1, "one alert for the arrival: \(added)")
        XCTAssertEqual(added.first?.categoryIdentifier, "new_mail")
        let arrival = try XCTUnwrap(try store.mailboxListMessages(inMailboxPath: "INBOX").first { $0.subject == "Core arrival" })
        XCTAssertEqual(
            added.first?.userInfo["plainpost.openToken"],
            NotificationOpaqueIdentities.messageToken(for: arrival.id.rawValue)
        )
    }

    private static func rfc822(_ date: Date) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.dateFormat = "EEE, dd MMM yyyy HH:mm:ss Z"
        return formatter.string(from: date)
    }
}
