import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
@testable import PlainpostApp

/// A composer window shows at once: making its scene reads nothing from the store; the reply's
/// message is read in the scene's `.task` (`prepare()`), once.
@MainActor
final class ComposerScenePreparationTests: XCTestCase {
    private final class Source: ComposerSceneSource {
        private(set) var reads: [String] = []
        /// The first context read waits (cancellably), as a slow store read would.
        var holdsFirstRead = false

        func makeComposerViewModel(sourceMessageID: String?) -> ComposerViewModel {
            reads.append("composer")
            return ComposerViewModel(composer: UnavailableComposerDraftHandler())
        }

        func makeComposeAIServices() -> ComposeAIServices {
            ComposeAIServices(status: { .hidden }, rewrite: { text, _ in text },
                              translationLanguages: { [] })
        }

        func composerSceneContext(for request: PlainpostComposerWindowRequest) async -> ComposerSceneContext {
            let id = ComposerSceneContext.sourceMessageID(of: request) ?? "-"
            reads.append("context \(id)")
            if holdsFirstRead {
                holdsFirstRead = false
                try? await Task.sleep(for: .seconds(30))
            }
            await Task.yield()
            switch request {
            case .replyAll: return .replyAll(nil)
            case .forward: return .forward(nil, files: [])
            case .sendAgain: return .sendAgain(nil, files: [])
            default:
                return .reply(ComposerReplyContext(
                    sourceThreadID: nil, sourceMessageID: MessageID(id), rfcMessageID: nil, references: [],
                    recipient: "maria@northwind.example", subject: "Planning", senderName: "Maria",
                    dateLabel: "Today", quotedBody: "Hello"
                ))
            }
        }

        func forwardAttachments(from sources: [MailAttachment]) async -> (attachments: [DraftAttachment], unavailable: [String]) {
            ([], [])
        }

        func loadCorrespondentHistory() async -> CorrespondentHistory { .empty }
    }

    func testMakingTheSceneReadsNothingFromTheStore() {
        for request in [PlainpostComposerWindowRequest.reply(sourceMessageID: "m1"), .replyAll(sourceMessageID: "m1"),
                        .forward(sourceMessageID: "m1"), .sendAgain(sourceMessageID: "m1"), .newMessage] {
            let source = Source()
            let prepared = PlainpostComposerScenePreparation(source: source, request: request)
            XCTAssertEqual(source.reads, ["composer"], "\(request)")
            XCTAssertFalse(prepared.isPrepared)
            if request != .newMessage {
                XCTAssertTrue(prepared.composer.isPreparingContext, "Send waits for the message")
                prepared.composer.to = "a@x.test"
                prepared.composer.subject = "S"
                prepared.composer.bodyMarkdown = "B"
                XCTAssertFalse(prepared.composer.canSend)
            }
        }
    }

    func testPrepareReadsTheReplyOnceAndMarksTheBaseline() async {
        let source = Source()
        let prepared = PlainpostComposerScenePreparation(source: source, request: .reply(sourceMessageID: "m1"))
        await prepared.prepare()
        await prepared.prepare()
        XCTAssertEqual(source.reads, ["composer", "context m1"])
        XCTAssertTrue(prepared.isPrepared)
        XCTAssertEqual(prepared.composer.subject, "Re: Planning")
        XCTAssertFalse(prepared.composer.hasEditsSinceOpen, "an untouched reply never becomes a draft")
        XCTAssertFalse(prepared.composer.isPreparingContext)
    }

    func testDraftWithAIStartsOnceAfterPreparing() async {
        let prepared = PlainpostComposerScenePreparation(source: Source(), request: .replyDraftingWithAI(sourceMessageID: "m1"))
        XCTAssertFalse(prepared.takeAIDraftOnOpen())
        await prepared.prepare()
        XCTAssertTrue(prepared.takeAIDraftOnOpen())
        XCTAssertFalse(prepared.takeAIDraftOnOpen())
    }

    /// The scene's task cancelled mid-read (the window's view rebuilt) leaves Send waiting
    /// only until the restarted task reads again; it never stays disabled.
    func testACancelledPrepareIsRetried() async {
        let source = Source()
        source.holdsFirstRead = true
        let prepared = PlainpostComposerScenePreparation(source: source, request: .reply(sourceMessageID: "m1"))
        let first = Task { await prepared.prepare() }
        for _ in 0..<20 { await Task.yield() }
        first.cancel()
        await first.value
        XCTAssertFalse(prepared.isPrepared)
        XCTAssertTrue(prepared.composer.isPreparingContext)

        await prepared.prepare()
        XCTAssertTrue(prepared.isPrepared)
        XCTAssertFalse(prepared.composer.isPreparingContext, "Send is released")
        XCTAssertEqual(prepared.composer.subject, "Re: Planning")
    }
}
