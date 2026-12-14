import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// A synchronous draft handler's writes run off the main actor (R4 M3): the Mac's go to the service's
/// core over XPC (up to 30 s while the core holds its write lock), the iPhone's wait on its in-process
/// core. Autosave, Save, Send's save and Delete all keep the window responsive.
@MainActor
final class ComposerOffMainWriteTests: XCTestCase {
    func testSavesAndDeletesRunOffTheMainThread() async throws {
        let handler = ThreadRecordingDraftSession()
        let composer = ComposerViewModel(composer: handler, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "Hello"
        try await composer.saveDraft()
        composer.bodyMarkdown = "Hello again"
        await composer.autosaveNow()
        try await composer.discardDraft()

        let calls = handler.calls
        XCTAssertEqual(calls.map(\.kind), ["save", "save", "discard"])
        XCTAssertFalse(calls.contains { $0.onMainThread }, "a draft write ran on the main thread")
    }

    /// A handler that doesn't say it may (one whose closures belong to the main actor) keeps
    /// writing where the composer is.
    func testAHandlerThatDoesNotOptInWritesOnTheMainActor() async throws {
        let handler = MainActorDraftSession()
        let composer = ComposerViewModel(composer: handler, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "Hello"
        try await composer.saveDraft()
        try await composer.discardDraft()
        XCTAssertEqual(handler.onMainThread, [true, true])
    }

    func testTheMainActorStaysFreeWhileAWriteIsSlow() async throws {
        let handler = ThreadRecordingDraftSession(saveDelay: 0.3)
        let composer = ComposerViewModel(composer: handler, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "Hello"
        let save = Task { try await composer.saveDraft() }
        // The main actor runs this while the save is still writing.
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertTrue(composer.isWorking, "the save is still under way, and the main actor isn't blocked by it")
        try await save.value
        XCTAssertFalse(composer.isWorking)
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.savedStatus)
    }
}

private final class ThreadRecordingDraftSession: ComposerDraftSessionHandling, @unchecked Sendable {
    struct Call { let kind: String; let onMainThread: Bool }
    private let lock = NSLock()
    private var recorded: [Call] = []
    private let identity = ComposerDraftIdentity()
    private let saveDelay: TimeInterval

    init(saveDelay: TimeInterval = 0) { self.saveDelay = saveDelay }
    var writesOffMainActor: Bool { true }
    var calls: [Call] { lock.withLock { recorded } }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        lock.withLock { recorded.append(Call(kind: "save", onMainThread: Thread.isMainThread)) }
        if saveDelay > 0 { Thread.sleep(forTimeInterval: saveDelay) }
        return Draft(
            id: identity.current(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") }),
            accountID: AccountID("acc_personal"), from: EmailAddress("me@example.com"),
            to: [], cc: [], bcc: [], subject: input.subject, bodyPlain: input.bodyPlain,
            createdBy: "test", aiGenerated: false, sourceThreadID: nil
        )
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID: String) throws {
        lock.withLock { recorded.append(Call(kind: "discard", onMainThread: Thread.isMainThread)) }
        identity.reset()
    }
}

private final class MainActorDraftSession: ComposerDraftSessionHandling, @unchecked Sendable {
    private(set) var onMainThread: [Bool] = []
    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        onMainThread.append(Thread.isMainThread)
        return Draft(
            id: DraftID("drf_main"), accountID: AccountID("acc_personal"), from: EmailAddress("me@example.com"),
            to: [], cc: [], bcc: [], subject: input.subject, bodyPlain: input.bodyPlain,
            createdBy: "test", aiGenerated: false, sourceThreadID: nil
        )
    }
    func beginNewDraftSession() {}
    func restoreDraftSession(draftID: String, revision: Int64?) {}
    func discardDraft(draftID: String) throws { onMainThread.append(Thread.isMainThread) }
}
