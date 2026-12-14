import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

/// The batch service marks the matching messages seen locally; the IMAP archive half moved to the core.
final class SmartInboxBatchServiceTests: XCTestCase {
    private let newsletter = MessageSummary(
        id: MessageID("msg_newsletter_1"),
        threadID: nil,
        from: EmailAddress("newsletter@example.com"),
        subject: "Weekly Product Updates",
        preview: "This week in product news.",
        smartCategory: .newsletter
    )

    func testArchiveReadMarksMatchingNewsletterSeenLocally() async throws {
        let store = InMemoryMailStore(
            accounts: [PlainpostFixtures.personalAccount],
            mailboxes: [PlainpostFixtures.inboxMailbox],
            messages: [newsletter]
        )
        let service = SmartInboxBatchService(store: store)

        let result = try await service.run(
            SmartInboxBatchRequest(
                category: .newsletter,
                action: .archiveRead,
                messageUIDs: [newsletter.id: 1],
                archiveMailbox: "Archive"
            ),
            actor: PlainpostFixtures.codexActor
        )

        XCTAssertEqual(result.category, .newsletter)
        XCTAssertEqual(result.action, .archiveRead)
        XCTAssertEqual(result.affectedMessageIDs, [newsletter.id])
        XCTAssertEqual(result.affectedCount, 1)
        XCTAssertEqual(result.archiveMailbox, "Archive")
        XCTAssertEqual(store.messages.first?.isSeen, true)
    }

    func testArchiveReadRejectsRestrictedActor() async throws {
        let store = InMemoryMailStore(messages: [newsletter])
        let service = SmartInboxBatchService(store: store)
        let restrictedActor = Actor(
            id: "restricted",
            kind: .cli,
            displayName: "Restricted",
            permissions: .agentRequested(
                readBody: true,
                createDrafts: true,
                requestSend: true,
                markSeen: false
            )
        )

        do {
            _ = try await service.run(
                SmartInboxBatchRequest(
                    category: .newsletter,
                    action: .archiveRead,
                    messageUIDs: [newsletter.id: 1],
                    archiveMailbox: "Archive"
                ),
                actor: restrictedActor
            )
            XCTFail("Expected permission denial")
        } catch {
            XCTAssertEqual(error as? PlainpostError, .permissionDenied("Actor is not allowed to change seen state."))
        }

        XCTAssertEqual(store.messages.first?.isSeen, false)
    }
}
