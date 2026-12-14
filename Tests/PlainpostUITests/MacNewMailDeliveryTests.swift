import XCTest
import PlainpostAccountProtocol
import PlainpostCore
import GRDB
import PlainpostDB
import PlainpostNotificationAvatar
import PlainpostTestSupport
@testable import PlainpostUI

final class MacNewMailDeliveryTests: XCTestCase {
    func testSchedulerChecksAuthorizationAndAddsWithoutRequestingPermission() async throws {
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let scheduler = UserNotificationsLocalScheduler(adapter: center)
        let notification = PlainpostNotification(
            id: "notification-1",
            title: "Title",
            body: "Body",
            categoryIdentifier: "test",
            userInfo: ["plainpost.openToken": "opaque"],
            playsSound: true
        )

        try await scheduler.schedule(notification)

        let authorizationRequestCount = await center.authorizationRequestCount
        let addedNotifications = await center.addedNotifications
        XCTAssertEqual(authorizationRequestCount, 0)
        XCTAssertEqual(addedNotifications, [notification])
    }

    func testIndividualDeliveryUsesOpaqueMessageTokenAndSubmitsOnce() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let addedNotifications = await center.addedNotifications
        let authorizationRequestCount = await center.authorizationRequestCount
        let notification = try XCTUnwrap(addedNotifications.only)
        XCTAssertEqual(notification.id, fixture.deliveryID)
        XCTAssertEqual(notification.categoryIdentifier, "new_mail")
        XCTAssertEqual(notification.title, "Example Sender")
        XCTAssertEqual(notification.userInfo.keys.sorted(), ["plainpost.openToken"])
        XCTAssertEqual(
            notification.userInfo["plainpost.openToken"],
            NotificationOpaqueIdentities.messageToken(
                for: fixture.messageIDs[0].rawValue
            )
        )
        XCTAssertFalse(notification.userInfo.values.contains(fixture.messageIDs[0].rawValue))
        XCTAssertEqual(try fixture.deliveryRecord().state, .submitted)
        XCTAssertEqual(try fixture.deliveryRecord().attemptCount, 1)
        XCTAssertEqual(authorizationRequestCount, 0)
    }

    // Issue #5: a new-mail alert shows its sender's photo in place of the app icon (a
    // communication notification), on the Mac and in the iPhone's Direct alerts.
    func testAnIndividualAlertNamesItsSenderWithThePhoto() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let photo = Data("photo".utf8)
        let delivery = fixture.delivery(center: center, senderAvatar: {
            NotificationSender(name: $0.name, address: $0.address, imageData: photo)
        })

        await delivery.drainNowForTesting()

        let added = await center.addedNotifications
        let notification = try XCTUnwrap(added.only)
        XCTAssertEqual(notification.sender, NotificationSender(name: "Example Sender", address: "sender@example.com", imageData: photo))
        let conversation = try XCTUnwrap(notification.conversationIdentifier)
        XCTAssertTrue(conversation.hasPrefix("plainpost-thread-"))
        XCTAssertFalse(conversation.contains(fixture.messageIDs[0].rawValue), "opaque, never a mail ID")
    }

    func testWithoutAPhotoTheAlertShowsTheSendersMonogram() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = MacNewMailDelivery(store: fixture.store, center: center, previewEnabled: { true }, soundsEnabled: { true },
                                          dateProvider: { fixture.drainAt })

        await delivery.drainNowForTesting()

        let added = await center.addedNotifications
        let sender = try XCTUnwrap(added.only?.sender)
        XCTAssertEqual(sender.imageData, SenderAvatarImage.monogramPNG(SenderMonogram(sender: "sender@example.com", displayName: "Example Sender")))
    }

    func testAnAlertThatHidesItsPreviewOrSummarizesNamesNoSender() async throws {
        let hidden = try MacDeliveryFixture(messageCount: 1)
        let hiddenCenter = RecordingSystemNotificationCenter(status: .authorized)
        await hidden.delivery(center: hiddenCenter, previewEnabled: false).drainNowForTesting()
        let hiddenAdded = await hiddenCenter.addedNotifications
        XCTAssertEqual(hiddenAdded.only?.title, "New message")
        XCTAssertNil(hiddenAdded.only?.sender, "no sender shown, so no photo")
        XCTAssertNil(hiddenAdded.only?.conversationIdentifier)

        let summary = try MacDeliveryFixture(messageCount: 6)
        let summaryCenter = RecordingSystemNotificationCenter(status: .authorized)
        await summary.delivery(center: summaryCenter).drainNowForTesting()
        let summaryAdded = await summaryCenter.addedNotifications
        XCTAssertNil(summaryAdded.only?.sender, "a summary has many senders")
    }

    func testMessageAlreadyReadIsSuppressedWithoutAdding() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        _ = try fixture.store.markSeen(fixture.messageIDs[0], seen: true, actor: Actor(
            id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser
        ))
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 0)
        XCTAssertEqual(try fixture.deliveryRecord().state, .suppressed)
    }

    func testMessageAPushAlreadyAlertedIsSuppressedWithoutAdding() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let token = NotificationOpaqueIdentities.messageToken(for: fixture.messageIDs[0].rawValue)
        let center = RecordingSystemNotificationCenter(status: .authorized, delivered: [token])
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 0)
        XCTAssertEqual(try fixture.deliveryRecord().state, .suppressed)
    }

    // From an iPhone screenshot: with its Node accounts in fallback (direct sync), the phone
    // alerted for mail the Sync Node had already pushed 15 minutes earlier. Mail synced
    // directly isn't linked to the Node's message, so no token could match. An account the
    // Node pushes this device's alerts for gets none of its own, in any mode.
    func testAnAccountTheSyncNodePushesForGetsNoAlertOfItsOwn() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center, pushedAccounts: [fixture.account.id])

        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 0)
        XCTAssertEqual(try fixture.deliveryRecord().state, .suppressed)
    }

    func testAnAccountTheSyncNodeDoesNotPushForStillAlerts() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center, pushedAccounts: [AccountID("acc-other")])

        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 1)
    }

    // A Sync Node push names the Node's message ID. The alert for the same
    // mirrored message carries that same token, so a device that gets both
    // (the iPhone: its NSE and its own delivery) can show one.
    func testMirroredMessageAlertCarriesTheTokenItsNodePushWould() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        try fixture.linkToNode(fixture.messageIDs[0], nodeMessageID: "node-message-1")
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let added = await center.addedNotifications
        let notification = try XCTUnwrap(added.only)
        XCTAssertEqual(notification.userInfo["plainpost.deepLinkToken"],
                       NotificationOpaqueIdentities.messageToken(for: "node-message-1"))
        XCTAssertEqual(notification.userInfo["plainpost.openToken"],
                       NotificationOpaqueIdentities.messageToken(for: fixture.messageIDs[0].rawValue),
                       "a tap still opens through the local token")
    }

    func testMirroredMessageWhoseNodePushAlreadyAlertedIsSuppressed() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        try fixture.linkToNode(fixture.messageIDs[0], nodeMessageID: "node-message-1")
        let center = RecordingSystemNotificationCenter(
            status: .authorized, delivered: [NotificationOpaqueIdentities.messageToken(for: "node-message-1")])
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 0)
        XCTAssertEqual(try fixture.deliveryRecord().state, .suppressed)
    }

    func testSummaryWhosePushesAllAlertedIsSuppressedButNotWhenOneIsMissing() async throws {
        for missing in [false, true] {
            let fixture = try MacDeliveryFixture(messageCount: 6)
            let tokens = fixture.messageIDs.dropFirst(missing ? 1 : 0).map {
                NotificationOpaqueIdentities.messageToken(for: $0.rawValue)
            }
            let center = RecordingSystemNotificationCenter(status: .authorized, delivered: Set(tokens))
            let delivery = fixture.delivery(center: center)

            await delivery.drainNowForTesting()

            let addAttemptCount = await center.addAttemptCount
            XCTAssertEqual(addAttemptCount, missing ? 1 : 0)
            XCTAssertEqual(try fixture.deliveryRecord().state, missing ? .submitted : .suppressed)
        }
    }

    func testDeniedAndNotDeterminedAuthorizationSuppressWithoutAddingOrPrompting() async throws {
        for status in [LocalNotificationAuthorization.denied, .notDetermined] {
            let fixture = try MacDeliveryFixture(messageCount: 1)
            let center = RecordingSystemNotificationCenter(status: status)
            let delivery = fixture.delivery(center: center)

            await delivery.drainNowForTesting()

            let addedNotifications = await center.addedNotifications
            let authorizationRequestCount = await center.authorizationRequestCount
            XCTAssertEqual(addedNotifications, [])
            XCTAssertEqual(authorizationRequestCount, 0)
            XCTAssertEqual(try fixture.deliveryRecord().state, .suppressed)
        }
    }

    func testTransientAddFailureRetriesThenSubmits() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let clock = TestNotificationClock(fixture.drainAt)
        let center = RecordingSystemNotificationCenter(
            status: .authorized,
            addResults: [.failure(SystemNotificationCenterFailure.transient), .success(())]
        )
        let delivery = fixture.delivery(center: center, now: { clock.now })

        await delivery.drainNowForTesting()
        XCTAssertEqual(try fixture.deliveryRecord().state, .retryWait)
        XCTAssertEqual(
            try XCTUnwrap(
                fixture.store.nextMacNewMailDeliveryWakeDate(now: fixture.drainAt)
            ).timeIntervalSince1970,
            fixture.drainAt.addingTimeInterval(5).timeIntervalSince1970,
            accuracy: 0.001
        )
        clock.now = fixture.drainAt.addingTimeInterval(5)
        await delivery.drainNowForTesting()

        let addedNotificationCount = await center.addedNotifications.count
        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addedNotificationCount, 1)
        XCTAssertEqual(addAttemptCount, 2)
        XCTAssertEqual(try fixture.deliveryRecord().state, .submitted)
        XCTAssertEqual(try fixture.deliveryRecord().attemptCount, 2)
    }

    func testPermanentAddFailureDoesNotRetry() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let center = RecordingSystemNotificationCenter(
            status: .authorized,
            addResults: [.failure(SystemNotificationCenterFailure.permanent)]
        )
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()
        await delivery.drainNowForTesting()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 1)
        XCTAssertEqual(try fixture.deliveryRecord().state, .failed)
        XCTAssertNil(try fixture.deliveryRecord().nextAttemptAt)
    }

    func testSixMessagesRenderOneSummaryWithOpaqueAccountInboxToken() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 6)
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center)

        await delivery.drainNowForTesting()

        let addedNotifications = await center.addedNotifications
        let notification = try XCTUnwrap(addedNotifications.only)
        XCTAssertEqual(notification.id, fixture.deliveryID)
        XCTAssertEqual(notification.body, "6 new messages arrived for me@example.com.")
        XCTAssertEqual(
            notification.userInfo["plainpost.openToken"],
            NotificationOpaqueIdentities.accountInboxToken(
                for: fixture.account.id.rawValue
            )
        )
        XCTAssertFalse(notification.userInfo.values.contains(fixture.account.id.rawValue))
    }

    func testStartupRecoveryTerminalizesAmbiguousSubmissionWithoutCallingSystemCenter() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let claim = try XCTUnwrap(fixture.store.claimMacNewMailDelivery(
            now: fixture.drainAt,
            leaseDuration: 30
        ))
        XCTAssertTrue(try fixture.store.beginMacNewMailSubmission(
            id: claim.id,
            leaseToken: claim.leaseToken,
            now: fixture.drainAt
        ))
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = fixture.delivery(center: center)

        await delivery.start()
        await delivery.stop()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 0)
        XCTAssertEqual(try fixture.deliveryRecord().state, .failed)
    }

    func testTwoDeliveryActorsRaceButOnlyOneAddsTheRequest() async throws {
        let fixture = try MacDeliveryFixture(messageCount: 1)
        let secondStore = try SQLiteMailStore(path: fixture.url.path)
        try secondStore.migrate()
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let first = fixture.delivery(center: center)
        let second = MacNewMailDelivery(
            store: secondStore,
            center: center,
            previewEnabled: { true },
            soundsEnabled: { true },
            dateProvider: { fixture.drainAt }
        )

        async let firstDrain: Void = first.drainNowForTesting()
        async let secondDrain: Void = second.drainNowForTesting()
        _ = await (firstDrain, secondDrain)

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 1)
        XCTAssertEqual(try fixture.deliveryRecord().state, .submitted)
    }

    func testStartedDeliveryWakesAtTheGroupingDeadlineWithoutAnotherStoreSignal() async throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-mac-delivery-wake")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(
            id: AccountID("acc-mac-delivery-wake"),
            displayName: "Wake",
            email: EmailAddress("wake@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        let message = MessageSummary(
            id: MessageID("msg-mac-delivery-wake"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Wake",
            preview: "Wake at the batch deadline",
            smartCategory: .personal
        )
        let readyAt = Date()
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            notificationDisposition: .candidate(
                providerArrivalAt: readyAt.addingTimeInterval(-1)
            )
        )
        try store.resolveMacNewMailEvents(
            accountID: account.id,
            messageIDs: [message.id],
            suppressedIDs: [],
            now: readyAt
        )
        let center = RecordingSystemNotificationCenter(status: .authorized)
        let delivery = MacNewMailDelivery(
            store: store,
            center: center,
            previewEnabled: { true },
            soundsEnabled: { true }
        )

        await delivery.start()
        let deadline = ContinuousClock.now.advanced(by: .seconds(4))
        while await center.addAttemptCount == 0, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(10))
        }
        await delivery.stop()

        let addAttemptCount = await center.addAttemptCount
        XCTAssertEqual(addAttemptCount, 1)
    }
}

private final class MacDeliveryFixture: @unchecked Sendable {
    let url: URL
    let store: SQLiteMailStore
    let account: Account
    let messageIDs: [MessageID]
    let drainAt: Date
    let deliveryID: String

    init(messageCount: Int) throws {
        url = SQLiteTestFiles.databaseURL("plainpost-mac-delivery")
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        account = Account(
            id: AccountID("acc-mac-delivery"),
            displayName: "Delivery",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        let readyAt = Date()
        messageIDs = (0..<messageCount).map { MessageID("msg-mac-delivery-\($0)") }
        for (index, messageID) in messageIDs.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: messageID,
                    threadID: nil,
                    from: EmailAddress("sender@example.com"),
                    fromDisplayName: "Example Sender",
                    subject: "Subject \(index)",
                    preview: "Preview \(index)",
                    body: "Body \(index)",
                    smartCategory: .personal
                ),
                metadata: IncomingMessageSearchMetadata(
                    to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
                ),
                accountID: account.id,
                mailboxPath: "INBOX",
                uidValidity: 1,
                uid: index + 1,
                notificationDisposition: .candidate(
                    providerArrivalAt: readyAt.addingTimeInterval(-10 + Double(index) / 1_000)
                )
            )
        }
        try store.resolveMacNewMailEvents(
            accountID: account.id,
            messageIDs: messageIDs,
            suppressedIDs: [],
            now: readyAt
        )
        drainAt = readyAt.addingTimeInterval(2)
        _ = try store.formMacNewMailDeliveries(now: drainAt)
        deliveryID = try XCTUnwrap(store.macNewMailDeliveries(accountID: account.id).first?.id)
    }

    deinit {
        FileManager.default.removeSQLiteDatabase(at: url)
        try? FileManager.default.removeItem(at: store.auditLogURL)
    }

    func delivery(
        center: RecordingSystemNotificationCenter,
        now: @escaping @Sendable () -> Date? = { nil },
        pushedAccounts: Set<AccountID> = [],
        previewEnabled: Bool = true,
        senderAvatar: @escaping @Sendable (NotificationSender) -> NotificationSender = { $0 }
    ) -> MacNewMailDelivery {
        MacNewMailDelivery(
            store: store,
            center: center,
            previewEnabled: { previewEnabled },
            soundsEnabled: { true },
            dateProvider: { now() ?? self.drainAt },
            pushedAccounts: { pushedAccounts },
            senderAvatar: senderAvatar
        )
    }

    func linkToNode(_ messageID: MessageID, nodeMessageID: String) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state)
                    VALUES (?, ?, ?, 'complete')
                    """,
                arguments: [account.id.rawValue, nodeMessageID, messageID.rawValue]
            )
        }
    }

    func deliveryRecord() throws -> MacNewMailDeliveryRecord {
        try XCTUnwrap(store.macNewMailDeliveries(accountID: account.id).first)
    }
}

private actor RecordingSystemNotificationCenter: SystemNotificationCenterAdapting {
    private(set) var authorizationRequestCount = 0
    private(set) var authorizationStatusCheckCount = 0
    private(set) var addAttemptCount = 0
    private(set) var addedNotifications: [PlainpostNotification] = []
    private var status: LocalNotificationAuthorization
    private var addResults: [Result<Void, Error>]
    private let delivered: Set<String>

    init(
        status: LocalNotificationAuthorization,
        addResults: [Result<Void, Error>] = [],
        delivered: Set<String> = []
    ) {
        self.status = status
        self.addResults = addResults
        self.delivered = delivered
    }

    func deliveredMessageTokens() async -> Set<String> { delivered }

    func authorizationStatus() async -> LocalNotificationAuthorization {
        authorizationStatusCheckCount += 1
        return status
    }

    func requestAuthorization() async throws -> LocalNotificationAuthorization {
        authorizationRequestCount += 1
        return status
    }

    func add(_ notification: PlainpostNotification) async throws {
        addAttemptCount += 1
        if !addResults.isEmpty {
            let result = addResults.removeFirst()
            try result.get()
        }
        addedNotifications.append(notification)
    }
}

private final class TestNotificationClock: @unchecked Sendable {
    private let lock = NSLock()
    private var value: Date

    init(_ value: Date) { self.value = value }

    var now: Date {
        get { lock.withLock { value } }
        set { lock.withLock { value = newValue } }
    }
}

private extension Array {
    var only: Element? { count == 1 ? self[0] : nil }
}
