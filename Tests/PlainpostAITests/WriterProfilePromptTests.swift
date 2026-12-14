import XCTest
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

/// The writer profile reaches every draft prompt: compose rewrites, reply drafts and the
/// onboarding demo.
final class WriterProfilePromptTests: XCTestCase {
    private let profile = WriterProfile(name: "Sam Lee", jobTitle: "CEO", company: "Acme", companyDescription: "", updatedAt: Date(timeIntervalSince1970: 0))
    private let line = "You are writing as Sam Lee, CEO at Acme."

    func testComposePromptCarriesTheProfileLineBeforeTheTask() throws {
        let prompt = ComposeAIPrompts.prompt(for: .shorten, text: "Hello there", profile: profile)
        XCTAssertTrue(prompt.hasPrefix(ComposeAIPrompts.rules + "\n\n" + line + "\n\nTask: "), prompt)
        XCTAssertEqual(
            ComposeAIPrompts.prompt(for: .shorten, text: "Hello there", profile: WriterProfile(updatedAt: .now)),
            ComposeAIPrompts.prompt(for: .shorten, text: "Hello there"),
            "an empty profile adds nothing"
        )
    }

    func testRewriterSendsTheProfile() async throws {
        let provider = RecordingProvider(reply: "Hi.")
        _ = try await ComposeAIRewriter(provider: provider, profile: profile)
            .rewriteText("Hello there", action: .shorten, actor: PlainpostFixtures.guiUser)
        let prompts = await provider.prompts
        XCTAssertEqual(prompts, [ComposeAIPrompts.prompt(for: .shorten, text: "Hello there", profile: profile)])
    }

    func testOneLineSummaryAsksForOneSentenceAndReturnsTheModelText() async throws {
        let provider = RecordingProvider(reply: "  Alice asks about the invoice.\n")
        let service = LocalAIService(provider: provider, store: InMemoryMailStore.seededForStage0())
        let summary = try await service.summarizeThread(
            SummarizeThreadInput(threadID: ThreadID("thr_alice_1"), style: .oneLine), actor: PlainpostFixtures.guiUser
        )
        XCTAssertEqual(summary.summary, "  Alice asks about the invoice.\n", "as the model wrote it")
        let prompts = await provider.prompts
        XCTAssertTrue(try XCTUnwrap(prompts.first).contains("one sentence of at most 25 words"), prompts.first ?? "")
    }

    /// The summary reads in the reader's translation language, not the mail's.
    func testSummaryIsWrittenInTheTranslationLanguage() async throws {
        let provider = RecordingProvider(reply: "Alice asks about the invoice.")
        let service = LocalAIService(provider: provider, store: InMemoryMailStore.seededForStage0())
        _ = try await service.summarizeThread(
            SummarizeThreadInput(threadID: ThreadID("thr_alice_1"), style: .oneLine, languageName: "Ukrainian"),
            actor: PlainpostFixtures.guiUser
        )
        _ = try await service.summarizeThread(
            SummarizeThreadInput(threadID: ThreadID("thr_alice_1"), style: .oneLine), actor: PlainpostFixtures.guiUser
        )
        let prompts = await provider.prompts
        XCTAssertTrue(prompts[0].contains("Write the summary in Ukrainian"), prompts[0])
        XCTAssertFalse(prompts[1].contains("Write the summary in"), prompts[1])
    }

    func testDraftReplyPromptCarriesTheProfile() async throws {
        let provider = RecordingProvider(reply: "Sure.")
        let service = LocalAIService(provider: provider, store: InMemoryMailStore.seededForStage0(), profile: profile)
        _ = try await service.draftReply(
            DraftReplyInput(threadID: ThreadID("thr_alice_1"), tone: .neutral, instructions: "", replyAll: false),
            actor: PlainpostFixtures.codexActor
        )
        let prompts = await provider.prompts
        XCTAssertTrue(try XCTUnwrap(prompts.first).contains(line), prompts.first ?? "")
    }

    func testDemoAnswersTheSampleWithTheProfileAndReturnsTheModelText() async throws {
        let provider = RecordingProvider(reply: "  Friday works. — Sam Lee\n")
        let text = try await WriteWithAIDemo.draft(provider: provider, profile: profile)
        XCTAssertEqual(text, "  Friday works. — Sam Lee\n", "the model's text, as it answered")
        let prompts = await provider.prompts
        let prompt = try XCTUnwrap(prompts.first)
        XCTAssertTrue(prompt.hasPrefix("draft_reply\n"), prompt)
        XCTAssertTrue(prompt.contains(line), prompt)
        XCTAssertTrue(prompt.contains("Write an editable friendly email reply"), "the default tone")
        let thread = WriteWithAIDemo.thread(profile: profile, now: .now)
        // The whole thread goes as context; the client's latest message is the one answered.
        for message in thread.messages { XCTAssertTrue(prompt.contains(message.body), message.body) }
        XCTAssertTrue(prompt.contains("Message 3 of 3 (REPLY TO THIS MESSAGE)\nFrom: Dana Reyes <dana.reyes@example.com>"), prompt)
        XCTAssertTrue(prompt.contains("From: Sam Lee <you@example.com>"), "the user's own message, in their name")
    }

    func testDemoDraftsInTheChosenTone() async throws {
        for (tone, word) in [(DraftTone.formal, "formal"), (.concise, "concise")] {
            let provider = RecordingProvider(reply: "Sure.")
            _ = try await WriteWithAIDemo.draft(provider: provider, profile: profile, tone: tone)
            let prompts = await provider.prompts
            let prompt = try XCTUnwrap(prompts.first)
            XCTAssertTrue(prompt.contains("Write an editable \(word) email reply"), prompt)
        }
    }
}

private actor RecordingProvider: AIProvider {
    nonisolated let id = "recording"
    nonisolated let displayName = "Recording"
    nonisolated let capabilities = AICapabilities(
        supportsChat: true, supportsEmbeddings: false, supportsJSONMode: false,
        supportsStreaming: false, maxContextTokens: 4_096, runsLocally: true
    )
    private let reply: String
    private(set) var prompts: [String] = []

    init(reply: String) { self.reply = reply }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        prompts.append(request.prompt)
        return AIGenerationResponse(text: reply, modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }
}
