import XCTest
@testable import PlainpostCore
@testable import PlainpostLocalServer

/// The open itself (marking read) is the mail core's write (`MailboxAction`, the mail-intent router):
/// the service only hands the message to the open it was given, and its error back.
final class MessageOpeningServiceTests: XCTestCase {
    func testOpenIsTheGivenOpen() async throws {
        let opened = OpenedIDs()
        let service = MessageOpeningService(open: { id in
            await opened.append(id)
            return MessageSummary(
                id: id, threadID: ThreadID("thr-1"), from: EmailAddress("alice@example.com"),
                subject: "Hello", preview: "", smartCategory: .personal, isSeen: true
            )
        })

        let message = try await service.open(MessageID("msg-1"))

        XCTAssertEqual(message.id, MessageID("msg-1"))
        XCTAssertTrue(message.isSeen)
        let ids = await opened.ids
        XCTAssertEqual(ids, [MessageID("msg-1")])
    }

    func testAFailedOpenThrows() async {
        struct Refused: Error {}
        let service = MessageOpeningService(open: { _ in throw Refused() })
        do {
            _ = try await service.open(MessageID("msg-1"))
            XCTFail("Expected the open's error.")
        } catch {
            XCTAssertTrue(error is Refused)
        }
    }
}

private actor OpenedIDs {
    private(set) var ids: [MessageID] = []
    func append(_ id: MessageID) { ids.append(id) }
}
