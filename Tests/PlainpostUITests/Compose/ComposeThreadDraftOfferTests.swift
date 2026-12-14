import PlainpostCore
@testable import PlainpostUI
import XCTest

/// A conversation's draft is offered in its reply (Continue Draft), on both apps, never shown as a message: the
/// reply saved in Drafts here (after a relaunch too), and a draft another device or app left on the server, whose
/// copy the continuing reply takes over.
@MainActor
final class ComposeThreadDraftOfferTests: XCTestCase {
    private final class Reader { var thread: ThreadDetailModel? }

    private static let serverCopy = ServerDraftCopy(mailboxPath: "[Gmail]/Drafts", uid: 42)

    private func thread(drafts: [ThreadDraftModel] = []) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Tacit", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: [
                ThreadMessageModel(
                    id: "m1", sender: "laski@northwind.example", senderDisplayName: "Frau Laski", dateLabel: "Nov 17",
                    body: .plainText("Guten Morgen"), sourceThreadID: ThreadID("t1"), rfcMessageID: "<m1@x>",
                    to: ["me@x.test"]
                ),
                ThreadMessageModel(
                    id: "m2", sender: "info@northwind.example", dateLabel: "Nov 17", body: .plainText("Later"),
                    sourceThreadID: ThreadID("t1"), rfcMessageID: "<m2@x>", to: ["me@x.test"]
                ),
            ],
            drafts: drafts
        )
    }

    private func serverDraft(localDraftID: String? = nil) -> ThreadDraftModel {
        ThreadDraftModel(
            id: "d1", accountID: AccountID("acc_direct"), to: ["laski@northwind.example"], cc: ["info@northwind.example"],
            subject: "Re: Tacit",
            bodyText: "Guten Tag Frau Laski\n\nFreundliche Grüsse\nOleh",
            inReplyTo: "<m1@x>", serverCopy: Self.serverCopy, localDraftID: localDraftID
        )
    }

    /// The coordinator over a draft store that outlives it (`session`), finding saved replies as the session does.
    private func make(
        policy: ComposerPresentationPolicy, store: FanOutDraftSession, reader: Reader
    ) -> (ComposeCoordinator, ComposerViewModel) {
        let composer = ComposerViewModel(composer: store)
        composer.enableAutosave(delay: .seconds(60))
        let coordinator = ComposeCoordinator(composer: composer, undoSend: .preview(state: .sent), policy: policy,
                                             thread: { reader.thread })
        coordinator.savedReplyDraft = { conversation in
            store.storedIDs.compactMap(store.stored).first {
                $0.sourceThreadID.map { conversation.contains($0.rawValue) } ?? false
            }
            .flatMap { try? JSONDecoder().decode(Draft.self, from: JSONEncoder().encode($0)) }
            .map { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: MessageID("m1")) }
        }
        return (coordinator, composer)
    }

    /// The crash the report came from: a reply was written and left (saved in Drafts), and the app went. After the
    /// relaunch (a new coordinator, nothing in memory) the conversation still offers it, keeps the Auto Draft card
    /// off, and Continue Draft reopens that same draft, on both apps.
    func testASavedReplyIsOfferedAfterARelaunchOnBothApps() async throws {
        for policy in [ComposerPresentationPolicy.inlineReplies, .embedded] {
            let store = FanOutDraftSession()
            let reader = Reader()
            reader.thread = thread()
            let (before, composer) = make(policy: policy, store: store, reader: reader)
            _ = await before.request(.reply(messageID: "m1"))
            composer.bodyMarkdown = "Guten Tag Frau Laski"
            let didSave = await composer.saveBeforeClosing()
            XCTAssertTrue(didSave)
            let draftID = try XCTUnwrap(composer.lastDraftID)

            let (after, reopened) = make(policy: policy, store: store, reader: reader)
            let shown = try XCTUnwrap(reader.thread)
            XCTAssertNil(after.draftOffer(in: shown), "nothing is read before the shell asks")
            after.refreshDraftOffer(in: shown)
            guard case let .saved(snapshot) = after.draftOffer(in: shown) else {
                return XCTFail("\(policy): no saved reply offered: \(String(describing: after.draftOffer(in: shown)))")
            }
            XCTAssertEqual(snapshot.draftID, draftID)
            XCTAssertEqual(after.draftOffer(in: shown)?.title, "Your reply is waiting")
            XCTAssertEqual(after.draftOffer(in: shown)?.preview, "Guten Tag Frau Laski")
            XCTAssertTrue(after.autoDraftPlacement(in: shown).hasParkedDraft)
            XCTAssertFalse(after.autoDraftPlacement(in: shown).showsCard(draftMessageID: "m2"))

            let offer = try XCTUnwrap(after.draftOffer(in: shown))
            let presentation = await after.continueDraft(offer, in: shown)
            XCTAssertEqual(presentation, .embedded, "\(policy)")
            XCTAssertEqual(reopened.lastDraftID, draftID, "\(policy)")
            XCTAssertTrue(reopened.bodyMarkdown.hasPrefix("Guten Tag Frau Laski"), reopened.bodyMarkdown)
            if policy == .embedded {
                XCTAssertEqual(after.embeddedStyle, .card)
                XCTAssertEqual(after.cardReply?.messageID, "m1")
            } else {
                XCTAssertEqual(after.inlineAnchorMessageID, "m1")
            }
            XCTAssertEqual(store.storedIDs, [draftID], "\(policy): one draft, never a second")
        }
    }

    /// Another device's or app's draft on the server is offered; Continue Draft opens it as the reply to the message
    /// it answers (its recipients, subject and text, unsaved so it saves at once), and its first save takes the
    /// server copy over, so the copy is replaced rather than left beside it. The next save has nothing to take.
    func testAServerDraftIsContinuedAndItsCopyTakenOver() async throws {
        for policy in [ComposerPresentationPolicy.inlineReplies, .embedded] {
            let store = FanOutDraftSession()
            let reader = Reader()
            reader.thread = thread(drafts: [serverDraft()])
            let (coordinator, composer) = make(policy: policy, store: store, reader: reader)
            let shown = try XCTUnwrap(reader.thread)
            coordinator.refreshDraftOffer(in: shown)
            guard case let .server(draft) = coordinator.draftOffer(in: shown) else {
                return XCTFail("\(policy): no server draft offered")
            }
            XCTAssertEqual(draft.id, "d1")
            XCTAssertEqual(coordinator.draftOffer(in: shown)?.preview, "Guten Tag Frau Laski")
            XCTAssertFalse(coordinator.autoDraftPlacement(in: shown).showsCard(draftMessageID: "m2"))

            let presentation = await coordinator.continueDraft(.server(draft), in: shown)
            XCTAssertEqual(presentation, .embedded)
            XCTAssertEqual(composer.to, "laski@northwind.example")
            XCTAssertEqual(composer.cc, "info@northwind.example")
            XCTAssertEqual(composer.subject, "Re: Tacit")
            XCTAssertTrue(composer.bodyMarkdown.hasPrefix("Guten Tag Frau Laski"), composer.bodyMarkdown)
            XCTAssertEqual(composer.replyContext?.sourceMessageID, MessageID("m1"), "it answers what it replied to")
            XCTAssertEqual(composer.replyContext?.repliesToAll, true)
            XCTAssertEqual(composer.replacesServerDraft, Self.serverCopy)
            XCTAssertTrue(composer.hasEditsSinceOpen, "it saves without an edit")
            if policy == .embedded { XCTAssertEqual(coordinator.embeddedStyle, .card) }
            else { XCTAssertEqual(coordinator.inlineAnchorMessageID, "m1") }

            let didSave = await composer.saveBeforeClosing()
            XCTAssertTrue(didSave)
            let saved = try XCTUnwrap(store.storedIDs.first.flatMap(store.stored))
            XCTAssertEqual(saved.serverDraftUID, 42)
            XCTAssertEqual(saved.serverDraftMailboxID, "[Gmail]/Drafts")
            XCTAssertEqual(saved.inReplyTo, "<m1@x>")
            XCTAssertEqual(saved.sourceThreadID, ThreadID("t1"))
            XCTAssertNil(composer.replacesServerDraft)
            composer.bodyMarkdown += " Again."
            let didSaveAgain = await composer.saveBeforeClosing()
            XCTAssertTrue(didSaveAgain)
            XCTAssertNil(store.storedIDs.first.flatMap(store.stored)?.serverDraftUID, "taken over once")
            XCTAssertEqual(store.storedIDs.count, 1)
        }
    }

    /// Reply on a conversation whose only draft is on the server goes on with that draft: one draft per conversation.
    func testReplyContinuesTheServerDraft() async throws {
        let store = FanOutDraftSession()
        let reader = Reader()
        reader.thread = thread(drafts: [serverDraft()])
        let (coordinator, composer) = make(policy: .embedded, store: store, reader: reader)
        _ = await coordinator.requestCard(.reply, messageID: "m2")
        XCTAssertEqual(composer.replacesServerDraft, Self.serverCopy)
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("Guten Tag Frau Laski"))
    }

    /// A server copy a draft here owns is that draft's, never a draft of its own: with the draft gone from Drafts
    /// (on its way out) nothing is offered.
    func testACopyOwnedByADraftHereIsNotOfferedAsAServerDraft() throws {
        let store = FanOutDraftSession()
        let reader = Reader()
        reader.thread = thread(drafts: [serverDraft(localDraftID: "drf_sending")])
        let (coordinator, _) = make(policy: .inlineReplies, store: store, reader: reader)
        let shown = try XCTUnwrap(reader.thread)
        coordinator.refreshDraftOffer(in: shown)
        XCTAssertNil(coordinator.draftOffer(in: shown))
        XCTAssertFalse(coordinator.autoDraftPlacement(in: shown).hasParkedDraft)
    }

    /// The server draft continued with its quote: the quote of the message it answers goes back to being the quote.
    func testAContinuedServerDraftsQuoteIsTheQuoteAgain() throws {
        var draft = serverDraft()
        draft = ThreadDraftModel(
            id: draft.id, accountID: draft.accountID, to: draft.to, subject: draft.subject,
            bodyText: "Danke!\n\nOn Nov 17, Frau Laski wrote:\n> Guten Morgen", inReplyTo: draft.inReplyTo, serverCopy: draft.serverCopy
        )
        let continued = try XCTUnwrap(ComposeCoordinator.continuingReply(to: draft, in: thread(), signatures: []))
        XCTAssertEqual(continued.anchorMessageID, "m1")
        XCTAssertEqual(continued.snapshot.bodyMarkdown, "Danke!")
        XCTAssertTrue(continued.snapshot.includesQuotedHistory)
        XCTAssertEqual(continued.snapshot.replacesServerDraft, Self.serverCopy)
        XCTAssertNil(continued.snapshot.draftID)
        XCTAssertEqual(continued.snapshot.replyContext?.repliesToAll, false)
    }

    /// The snapshot keeps the copy it takes over through its JSON (a pop-out, an undone send).
    func testTheCopyTakenOverSurvivesTheSnapshotsJSON() throws {
        let continued = try XCTUnwrap(ComposeCoordinator.continuingReply(to: serverDraft(), in: thread(), signatures: []))
        let decoded = try JSONDecoder().decode(ComposerRestoreSnapshot.self, from: JSONEncoder().encode(continued.snapshot))
        XCTAssertEqual(decoded.replacesServerDraft, Self.serverCopy)
        XCTAssertEqual(decoded, continued.snapshot)
    }
}
