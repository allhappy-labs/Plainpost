import XCTest
import PlainpostDB
@testable import PlainpostUI

@MainActor
final class ComposeContextChecksTests: XCTestCase {
    private let own: Set<String> = ["me@home.example"]

    private func flagged(to: String, cc: String = "", corresponded: Set<Set<String>> = []) -> Set<String>? {
        ComposeContextChecks.severalPeople(to: to, cc: cc, ownAddresses: own) { people in
            corresponded.contains { people.isSubset(of: $0) }
        }
    }

    // MARK: Several people

    func testTwoPeopleAreNeverFlagged() {
        XCTAssertNil(flagged(to: "ana@north.example, ben@south.example"))
    }

    func testThreePeopleAtOneDomainAreNotFlagged() {
        XCTAssertNil(flagged(to: "ana@north.example, ben@north.example", cc: "cy@north.example"))
    }

    func testThreePeopleAcrossTwoDomainsAreFlagged() {
        XCTAssertEqual(
            flagged(to: "ana@north.example, ben@north.example", cc: "cy@south.example"),
            ["ana@north.example", "ben@north.example", "cy@south.example"]
        )
    }

    func testOwnAddressesDontCount() {
        XCTAssertNil(flagged(to: "ana@north.example, ME@home.example", cc: "cy@south.example"))
    }

    func testAGroupThatHasMailedTogetherIsNotFlagged() {
        let people: Set<String> = ["ana@north.example", "ben@north.example", "cy@south.example"]
        XCTAssertNil(flagged(to: "ana@north.example, ben@north.example, cy@south.example", corresponded: [people]))
        XCTAssertNil(flagged(to: "ana@north.example, ben@north.example, cy@south.example",
                             corresponded: [people.union(["dee@west.example"])]),
                     "a larger group they were all on counts")
        XCTAssertNotNil(flagged(to: "ana@north.example, ben@north.example, cy@south.example",
                                corresponded: [["ana@north.example", "ben@north.example"]]),
                        "a group missing one of them doesn't")
    }

    func testQuotedNamesAndCaseAreParsedAsTheComposerParses() {
        XCTAssertEqual(
            flagged(to: #""Doe, Ana" <Ana@North.example>, Ben <BEN@north.example>"#, cc: "cy@SOUTH.example, half-typed"),
            ["ana@north.example", "ben@north.example", "cy@south.example"],
            "names are dropped, addresses lowercased, and a half-typed entry isn't a person"
        )
        XCTAssertNil(flagged(to: "ana@north.example, ANA@north.example", cc: "cy@south.example"),
                     "the same person twice is one person")
    }

    // MARK: Attachment mentioned

    func testAttachmentWordsInEachLanguage() {
        let bodies = [
            "Please find attached the report.", "See attached.", "I've attached the slides.", "I attach the file.",
            "The attachment is the latest draft.", "Enclosed is the invoice.", "Attaching the logs now.",
            "Anbei die Unterlagen.", "Die Datei ist angehängt.", "Siehe Anhang.", "Im Anhang findest du alles.", "Beigefügt die Rechnung.",
            "Veuillez trouver ci-joint le contrat.", "Voir la pièce jointe.", "Envoyé en pièce jointe.", "Les fichiers ci-joints.",
            "Документ у вкладенні.", "Додаю звіт.", "Прикріплюю файл.", "Додано файл з планом.",
            "Файл во вложении.", "Смотри вложение.", "Прикрепляю договор.", "Прилагаю счёт.",
            "Te adjunto el informe.", "Va el archivo adjunto.", "La factura adjunta.", "He adjuntado las fotos.",
            "ANBEI die Liste.", "SEE ATTACHED",
        ]
        for body in bodies {
            XCTAssertTrue(ComposeContextChecks.mentionsAttachment(bodyMarkdown: body), body)
        }
    }

    func testPlainTextAndLookalikesDontMentionAnAttachment() {
        let bodies = [
            "Thanks, see you tomorrow.", "Let's meet at the joint downtown.", "Un joint de culasse.",
            "Прилагательное стоит перед существительным.", "Reattachments happen.", "Meet at the Anhanger.", "",
        ]
        for body in bodies {
            XCTAssertFalse(ComposeContextChecks.mentionsAttachment(bodyMarkdown: body), body)
        }
    }

    func testQuotedMailIsIgnored() {
        let reply = """
        Sounds good, thanks.

        On Mon, 3 Mar 2026 at 10:00, Ana <ana@north.example> wrote:
        > See the attachment for the numbers.
        """
        XCTAssertFalse(ComposeContextChecks.mentionsAttachment(bodyMarkdown: reply))
        let interleaved = "Agreed.\n> I've attached the plan.\nLet's go."
        XCTAssertFalse(ComposeContextChecks.mentionsAttachment(bodyMarkdown: interleaved), "a quoted line inside what's written")
        let forward = "FYI\n\n---------- Forwarded message ----------\nFrom: a@x.example\nPlease find attached."
        XCTAssertFalse(ComposeContextChecks.mentionsAttachment(bodyMarkdown: forward))
    }

    // MARK: Model

    func testKeepDismissesOnlyThatExactGroup() {
        let model = ComposeContextCheckModel(ownAddresses: { ["me@home.example"] }, haveCorresponded: { _ in false })
        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example")
        XCTAssertEqual(model.severalPeople?.count, 3)

        model.keep()
        XCTAssertNil(model.severalPeople)
        XCTAssertEqual(model.dismissedSets, [["ana@north.example", "ben@north.example", "cy@south.example"]])

        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "CY@south.example")
        XCTAssertNil(model.severalPeople, "the same group stays dismissed")

        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example, dee@west.example")
        XCTAssertEqual(model.severalPeople?.count, 4, "a different group asks again")

        model.evaluateRecipients(to: "ana@north.example", cc: "")
        XCTAssertNil(model.severalPeople, "fixing the recipients hides it")
    }

    func testTheModelAsksTheHistoryAndReadsOwnAddressesEachTime() {
        var own: Set<String> = []
        var asked: [Set<String>] = []
        let model = ComposeContextCheckModel(ownAddresses: { own }, haveCorresponded: { asked.append($0); return false })
        own = ["cy@south.example"]
        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example")
        XCTAssertNil(model.severalPeople, "the From address read at evaluation leaves two people")
        own = []
        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example")
        XCTAssertEqual(asked, [["ana@north.example", "ben@north.example", "cy@south.example"]])
    }

    func testNothingIsFlaggedUntilTheHistoryLoadsThenItIsCheckedAgain() {
        var loaded = false
        let model = ComposeContextCheckModel(ownAddresses: { [] }, haveCorresponded: { _ in loaded ? false : nil })
        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example")
        XCTAssertNil(model.severalPeople, "unknown isn't a stranger: no banner before the history loads")

        loaded = true
        model.historyDidLoad()
        XCTAssertEqual(model.severalPeople?.count, 3, "checked again once it loads")
    }

    func testAKnownGroupStaysHiddenAfterTheHistoryLoads() {
        var loaded = false
        let model = ComposeContextCheckModel(ownAddresses: { [] }, haveCorresponded: { _ in loaded ? true : nil })
        model.evaluateRecipients(to: "ana@north.example, ben@north.example", cc: "cy@south.example")
        loaded = true
        model.historyDidLoad()
        XCTAssertNil(model.severalPeople)
    }

    func testHistoryLoadingBeforeAnyEvaluationDoesNothing() {
        let model = ComposeContextCheckModel(ownAddresses: { [] }, haveCorresponded: { _ in false })
        model.historyDidLoad()
        XCTAssertNil(model.severalPeople)
    }

    func testAttachmentPromptOnlyWithoutAttachments() {
        let model = ComposeContextCheckModel(ownAddresses: { [] }, haveCorresponded: { _ in false })
        XCTAssertTrue(model.needsAttachmentPrompt(bodyMarkdown: "See attached.", attachmentCount: 0))
        XCTAssertFalse(model.needsAttachmentPrompt(bodyMarkdown: "See attached.", attachmentCount: 1))
        XCTAssertFalse(model.needsAttachmentPrompt(bodyMarkdown: "Hello.", attachmentCount: 0))
    }

    // MARK: Move to Bcc

    func testMoveToBccKeepsTheFirstToAndMovesTheRest() {
        let composer = ComposerViewModel.preview()
        composer.to = "Ana <ana@north.example>, ben@north.example, "
        composer.cc = "cy@south.example, BEN@north.example"
        composer.bcc = "dee@west.example, cy@south.example"

        composer.moveRecipientsToBcc()

        XCTAssertEqual(composer.to, "Ana <ana@north.example>, ", "a name moves with its recipient")
        XCTAssertEqual(composer.cc, "")
        XCTAssertEqual(composer.bcc, "dee@west.example, cy@south.example, ben@north.example, ",
                       "existing Bcc first, then the moved ones in order, each once")
        XCTAssertTrue(composer.hasUnsavedChanges, "the move is an edit like any other")
    }

    func testMoveToBccUsesTheFirstCcWhenToIsEmpty() {
        let composer = ComposerViewModel.preview()
        composer.to = ""
        composer.cc = "cy@south.example, dee@west.example"
        composer.bcc = ""

        composer.moveRecipientsToBcc()

        XCTAssertEqual(composer.to, "cy@south.example, ")
        XCTAssertEqual(composer.cc, "")
        XCTAssertEqual(composer.bcc, "dee@west.example, ")
    }
}

@MainActor
final class RecipientSuggestionProviderParticipantTests: XCTestCase {
    func testHaveCorrespondedTogetherAnswersFromTheLoadedGroups() async {
        let history = CorrespondentHistory(correspondents: [], participantSets: [
            ParticipantSet(addresses: ["ana@north.example", "ben@north.example", "cy@south.example"], lastSeen: nil),
            ParticipantSet(addresses: ["dee@west.example", "eli@west.example"], lastSeen: nil),
        ])
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: { history })
        XCTAssertNil(provider.haveCorresponded(together: ["ana@north.example", "ben@north.example"]), "nothing loaded yet: unknown")
        XCTAssertFalse(provider.hasLoadedHistory)

        await provider.refreshCorrespondents()

        XCTAssertEqual(provider.haveCorresponded(together: ["ANA@north.example", "cy@south.example"]), true, "a subset, any case")
        XCTAssertEqual(provider.haveCorresponded(together: ["ana@north.example", "ben@north.example", "cy@south.example"]), true)
        XCTAssertEqual(provider.haveCorresponded(together: ["ana@north.example", "dee@west.example"]), false, "never on one message")
        XCTAssertEqual(provider.haveCorresponded(together: ["ana@north.example", "zed@north.example"]), false, "someone never seen")
    }

    func testAnEmptyLoadedHistoryAnswersNoRatherThanUnknown() async {
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: { .empty })
        await provider.loadHistoryIfNeeded()
        XCTAssertTrue(provider.hasLoadedHistory)
        XCTAssertEqual(provider.haveCorresponded(together: ["ana@north.example"]), false)
    }

    /// History that couldn't be read (a Sync Node that stopped answering) answers unknown, so
    /// nobody is flagged as strangers from a sliver of mail.
    func testAnUnreadableHistoryAnswersUnknown() async {
        var partial = CorrespondentHistory(correspondents: [], participantSets: [
            ParticipantSet(addresses: ["ana@north.example", "ben@north.example"], lastSeen: nil),
        ])
        partial.knowsParticipantSets = false
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: { partial })
        await provider.loadHistoryIfNeeded()
        XCTAssertTrue(provider.hasLoadedHistory)
        XCTAssertNil(provider.haveCorresponded(together: ["ana@north.example", "zed@south.example"]))
        XCTAssertFalse(CorrespondentHistory.merged([.empty, partial]).knowsParticipantSets)
    }

    /// A load that failed doesn't count as loaded: the next open loads again.
    func testAFailedLoadIsRetried() async {
        var answers: [CorrespondentHistory] = [.unknown, .empty]
        var loads = 0
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: {
            loads += 1
            return answers.removeFirst()
        })
        await provider.loadHistoryIfNeeded()
        XCTAssertFalse(provider.hasLoadedCorrespondents)
        await provider.loadHistoryIfNeeded()
        XCTAssertTrue(provider.hasLoadedCorrespondents)
        await provider.loadHistoryIfNeeded()
        XCTAssertEqual(loads, 2)
    }

    /// An inline reply opening (or the app coming back) reloads history older than a few minutes.
    func testStaleHistoryIsReloaded() async {
        var loads = 0
        var clock = Date(timeIntervalSince1970: 1_000)
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: {
            loads += 1
            return .empty
        })
        provider.now = { clock }
        await provider.refreshIfStale()
        await provider.refreshIfStale()
        XCTAssertEqual(loads, 1)
        clock = clock.addingTimeInterval(200)
        await provider.refreshIfStale()
        XCTAssertEqual(loads, 2)
    }

    /// Mail changing reloads once the burst settles.
    func testMailChangesReloadOnceDebounced() async throws {
        var loads = 0
        let provider = RecipientSuggestionProvider(contacts: .unavailable(), history: {
            loads += 1
            return .empty
        })
        await provider.loadHistoryIfNeeded()
        for _ in 0..<5 { provider.scheduleRefresh(after: .milliseconds(50)) }
        try await Task.sleep(for: .milliseconds(400))
        XCTAssertEqual(loads, 2)
    }
}
