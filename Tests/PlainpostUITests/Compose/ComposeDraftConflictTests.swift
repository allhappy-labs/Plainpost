import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Draft revision conflicts in compose (#37), shared by the Mac and the iPhone: the presenter's copy and choices,
/// and the composer's keep mine / keep both.
@MainActor
final class ComposeDraftConflictTests: XCTestCase {
    func testTheConflictSaysWhatHappenedAndOffersTheChoices() {
        let changed = ComposeDraftConflict(DraftRevisionConflict(location: .server, current: 7))
        XCTAssertEqual(changed.title, "This draft changed on another device.")
        XCTAssertFalse(changed.draftIsGone)
        XCTAssertEqual(changed.choices(canKeepMine: true), [.keepMine, .keepBoth])
        XCTAssertEqual(changed.choices(canKeepMine: false), [.keepBoth], "keep mine needs a handler that can do it")

        let gone = ComposeDraftConflict(DraftRevisionConflict(location: .server, current: 0))
        XCTAssertTrue(gone.draftIsGone)
        XCTAssertEqual(gone.title, "This draft is no longer in your Drafts folder.")
        XCTAssertTrue(gone.message.hasPrefix("It may have been sent or deleted elsewhere."))

        let node = ComposeDraftConflict(DraftRevisionConflict(location: .node, current: 6))
        XCTAssertEqual(node.title, "This draft changed on another device.")
        XCTAssertEqual(ComposeDraftConflict(DraftRevisionConflict(location: .node, current: 0)).title,
                       "This draft is no longer saved on your server.")

        let local = ComposeDraftConflict(DraftRevisionConflict(location: .local, current: 3))
        XCTAssertEqual(local.title, "This draft changed in another window.")
        XCTAssertEqual(local.choices(canKeepMine: true), [.keepBoth], "a local conflict has nothing to keep mine over")
        XCTAssertEqual(ComposeDraftConflict.title(of: .keepMine), "Keep My Version")
        XCTAssertEqual(ComposeDraftConflict.title(of: .keepBoth), "Keep Both")
    }

    func testASaveRefusedByItsRevisionShowsTheConflictAndKeepMineSavesOverIt() async throws {
        let session = ConflictingDraftSession()
        let composer = ComposerViewModel(composer: session, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        let draftID = try XCTUnwrap(composer.lastDraftID)
        XCTAssertNil(composer.draftConflict)

        session.conflictOnNextSave = DraftRevisionConflict(location: .server, current: 7)
        composer.bodyMarkdown = "Second"
        do {
            try await composer.saveDraft()
            XCTFail("the conflicting save succeeded")
        } catch let conflict as DraftRevisionConflict {
            XCTAssertEqual(conflict.current, 7)
        }
        XCTAssertEqual(composer.draftConflict?.conflict, DraftRevisionConflict(location: .server, current: 7))
        XCTAssertTrue(composer.lastSaveFailed)
        XCTAssertTrue(composer.canKeepMyDraftVersion)
        XCTAssertEqual(composer.statusMessage, "This draft changed on another device.")

        await composer.resolveDraftConflict(.keepMine)
        XCTAssertEqual(session.keptMine.map { $0.draftID }, [draftID])
        XCTAssertEqual(session.keptMine.map { $0.current }, [7])
        XCTAssertEqual(session.keptMine.last?.input.bodyMarkdown, "Second")
        XCTAssertNil(composer.draftConflict)
        XCTAssertFalse(composer.lastSaveFailed)
        XCTAssertFalse(composer.hasUnsavedChanges)
        XCTAssertEqual(composer.lastDraftID, draftID, "keep mine stays on the same draft")
    }

    func testKeepMineThatConflictsAgainShowsTheNewerRevision() async throws {
        let session = ConflictingDraftSession()
        let composer = ComposerViewModel(composer: session, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        session.conflictOnNextSave = DraftRevisionConflict(location: .node, current: 6)
        composer.bodyMarkdown = "Second"
        try? await composer.saveDraft()
        session.conflictOnKeepMine = DraftRevisionConflict(location: .node, current: 8)

        await composer.resolveDraftConflict(.keepMine)
        XCTAssertEqual(composer.draftConflict?.conflict.current, 8, "another device saved again in between")
    }

    func testKeepBothSavesThisVersionAsANewDraft() async throws {
        let session = ConflictingDraftSession()
        let composer = ComposerViewModel(composer: session, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        let first = try XCTUnwrap(composer.lastDraftID)
        session.conflictOnNextSave = DraftRevisionConflict(location: .server, current: 0)
        composer.bodyMarkdown = "Second"
        try? await composer.saveDraft()
        XCTAssertEqual(composer.draftConflict?.draftIsGone, true)

        await composer.resolveDraftConflict(.keepBoth)
        XCTAssertNil(composer.draftConflict)
        let second = try XCTUnwrap(composer.lastDraftID)
        XCTAssertNotEqual(second, first, "keep both is a separate draft")
        XCTAssertEqual(session.saved.last?.bodyMarkdown, "Second")
        XCTAssertTrue(session.keptMine.isEmpty)
    }

    func testAHandlerThatCantKeepMineOffersKeepBothOnly() async throws {
        let session = PlainDraftSession()
        let composer = ComposerViewModel(composer: session, to: "ada@example.com", subject: "Plans")
        composer.bodyMarkdown = "First"
        try await composer.saveDraft()
        session.conflictOnNextSave = DraftRevisionConflict(location: .server, current: 4)
        composer.bodyMarkdown = "Second"
        try? await composer.saveDraft()
        XCTAssertNotNil(composer.draftConflict)
        XCTAssertFalse(composer.canKeepMyDraftVersion)
        await composer.resolveDraftConflict(.keepMine)
        XCTAssertNotNil(composer.draftConflict, "keep mine does nothing without a handler for it")
    }
}

private func testDraft(id: DraftID, input: ComposerDraftInput) -> Draft {
    Draft(
        id: id, accountID: AccountID("acc_personal"), from: EmailAddress("me@example.com"),
        to: [], cc: [], bcc: [], subject: input.subject, bodyPlain: input.bodyPlain,
        createdBy: "test", aiGenerated: false, sourceThreadID: nil
    )
}

private class PlainDraftSession: ComposerDraftSessionHandling, @unchecked Sendable {
    private(set) var saved: [ComposerDraftInput] = []
    var conflictOnNextSave: DraftRevisionConflict?
    let identity = ComposerDraftIdentity()

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        if let conflict = conflictOnNextSave {
            conflictOnNextSave = nil
            throw conflict
        }
        saved.append(input)
        return testDraft(id: identity.current(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") }), input: input)
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID _: String) throws { identity.reset() }
}

private final class ConflictingDraftSession: PlainDraftSession, ComposerDraftConflictResolving {
    private(set) var keptMine: [(input: ComposerDraftInput, draftID: String, current: Int64)] = []
    var conflictOnKeepMine: DraftRevisionConflict?

    func keepMyVersion(input: ComposerDraftInput, draftID: String, over current: Int64) async throws -> Draft {
        if let conflict = conflictOnKeepMine {
            conflictOnKeepMine = nil
            throw conflict
        }
        keptMine.append((input, draftID, current))
        return testDraft(id: DraftID(draftID), input: input)
    }
}
