import Combine
import Foundation
import XCTest
import PlainpostCore
import PlainpostCoreTestSupport
@testable import PlainpostUI
import PlainpostDB

@MainActor
final class MailSearchViewModelTests: XCTestCase {
    /// §7.1's search budget (#36): the last keystroke's interval ends once its first results show; the keystrokes
    /// before it end as superseded, so they never count against it.
    func testTypingEndsTheSearchSignpostWhenItsResultsShow() async throws {
        InteractionSignposts.resetForTesting()
        try await Task.sleep(for: .milliseconds(20))
        var ended: [(InteractionSignposts.Interaction, String)] = []
        InteractionSignposts.finished = { interaction, _, outcome in ended.append((interaction, outcome)) }
        defer { InteractionSignposts.finished = nil }
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)

        model.query = "proj"
        model.query = "project"
        XCTAssertEqual(ended.map(\.1), ["superseded"])
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixtureConversation(id: "t1"))
        let deadline = ContinuousClock.now + .seconds(10)
        while ended.count < 2, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }

        XCTAssertEqual(ended.map(\.0), [.searchResults, .searchResults])
        XCTAssertEqual(ended.map(\.1), ["superseded", "shown"])
    }

    func testDefaultsToConversationsAndRetainsRowsDuringReplacementSearch() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)

        XCTAssertEqual(model.mode, .conversations)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixtureConversation(id: "t1"))
        await waitUntil { model.rows.map(\.id) == ["thread:t1"] }

        model.query = "budget"
        model.submit()
        await probe.waitForSearchRequests(2)

        XCTAssertEqual(model.rows.map(\.id), ["thread:t1"])
        XCTAssertTrue(model.isReplacingResults)
        XCTAssertEqual(model.state, .searching(retainingResults: true))
    }

    /// The Mac window observes only whether results show and the selected one (#47): typing and a search under way
    /// don't re-run it, results showing and the selection do, and it re-runs far less often than search publishes.
    func testWindowObservationPublishesOnlyWhatTheWindowDraws() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        let window = MailSearchWindowObservation(model)
        var windowPublishes = 0
        var searchPublishes = 0
        let subscriptions = [
            window.objectWillChange.sink { windowPublishes += 1 },
            model.objectWillChange.sink { searchPublishes += 1 },
        ]
        defer { subscriptions.forEach { $0.cancel() } }

        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        XCTAssertGreaterThan(searchPublishes, 0)
        XCTAssertEqual(windowPublishes, 0, "typing and a search under way show no results yet")

        await probe.completeSearch(0, with: .fixtureConversation(id: "t1"))
        await waitUntil { model.rows.map(\.id) == ["thread:t1"] }
        // The Mac preselects the first result; the iPhone doesn't (`preselectFirstHit`), so select it here.
        model.selectedHitID = "thread:t1"
        XCTAssertTrue(window.showsResults)
        XCTAssertEqual(window.selectedMessageID, MessageID("best"))
        let shown = windowPublishes
        XCTAssertGreaterThan(shown, 0)

        model.selectedHitID = "thread:t1"
        XCTAssertEqual(windowPublishes, shown, "the same selection again changes nothing the window draws")

        model.query = "budget"
        model.submit()
        await probe.waitForSearchRequests(2)
        XCTAssertTrue(window.showsResults, "the results stay up while the next search runs")
        XCTAssertNil(window.selectedMessageID)
        XCTAssertLessThan(windowPublishes, searchPublishes)
    }

    /// The count line names what the rows are: "1 conversation", not "1 loaded result".
    func testResultCountNamesWhatTheRowsAre() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixtureConversation(id: "t1"))
        await waitUntil { model.rows.map(\.id) == ["thread:t1"] }

        XCTAssertEqual(model.resultCountLabel, "1 conversation")

        model.mode = .messages
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(1, with: .fixtureMessage(id: "m1"))
        await waitUntil { model.rows.map(\.id) == ["message:m1"] }

        XCTAssertEqual(model.resultCountLabel, "1 message")
    }

    func testReturnDoesNotOpenRetainedResultsFromPreviousRequest() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixtureConversation(id: "old"))
        await waitUntil { model.rows.map(\.id) == ["thread:old"] }

        model.query = "budget"
        model.submit()
        await probe.waitForSearchRequests(2)

        XCTAssertEqual(model.rows.map(\.id), ["thread:old"])
        XCTAssertNil(model.hitToOpenOnReturn())

        await probe.completeSearch(1, with: .fixtureConversation(id: "current"))
        await waitUntil { model.rows.map(\.id) == ["thread:current"] }
        XCTAssertEqual(model.hitToOpenOnReturn()?.id, "thread:current")
    }

    func testTypingDebouncesForExactly250Milliseconds() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)

        model.query = "project"

        await sleeper.waitForRequests(1)
        let durations = await sleeper.requestedDurations()
        let requestsBeforeResume = await probe.requestCount()
        XCTAssertEqual(durations, [.milliseconds(250)])
        XCTAssertEqual(requestsBeforeResume, 0)
        await sleeper.resume(0)
        await probe.waitForSearchRequests(1)
        let request = await probe.request(at: 0)
        XCTAssertEqual(request.query, "project")
    }

    func testSubmitCancelsDebounceRecordsHistoryAndSearchesImmediately() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let session = MailSearchSession()
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe, queryParser: grammar,
            session: session,
            sleep: sleeper.sleep
        )
        model.query = " project "
        await sleeper.waitForRequests(1)

        model.submit()

        await probe.waitForSearchRequests(1)
        await waitUntil { await session.recentQueries() == ["project"] }
        let firstRequest = await probe.request(at: 0)
        let debounceWasCancelled = await sleeper.wasCancelled(0)
        XCTAssertEqual(firstRequest.query, "project")
        XCTAssertTrue(debounceWasCancelled)
        await sleeper.resume(0)
        await Task.yield()
        let requestCount = await probe.requestCount()
        XCTAssertEqual(requestCount, 1)
    }

    func testSubmittingPostWithVisibleContactSuggestionSearchesPost() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let contact = MailSearchSuggestionItem(
            id: "post-contact", title: "Post CH Ltd", detail: "notifications@post.ch",
            insertion: "participants:notifications@post.ch", replacementRange: nil
        )
        await probe.enqueueSuggestion(.success([.init(kind: .people, items: [contact])]))
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)
        model.query = "Post"
        await sleeper.waitForRequests(1)
        await sleeper.resume(0)
        await probe.waitForSearchRequests(1)
        await waitUntil { model.suggestions.first?.items == [contact] }

        model.submit()

        await probe.waitForSearchRequests(2)
        let request = await probe.request(at: 1)
        XCTAssertEqual(request.query, "Post")
        XCTAssertEqual(model.query, "Post")
    }

    func testScopedWhitespaceSubmitSearchesMatchAllWithoutRecordingHistory() async {
        let probe = MailSearchServiceProbe()
        let session = MailSearchSession()
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe, queryParser: grammar,
            session: session
        )
        model.scope = MailSearchSelectionScope(accountIDs: [AccountID("account")])
        model.query = " \n "

        model.submit()

        await probe.waitForSearchRequests(1)
        let request = await probe.request(at: 0)
        let recentQueries = await session.recentQueries()
        XCTAssertEqual(request.query, "")
        XCTAssertEqual(request.scope.accountIDs, [AccountID("account")])
        XCTAssertEqual(recentQueries, [])
    }

    func testTypingDoesNotRecordSessionHistory() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let session = MailSearchSession()
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe, queryParser: grammar,
            session: session,
            sleep: sleeper.sleep
        )
        model.query = "project"
        await sleeper.waitForRequests(1)
        await sleeper.resume(0)
        await probe.waitForSearchRequests(1)

        let recentQueries = await session.recentQueries()
        XCTAssertEqual(recentQueries, [])
    }

    func testPresentationLoadsEmptyQueryRecentsWithoutSearchingOrWritingHistory() async {
        let probe = MailSearchServiceProbe()
        let session = MailSearchSession()
        await session.submit("project")
        let recent = MailSearchSuggestionItem(
            id: "recent:project",
            title: "project",
            detail: "Recent search",
            insertion: "project",
            replacementRange: .init(location: 0, length: 0)
        )
        await probe.enqueueSuggestion(.success([
            .init(kind: .recent, items: [recent]),
        ]))
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe, queryParser: grammar,
            session: session
        )

        model.prepareInitialSearchSuggestions()

        await probe.waitForSuggestionRequests(1)
        await waitUntil { model.suggestions.first?.items == [recent] }
        let request = await probe.suggestionRequest(at: 0)
        let searchRequestCount = await probe.requestCount()
        let recentQueries = await session.recentQueries()
        XCTAssertEqual(request.query, "")
        XCTAssertEqual(request.recentQueries, ["project"])
        XCTAssertEqual(searchRequestCount, 0)
        XCTAssertEqual(recentQueries, ["project"])
        XCTAssertEqual(model.state, .initial)
    }

    func testClearingSubmittedQueryReloadsSessionRecentsWithoutAnotherSearch() async {
        let probe = MailSearchServiceProbe()
        let session = MailSearchSession()
        let recent = MailSearchSuggestionItem(
            id: "recent:project",
            title: "project",
            detail: "Recent search",
            insertion: "project",
            replacementRange: .init(location: 0, length: 0)
        )
        await probe.enqueueSuggestion(.success([
            .init(kind: .recent, items: [recent]),
        ]))
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe, queryParser: grammar,
            session: session
        )
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await waitUntil { await session.recentQueries() == ["project"] }

        model.query = ""

        await probe.waitForSuggestionRequests(1)
        await waitUntil { model.suggestions.first?.items == [recent] }
        let request = await probe.suggestionRequest(at: 0)
        let searchRequestCount = await probe.requestCount()
        let recentQueries = await session.recentQueries()
        XCTAssertEqual(request.recentQueries, ["project"])
        XCTAssertEqual(searchRequestCount, 1)
        XCTAssertEqual(recentQueries, ["project"])
        XCTAssertEqual(model.state, .initial)
    }

    func testBareOneCharacterOnlySuggestsButStructuredOneCharacterSearches() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)
        model.query = "a"
        await sleeper.waitForRequests(1)
        await sleeper.resume(0)
        await probe.waitForSuggestionRequests(1)
        await Task.yield()

        let bareRequestCount = await probe.requestCount()
        XCTAssertEqual(bareRequestCount, 0)
        XCTAssertEqual(model.state, .suggesting)

        model.query = "from:a"
        await sleeper.waitForRequests(2)
        await sleeper.resume(1)
        await probe.waitForSearchRequests(1)

        let structuredRequest = await probe.request(at: 0)
        XCTAssertEqual(structuredRequest.query, "from:a")
    }

    func testChangingQueryCancelsInFlightServiceCallAndIgnoresLateCompletion() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "first"
        model.submit()
        await probe.waitForSearchRequests(1)

        model.query = "second"
        model.submit()
        await probe.waitForSearchRequests(2)
        await probe.waitForCancelledSearches(1)
        await probe.completeSearch(1, with: .fixtureMessage(id: "new"))
        await waitUntil { model.rows.map(\.id) == ["message:new"] }
        await probe.completeSearch(0, with: .fixtureMessage(id: "old"))
        await Task.yield()

        XCTAssertEqual(model.rows.map(\.id), ["message:new"])
    }

    func testModeAndScopeArePreservedAcrossRequests() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.mode = .messages
        model.scope = MailSearchSelectionScope(
            accountIDs: [AccountID("account")],
            mailboxIDs: [MailboxID("inbox")]
        )
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)

        let request = await probe.request(at: 0)
        XCTAssertEqual(request.mode, .messages)
        XCTAssertEqual(request.scope, model.scope)
    }

    func testTypedFailuresMapToTypedViewStatesWithoutSensitiveDetails() async {
        let cases: [(MailSearchError, MailSearchViewState)] = [
            (.invalidQuery(reason: "private@example.com /Users/me/mail.sqlite", range: nil), .invalid("Check the search query and try again.")),
            (.unsupportedField(name: "private", range: .init(location: 0, length: 7)), .invalid("That search field is not supported.")),
            (.unsupportedValue(field: "has", range: .init(location: 0, length: 3)), .invalid("That search value is not supported.")),
            (.requestTooLarge(maximum: 2_048), .invalid("This search is too long. Remove some terms.")),
            (.rebuilding, .rebuilding),
            (.unavailable, .unavailable),
        ]

        for (index, value) in cases.enumerated() {
            let probe = MailSearchServiceProbe()
            let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
            model.query = "query-\(index)"
            model.submit()
            await probe.waitForSearchRequests(1)
            await probe.failSearch(0, with: value.0)
            await waitUntil { model.state == value.1 }
            XCTAssertFalse(String(describing: model.state).contains("private@example.com"))
            XCTAssertFalse(String(describing: model.state).contains("/Users/"))
        }
    }

    func testKnownInvalidQueryReasonExplainsAccountScopeMismatch() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "Post"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.failSearch(0, with: MailSearchError.invalidQuery(
            reason: "Account search scope does not match the selected account.", range: nil
        ))

        await waitUntil {
            if case .invalid = model.state { return true }
            return false
        }
        XCTAssertEqual(
            model.state,
            .invalid("Search scope does not match this account. Clear Scope and try again.")
        )
    }

    func testStaleCursorRestartDrainsDuplicateOnlyContinuationAndRetainsPreviouslyVisibleRows() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(
            0,
            with: .fixture(
                hits: [.fixtureMessage(id: "m1"), .fixtureMessage(id: "m2")],
                nextCursor: "next"
            )
        )
        await waitUntil { model.rows.count == 2 }

        model.loadNextPageIfNeeded(after: "message:m2")
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(
            1,
            with: .fixture(
                hits: [.fixtureMessage(id: "m2"), .fixtureMessage(id: "m3")],
                nextCursor: "stale"
            )
        )
        await waitUntil { model.rows.count == 3 }

        model.loadNextPageIfNeeded(after: "message:m3")
        await probe.waitForSearchRequests(3)
        await probe.failSearch(2, with: MailSearchError.staleCursor)
        await probe.waitForSearchRequests(4)
        let restartRequest = await probe.request(at: 3)
        XCTAssertNil(restartRequest.cursor)
        await probe.completeSearch(
            3,
            with: .fixture(
                hits: [.fixtureMessage(id: "m3"), .fixtureMessage(id: "m1")],
                nextCursor: "fresh-1"
            )
        )
        await waitUntil { model.state == .results(hasMore: true) }

        let firstPageCount = await probe.firstPageCount()
        XCTAssertEqual(firstPageCount, 2)
        XCTAssertEqual(
            model.rows.map(\.id),
            ["message:m3", "message:m1", "message:m2"]
        )
        XCTAssertEqual(model.state, .results(hasMore: true))

        model.loadNextPageIfNeeded(after: "message:m2")
        await probe.waitForSearchRequests(5)
        let freshCursorRequest = await probe.request(at: 4)
        XCTAssertEqual(freshCursorRequest.cursor?.rawValue, "fresh-1")
        await probe.completeSearch(
            4,
            with: .fixture(
                hits: [.fixtureMessage(id: "m3"), .fixtureMessage(id: "m1")],
                nextCursor: "fresh-2"
            )
        )
        let didDrainDuplicatePage = await waitUntilBounded {
            await probe.requestCount() == 6
        }
        XCTAssertTrue(didDrainDuplicatePage)
        guard didDrainDuplicatePage else { return }
        let drainedCursorRequest = await probe.request(at: 5)
        XCTAssertEqual(drainedCursorRequest.cursor?.rawValue, "fresh-2")
        await probe.completeSearch(5, with: .fixture(hits: [.fixtureMessage(id: "m4")]))
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(
            model.rows.map(\.id),
            ["message:m3", "message:m1", "message:m2", "message:m4"]
        )
    }

    func testDuplicateOnlyPageWithRepeatedCursorStopsUnavailableWithoutLooping() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(
            0,
            with: .fixture(hits: [.fixtureMessage(id: "m1")], nextCursor: "repeated")
        )
        await waitUntil { model.state == .results(hasMore: true) }

        model.loadNextPageIfNeeded(after: "message:m1")
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(
            1,
            with: .fixture(hits: [.fixtureMessage(id: "m1")], nextCursor: "repeated")
        )
        let didStopUnavailable = await waitUntilBounded { model.state == .unavailable }

        XCTAssertTrue(didStopUnavailable)
        XCTAssertEqual(model.state, .unavailable)
        let requestCount = await probe.requestCount()
        XCTAssertEqual(requestCount, 2)
        XCTAssertEqual(model.rows.map(\.id), ["message:m1"])
    }

    func testNextPageStaleCursorRestartsAtMostOncePerGeneration() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(
            0,
            with: .fixture(hits: [.fixtureMessage(id: "m1")], nextCursor: "next")
        )
        await waitUntil { model.rows.count == 1 }
        model.loadNextPageIfNeeded(after: "message:m1")
        await probe.waitForSearchRequests(2)
        await probe.failSearch(1, with: MailSearchError.staleCursor)
        await probe.waitForSearchRequests(3)
        await probe.completeSearch(
            2,
            with: .fixture(hits: [.fixtureMessage(id: "m1")], nextCursor: "fresh")
        )
        await waitUntil { model.state == .results(hasMore: true) }
        model.loadNextPageIfNeeded(after: "message:m1")
        await probe.waitForSearchRequests(4)
        await probe.failSearch(3, with: MailSearchError.staleCursor)
        await waitUntil { model.state == .unavailable }

        let firstPageCount = await probe.firstPageCount()
        XCTAssertEqual(firstPageCount, 2)
        XCTAssertEqual(model.rows.map(\.id), ["message:m1"])
    }

    /// A cursor the core never signed (INVALID_CURSOR) is an error, not a stale one: no restart from page 1, the rows
    /// shown stay, and Try Again repeats that page (P5-S2a; a store reset answers STALE_CURSOR, the restart above).
    func testNextPageInvalidCursorIsAnErrorWithoutARestart() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: [.fixtureMessage(id: "m1")], nextCursor: "next"))
        await waitUntil { model.rows.count == 1 }
        model.loadNextPageIfNeeded(after: "message:m1")
        await probe.waitForSearchRequests(2)
        await probe.failSearch(1, with: MailSearchError.invalidCursor)
        await waitUntil { model.state == .unavailable }

        let requests = await probe.requestCount()
        XCTAssertEqual(requests, 2, "no restart")
        XCTAssertEqual(model.rows.map(\.id), ["message:m1"])
        model.retry()
        await probe.waitForSearchRequests(3)
        let retried = await probe.request(at: 2)
        XCTAssertEqual(retried.cursor?.rawValue, "next")
    }

    /// The field's suggestion context and chips come from the parser the app passes (the core's).
    func testTheFieldsGrammarComesFromTheGivenParser() async {
        let parser = RecordingQueryParser()
        let model = MailSearchViewModel(
            accounts: [.fixture], service: MailSearchServiceProbe(), queryParser: parser,
            sleep: { _ in try await Task.sleep(for: .seconds(3600)) }
        )
        model.query = "from:alex"
        model.updateTextSelection(.init(location: 2, length: 0))
        XCTAssertEqual(model.editableTokens.map(\.text), ["from:alex"])
        XCTAssertEqual(model.editableTokens.map(\.text), ["from:alex"])
        XCTAssertEqual(parser.contextQueries(), ["from:alex", "from:alex"])
        XCTAssertEqual(parser.tokenQueries(), ["from:alex"], "remembered for the query")
    }

    func testMessageToOpenUsesBestConversationMessageOrMessageHit() throws {
        let model = MailSearchViewModel(accounts: [.fixture], service: MailSearchServiceProbe(), queryParser: grammar)
        let conversation = MailSearchHit.fixtureConversation(id: "thread", bestMessageID: "best")
        let message = MailSearchHit.fixtureMessage(id: "direct")

        XCTAssertEqual(model.messageToOpen(for: conversation), MessageID("best"))
        XCTAssertEqual(model.messageToOpen(for: message), MessageID("direct"))
    }

    func testRetryRepeatsFailedRequest() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.failSearch(0, with: MailSearchError.unavailable)
        await waitUntil { model.state == .unavailable }

        model.retry()
        await probe.waitForSearchRequests(2)

        let first = await probe.request(at: 0)
        let second = await probe.request(at: 1)
        XCTAssertEqual(first, second)
    }

    func testCaretSelectionRequestsRawQuotedValueWithoutRerunningSearch() async {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)
        let query = #"  project from:"Alex Ri" next"#
        let valueRange = (query as NSString).range(of: "Alex Ri")

        model.query = query
        await sleeper.waitForRequests(1)
        model.updateTextSelection(.init(location: valueRange.location + 3, length: 0))
        await sleeper.waitForRequests(2)
        await sleeper.resume(1)
        await probe.waitForSuggestionRequests(1)

        let suggestion = await probe.suggestionRequest(at: 0)
        XCTAssertEqual(suggestion.query, query)
        XCTAssertEqual(
            suggestion.activeRange,
            .init(location: valueRange.location, length: valueRange.length)
        )

        await sleeper.resume(0)
        await probe.waitForSearchRequests(1)
        await Task.yield()
        let searchRequestCount = await probe.requestCount()
        let searchRequest = await probe.request(at: 0)
        XCTAssertEqual(searchRequestCount, 1)
        XCTAssertEqual(searchRequest.query, query.trimmingCharacters(in: .whitespaces))
    }

    func testTextSelectionContextsFlowThroughModelUsingRawUTF16Ranges() async {
        let cases: [(String, MailSearchTextRange, MailSearchTextRange)] = [
            {
                let query = "project from:al next"
                let value = (query as NSString).range(of: "al")
                return (
                    query,
                    .init(location: value.location + 1, length: 0),
                    .init(location: value.location, length: value.length)
                )
            }(),
            {
                let query = #"  from:"Alex Ri" project"#
                let value = (query as NSString).range(of: "Alex Ri")
                return (
                    query,
                    .init(location: value.location + 2, length: 0),
                    .init(location: value.location, length: value.length)
                )
            }(),
            {
                let query = "  leading project"
                let value = (query as NSString).range(of: "leading")
                return (
                    query,
                    .init(location: value.location + 2, length: 0),
                    .init(location: value.location, length: value.length)
                )
            }(),
            {
                let query = "project selected next"
                let value = (query as NSString).range(of: "selected")
                return (
                    query,
                    .init(location: value.location, length: value.length),
                    .init(location: value.location, length: value.length)
                )
            }(),
            ("from:", .init(location: 5, length: 0), .init(location: 5, length: 0)),
            {
                let query = "project 😀 e\u{301} next"
                let value = (query as NSString).range(of: "😀")
                return (
                    query,
                    .init(location: value.location + 1, length: 0),
                    .init(location: value.location, length: value.length)
                )
            }(),
            {
                let query = "project 😀 e\u{301} next"
                let value = (query as NSString).range(of: "e\u{301}")
                return (
                    query,
                    .init(location: value.location + 1, length: 0),
                    .init(location: value.location, length: value.length)
                )
            }(),
        ]

        for (query, selection, expectedRange) in cases {
            let probe = MailSearchServiceProbe()
            let sleeper = SearchSleepProbe()
            let model = MailSearchViewModel(
                accounts: [.fixture],
                service: probe, queryParser: grammar,
                sleep: sleeper.sleep
            )
            model.query = query
            await sleeper.waitForRequests(1)
            model.updateTextSelection(selection)
            let selectionChanged = selection != .init(location: query.utf16.count, length: 0)
            if selectionChanged {
                await sleeper.waitForRequests(2)
                await sleeper.resume(1)
            } else {
                await sleeper.resume(0)
            }
            await probe.waitForSuggestionRequests(1)

            let request = await probe.suggestionRequest(at: 0)
            XCTAssertEqual(request.query, query, query)
            XCTAssertEqual(request.activeRange, expectedRange, query)
        }
    }

    func testStaleSuggestionCannotApplyAfterQueryChangesDuringDebounce() async throws {
        let probe = MailSearchServiceProbe()
        let sleeper = SearchSleepProbe()
        let item = MailSearchSuggestionItem(
            id: "person:alex",
            title: "Alex",
            detail: "alex@example.com",
            insertion: "alex@example.com",
            replacementRange: .init(location: 0, length: 2)
        )
        await probe.enqueueSuggestion(.success([
            .init(kind: .people, items: [item]),
        ]))
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)
        model.query = "al"
        await sleeper.waitForRequests(1)
        await sleeper.resume(0)
        await probe.waitForSuggestionRequests(1)
        await waitUntil { model.suggestions.first?.items == [item] }

        model.query = "bo"

        XCTAssertTrue(model.suggestions.isEmpty)
        XCTAssertNil(model.validatedSuggestionForApplication(item))
        XCTAssertEqual(model.query, "bo")
    }

    func testRetryRecoversSuggestionOnlyRebuildingAndUnavailableRequests() async {
        for error in [MailSearchError.rebuilding, .unavailable] {
            let probe = MailSearchServiceProbe()
            let sleeper = SearchSleepProbe()
            let item = MailSearchSuggestionItem(
                id: "field:after",
                title: "after",
                detail: "Date boundary",
                insertion: "after:",
                replacementRange: .init(location: 0, length: 1)
            )
            await probe.enqueueSuggestion(.failure(error))
            await probe.enqueueSuggestion(.success([
                .init(kind: .fields, items: [item]),
            ]))
            let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, sleep: sleeper.sleep)
            model.query = "a"
            await sleeper.waitForRequests(1)
            await sleeper.resume(0)
            await probe.waitForSuggestionRequests(1)
            let expectedFailureState: MailSearchViewState = error == .rebuilding
                ? .rebuilding
                : .unavailable
            await waitUntil { model.state == expectedFailureState }

            model.retry()
            await probe.waitForSuggestionRequests(2)
            await waitUntil { model.suggestions.first?.items == [item] }

            let firstRequest = await probe.suggestionRequest(at: 0)
            let secondRequest = await probe.suggestionRequest(at: 1)
            XCTAssertEqual(model.state, .suggesting)
            XCTAssertEqual(firstRequest, secondRequest)
        }
    }

    func testMailboxMetadataIsBoundedAndRemovedScopeIDsAreReconciled() {
        let inbox = MailSearchMailbox(
            id: MailboxID("inbox"),
            accountID: AccountID("account"),
            displayName: "Inbox"
        )
        let archive = MailSearchMailbox(
            id: MailboxID("archive"),
            accountID: AccountID("account"),
            displayName: "Archive"
        )
        let oversized = (0 ... MailSearchMailbox.maximumMetadataCount).map { index in
            MailSearchMailbox(
                id: MailboxID("mailbox-\(index)"),
                accountID: AccountID("account"),
                displayName: "Mailbox \(index)"
            )
        }
        let bounded = MailSearchViewModel(
            accounts: [.fixture],
            mailboxes: oversized,
            service: MailSearchServiceProbe(), queryParser: grammar
        )
        XCTAssertEqual(bounded.mailboxes.count, MailSearchMailbox.maximumMetadataCount)

        let model = MailSearchViewModel(
            accounts: [.fixture],
            mailboxes: [inbox, archive],
            service: MailSearchServiceProbe(), queryParser: grammar
        )
        model.scope = .init(mailboxIDs: [inbox.id, archive.id])

        model.updateMailboxes([inbox])

        XCTAssertEqual(model.mailboxes, [inbox])
        XCTAssertEqual(model.scope.mailboxIDs, [inbox.id])
        XCTAssertEqual(
            model.accessibilityAnnouncement,
            "Search scope changed because a selected mailbox is no longer available."
        )
    }

    func testSuggestionPreviewRetainsCurrentSuggestionsWhenFieldReportsItsCaret() throws {
        let model = MailSearchViewModel.designSuggestions()
        let item = try XCTUnwrap(model.suggestions.first?.items.first)

        model.updateTextSelection(.init(location: 0, length: model.query.utf16.count))

        XCTAssertFalse(model.suggestions.isEmpty)
        XCTAssertEqual(model.validatedSuggestionForApplication(item), item)
    }

    // MARK: - Search v2: the provider phase and the body-search note

    func testTheProviderPhaseComesAfterTheDeviceIndex() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: [.fixtureConversation(id: "l1")], nextCursor: "c1"))
        await waitUntil { model.state == .results(hasMore: true) }
        let before = await phase.pageCount()
        XCTAssertEqual(before, 0, "no phase before the index's last page")

        model.loadNextPageIfNeeded(after: "thread:l1")
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(1, with: .fixture(hits: [.fixtureConversation(id: "l2")]))
        await phase.waitForPages(1)
        XCTAssertEqual(model.state, .results(hasMore: true), "the footer shows while the phase runs")
        let first = await phase.request(at: 0)
        XCTAssertNil(first.cursor)
        XCTAssertEqual(first.query, "project")
        await phase.complete(0, with: .fixture(
            hits: [.fixtureConversation(id: "p1"), .fixtureConversation(id: "l2")],
            bodySearch: .init(bodySearched: true, startsChain: true, accountIDs: [AccountID("account")], atProvider: false)
        ))
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.rows.map(\.id), ["thread:l1", "thread:l2", "thread:p1"])
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
    }

    func testTheProviderPhaseShowsTheSpinnerWithoutRowsAndEndsEmpty() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)
        XCTAssertEqual(model.state, .searching(retainingResults: false))
        XCTAssertNil(model.bodySearchNote, "the device's index says nothing about bodies")
        await phase.complete(0, with: .fixture(hits: [], bodySearch: .gmail(searched: true)))
        await waitUntil { model.state == .empty }
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
    }

    /// The Node's index answers first, so provider pages often repeat the device's own hits:
    /// that is no broken cursor, however many pages in a row.
    func testAProviderPhaseOfOnlyDuplicatePagesEndsNormally() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: [.fixtureConversation(id: "l1"), .fixtureConversation(id: "l2")]))
        let duplicates: [MailSearchHit] = [.fixtureConversation(id: "l1"), .fixtureConversation(id: "l2")]
        for index in 0 ..< 12 {
            await phase.waitForPages(index + 1)
            XCTAssertEqual(model.state, .results(hasMore: true), "page \(index): the footer, never unavailable")
            await phase.complete(index, with: .fixture(
                hits: duplicates, nextCursor: index < 11 ? "c\(index + 1)" : nil,
                bodySearch: .gmail(searched: true, starts: index == 0)
            ))
        }
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.rows.map(\.id), ["thread:l1", "thread:l2"], "results intact")
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
        let pages = await phase.pageCount()
        XCTAssertEqual(pages, 12)
    }

    func testNoProviderAccountsMeansNoPhase() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe(accounts: [])
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixtureConversation(id: "l1"))
        await waitUntil { model.state == .results(hasMore: false) }
        let calls = await phase.accountCalls()
        let pages = await phase.pageCount()
        XCTAssertEqual(calls, 1)
        XCTAssertEqual(pages, 0)
        XCTAssertNil(model.bodySearchNote)
    }

    /// The Mac's Node search answers `bodySearch` itself: the model AND-s it over the chain.
    func testBodySearchedIsAndedOverTheChain() async {
        let probe = MailSearchServiceProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: [.fixtureConversation(id: "a")], nextCursor: "c1", bodySearch: .gmail(searched: true, starts: true)))
        await waitUntil { model.state == .results(hasMore: true) }
        model.loadNextPageIfNeeded(after: "thread:a")
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(1, with: .fixture(hits: [.fixtureConversation(id: "b")], nextCursor: "c2", bodySearch: .gmail(searched: false)))
        await waitUntil { model.rows.count == 2 && model.state == .results(hasMore: true) }
        XCTAssertNil(model.bodySearchNote, "no note before the last page")
        model.loadNextPageIfNeeded(after: "thread:b")
        await probe.waitForSearchRequests(3)
        await probe.completeSearch(2, with: .fixture(hits: [.fixtureConversation(id: "c")], bodySearch: .gmail(searched: true)))
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.bodySearchNote?.kind, .notSearched)

        model.query = "budget"
        model.submit()
        XCTAssertNil(model.bodySearchNote, "a new search clears the note")
        await probe.waitForSearchRequests(4)
        await probe.completeSearch(3, with: .fixture(hits: [.fixtureConversation(id: "d")], nextCursor: "c1", bodySearch: .gmail(searched: true, starts: true)))
        await waitUntil { model.state == .results(hasMore: true) }
        model.loadNextPageIfNeeded(after: "thread:d")
        await probe.waitForSearchRequests(5)
        await probe.completeSearch(4, with: .fixture(hits: [.fixtureConversation(id: "e")], bodySearch: .gmail(searched: true)))
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
    }

    func testAStaleCursorRestartsTheChainOnceAndResetsTheAnd() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [.fixtureConversation(id: "p1")], nextCursor: "c1", bodySearch: .gmail(searched: false, starts: true)))
        await waitUntil { model.state == .results(hasMore: true) }
        model.loadNextPageIfNeeded(after: "thread:p1")
        await phase.waitForPages(2)
        let next = await phase.request(at: 1)
        XCTAssertEqual(next.cursor, MailSearchCursor(rawValue: "c1"))
        // The phase restarted the chain inside itself: a first page again.
        await phase.complete(1, with: .fixture(
            hits: [.fixtureConversation(id: "p1"), .fixtureConversation(id: "p2")],
            bodySearch: .gmail(searched: true, starts: true)
        ))
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.rows.map(\.id), ["thread:p1", "thread:p2"], "rows already shown are kept")
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
    }

    func testTypingCancelsTheSupersededChain() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "inv"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)

        model.query = "invoice"
        model.submit()
        await phase.waitForCancelled(1)
        await phase.complete(0, with: .fixture(hits: [.fixtureConversation(id: "late")], bodySearch: .gmail(searched: true)))
        await probe.waitForSearchRequests(2)
        let local = await probe.request(at: 1)
        XCTAssertEqual(local.query, "invoice")
        XCTAssertTrue(model.rows.isEmpty, "the late answer is ignored")
        XCTAssertNil(model.bodySearchNote)
        await probe.completeSearch(1, with: .fixture(hits: []))
        await phase.waitForPages(2)
        let queries = await phase.queries()
        XCTAssertEqual(queries, ["inv", "invoice"], "one phase call for \"invoice\"")
    }

    func testANotSearchedChainIsNotRetriedAutomatically() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [], bodySearch: .gmail(searched: false)))
        await waitUntil { model.bodySearchNote?.kind == .notSearched }
        for _ in 0 ..< 2_000 { await Task.yield() }
        let pages = await phase.pageCount()
        let localRequests = await probe.requestCount()
        XCTAssertEqual(pages, 1)
        XCTAssertEqual(localRequests, 1)

        model.submit()
        await probe.waitForSearchRequests(2)
        let again = await probe.request(at: 1)
        XCTAssertNil(again.cursor, "Search again starts a new first page")
    }

    func testTheNoteNamesTheProviders() async {
        let gmail = AccountID("gmail"), other = AccountID("other")
        let names: [AccountID: String] = [gmail: "Gmail"]
        let one = await noteAfterOnePhasePage(.init(bodySearched: true, startsChain: true, accountIDs: [gmail], atProvider: true), names: names)
        XCTAssertEqual(one, MailSearchBodySearchNote(kind: .searched, text: "Searched inside messages at Gmail"))
        let two = await noteAfterOnePhasePage(.init(bodySearched: true, startsChain: true, accountIDs: [gmail, other], atProvider: true), names: names)
        XCTAssertEqual(two?.text, "Searched inside messages at Gmail and your mail server")
        let index = await noteAfterOnePhasePage(.init(bodySearched: true, startsChain: true, accountIDs: [gmail], atProvider: false), names: names)
        XCTAssertEqual(index?.text, "Searched inside messages")
    }

    func testTheNotSearchedNoteSaysToSearchAgainLater() async {
        let note = await noteAfterOnePhasePage(.gmail(searched: false), names: [AccountID("account"): "Gmail"])
        XCTAssertEqual(note, MailSearchBodySearchNote(
            kind: .notSearched, text: "Couldn\u{2019}t search inside messages at Gmail. Search again later to find more."
        ))
    }

    func testANewPresentationClearsTheNote() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase)
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [], bodySearch: .gmail(searched: true)))
        await waitUntil { model.bodySearchNote != nil }

        model.reset(query: "invoice", accounts: [.fixture])
        XCTAssertNil(model.bodySearchNote)
        await probe.waitForSearchRequests(2)
        let fresh = await probe.request(at: 1)
        XCTAssertEqual(fresh.query, "invoice")
        XCTAssertNil(fresh.cursor)
    }

    func testDirectSearchNotesPartialHistoryAndCompleteDirectSearch() async {
        let gmail = AccountID("acc-gmail")
        let partial = await noteAfterOnePhasePage(
            MailSearchBodySearch(
                bodySearched: false, startsChain: true, accountIDs: [gmail], atProvider: true,
                partialHistoryAccountIDs: [gmail]
            ),
            names: [gmail: "Gmail"]
        )
        XCTAssertEqual(partial?.kind, .partialHistory)
        XCTAssertEqual(partial?.text, "Only downloaded mail was searched. Older messages on Gmail may not appear.")
        XCTAssertEqual(partial?.settingsAccountIDs, [gmail])

        let complete = await noteAfterOnePhasePage(
            MailSearchBodySearch(
                bodySearched: true, startsChain: true, accountIDs: [gmail], atProvider: true,
                directSearchedAccountIDs: [gmail]
            ),
            names: [gmail: "Gmail"]
        )
        XCTAssertEqual(complete?.kind, .searched)
        XCTAssertEqual(complete?.text, "Searched older mail on Gmail.")
        XCTAssertEqual(complete?.settingsAccountIDs, [])

        // M7: Truncated Direct search uses distinct copy ("Showing the newest matches…") with Sync Settings link.
        let truncated = await noteAfterOnePhasePage(
            MailSearchBodySearch(
                bodySearched: false, startsChain: true, accountIDs: [gmail], atProvider: true,
                truncatedAccountIDs: [gmail]
            ),
            names: [gmail: "Gmail"]
        )
        XCTAssertEqual(truncated?.kind, .partialHistory)
        XCTAssertEqual(truncated?.text, "Showing the newest matches. Older messages on Gmail may not appear.")
        XCTAssertEqual(truncated?.settingsAccountIDs, [gmail])
    }

    func testShortTypedQuerySkipsAutomaticProviderSearchWhileSubmitRunsIt() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let sleepProbe = SearchSleepProbe()
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe,
            queryParser: grammar,
            sleep: { try await sleepProbe.sleep($0) },
            providerPhase: phase,
            providerPhaseDelay: .milliseconds(1200)
        )
        // H6: 2-character typed query does not automatically hit IMAP/provider search while typing.
        model.query = "in"
        await sleepProbe.waitForRequests(1)
        await sleepProbe.resume(0)
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await waitUntil { model.state == .empty }
        let autoPages = await phase.pageCount()
        XCTAssertEqual(autoPages, 0)

        // Explicit submit runs provider search immediately even for a 2-character query.
        model.submit()
        await probe.waitForSearchRequests(2)
        await probe.completeSearch(1, with: .fixture(hits: []))
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [], bodySearch: .gmail(searched: true)))
        await waitUntil { model.bodySearchNote?.kind == .searched }
    }

    func testDebouncedTypingWaitsProviderPhaseDelayWhileSubmitRunsImmediately() async {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let sleepProbe = SearchSleepProbe()
        let model = MailSearchViewModel(
            accounts: [.fixture],
            service: probe,
            queryParser: grammar,
            sleep: { try await sleepProbe.sleep($0) },
            providerPhase: phase,
            providerPhaseDelay: .milliseconds(550)
        )
        model.query = "foletti"
        await sleepProbe.waitForRequests(1)
        await sleepProbe.resume(0)
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        // Debounced typing waits the extra providerPhaseDelay before asking the server.
        await sleepProbe.waitForRequests(2)
        let durations = await sleepProbe.requestedDurations()
        XCTAssertEqual(durations, [.milliseconds(250), .milliseconds(550)])
        await sleepProbe.resume(1)
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [], bodySearch: .gmail(searched: true)))
        await waitUntil { model.state == .empty }
    }

    private func noteAfterOnePhasePage(_ bodySearch: MailSearchBodySearch, names: [AccountID: String]) async -> MailSearchBodySearchNote? {
        let probe = MailSearchServiceProbe()
        let phase = ProviderPhaseProbe()
        let model = MailSearchViewModel(accounts: [.fixture], service: probe, queryParser: grammar, providerPhase: phase, providerName: { names[$0] })
        model.query = "project"
        model.submit()
        await probe.waitForSearchRequests(1)
        await probe.completeSearch(0, with: .fixture(hits: []))
        await phase.waitForPages(1)
        await phase.complete(0, with: .fixture(hits: [], bodySearch: bodySearch))
        await waitUntil { model.state == .empty }
        return model.bodySearchNote
    }

    private func waitUntil(_ condition: @escaping @MainActor () async -> Bool) async {
        while !(await condition()) { await Task.yield() }
    }

    private func waitUntilBounded(
        maximumYields: Int = 10_000,
        _ condition: @escaping @MainActor () async -> Bool
    ) async -> Bool {
        for _ in 0 ..< maximumYields {
            if await condition() { return true }
            await Task.yield()
        }
        return await condition()
    }
}

private actor SearchSleepProbe {
    private(set) var durations: [Duration] = []
    private var continuations: [Int: CheckedContinuation<Void, Error>] = [:]
    private var cancelled: Set<Int> = []

    func sleep(_ duration: Duration) async throws {
        let index = durations.count
        durations.append(duration)
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                continuations[index] = continuation
            }
        } onCancel: {
            Task { await self.cancel(index) }
        }
    }

    func waitForRequests(_ count: Int) async {
        while durations.count < count { await Task.yield() }
    }

    func requestedDurations() -> [Duration] { durations }

    func resume(_ index: Int) {
        continuations.removeValue(forKey: index)?.resume(returning: ())
    }

    func wasCancelled(_ index: Int) -> Bool { cancelled.contains(index) }

    private func cancel(_ index: Int) {
        cancelled.insert(index)
        continuations.removeValue(forKey: index)?.resume(throwing: CancellationError())
    }
}

private actor MailSearchServiceProbe: MailSearchService {
    private(set) var searchRequests: [MailSearchRequest] = []
    private(set) var suggestionRequests: [MailSearchSuggestionRequest] = []
    private var searchContinuations: [Int: CheckedContinuation<MailSearchResponse, Error>] = [:]
    private(set) var cancelledSearches: Set<Int> = []
    private var queuedSuggestions: [Result<[MailSearchSuggestionSection], MailSearchError>] = []

    func requestCount() -> Int { searchRequests.count }
    func firstPageCount() -> Int { searchRequests.filter { $0.cursor == nil }.count }
    func request(at index: Int) -> MailSearchRequest { searchRequests[index] }
    func suggestionRequest(at index: Int) -> MailSearchSuggestionRequest { suggestionRequests[index] }

    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        let index = searchRequests.count
        searchRequests.append(request)
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                searchContinuations[index] = continuation
            }
        } onCancel: {
            Task { await self.cancelSearch(index) }
        }
    }

    func suggestions(
        _ request: MailSearchSuggestionRequest
    ) async throws -> [MailSearchSuggestionSection] {
        suggestionRequests.append(request)
        guard !queuedSuggestions.isEmpty else { return [] }
        return try queuedSuggestions.removeFirst().get()
    }

    func enqueueSuggestion(
        _ result: Result<[MailSearchSuggestionSection], MailSearchError>
    ) {
        queuedSuggestions.append(result)
    }

    func indexState() async -> MailSearchIndexState { .ready }
    func rebuildIndex() async throws {}
    func performMaintenanceIfDue(now _: Date) async throws {}

    func waitForSearchRequests(_ count: Int) async {
        while searchRequests.count < count { await Task.yield() }
    }

    func waitForSuggestionRequests(_ count: Int) async {
        while suggestionRequests.count < count { await Task.yield() }
    }

    func waitForCancelledSearches(_ count: Int) async {
        while cancelledSearches.count < count { await Task.yield() }
    }

    func completeSearch(_ index: Int, with response: MailSearchResponse) {
        searchContinuations.removeValue(forKey: index)?.resume(returning: response)
    }

    func failSearch(_ index: Int, with error: any Error) {
        searchContinuations.removeValue(forKey: index)?.resume(throwing: error)
    }

    private func cancelSearch(_ index: Int) {
        cancelledSearches.insert(index)
    }
}

private extension MailSearchAccount {
    static let fixture = MailSearchAccount(
        id: AccountID("account"),
        displayName: "Personal",
        email: "me@example.com"
    )
}

private extension MailSearchHit {
    static func fixtureConversation(
        id: String,
        bestMessageID: String = "best"
    ) -> MailSearchHit {
        .conversation(.init(
            stableID: "thread:\(id)",
            threadID: ThreadID(id),
            accountID: AccountID("account"),
            bestMatchingMessageID: MessageID(bestMessageID),
            subject: "Project",
            participants: ["Alex"],
            latestActivity: Date(timeIntervalSince1970: 1_720_000_000),
            snippet: try! MailSearchSnippet(text: "Project", highlights: []),
            matchingMessageCount: 1,
            totalMessageCount: 2,
            unreadMessageCount: 1,
            hasAttachments: false,
            hasDocuments: false
        ))
    }

    static func fixtureMessage(id: String) -> MailSearchHit {
        .message(.init(
            stableID: "message:\(id)",
            messageID: MessageID(id),
            threadID: ThreadID("thread-\(id)"),
            accountID: AccountID("account"),
            sender: EmailAddress("alex@example.com"),
            senderDisplayName: "Alex",
            recipients: [EmailAddress("me@example.com")],
            subject: "Project",
            sentAt: Date(timeIntervalSince1970: 1_720_000_000),
            snippet: try! MailSearchSnippet(text: "Project", highlights: []),
            isUnread: true,
            isFlagged: false,
            isDelegated: false,
            mailboxIDs: [MailboxID("inbox")],
            hasAttachments: false,
            hasDocuments: false
        ))
    }
}

private extension MailSearchResponse {
    static func fixtureConversation(id: String) -> MailSearchResponse {
        fixture(hits: [.fixtureConversation(id: id)])
    }

    static func fixtureMessage(id: String) -> MailSearchResponse {
        fixture(hits: [.fixtureMessage(id: id)])
    }

    static func fixture(
        hits: [MailSearchHit],
        nextCursor: String? = nil,
        bodySearch: MailSearchBodySearch? = nil
    ) -> MailSearchResponse {
        MailSearchResponse(
            parsedQuery: .init(
                expression: .term("project", prefix: true),
                tokens: [],
                canonicalQuery: "project"
            ),
            mode: hits.first.map {
                if case .conversation = $0 { return .conversations }
                return .messages
            } ?? .conversations,
            scope: .init(),
            hits: hits,
            nextCursor: nextCursor.map(MailSearchCursor.init(rawValue:)),
            indexRevision: "1",
            bodySearch: bodySearch
        )
    }
}

private extension MailSearchBodySearch {
    /// One account at its provider (`hosted.v1`).
    static func gmail(searched: Bool, starts: Bool = false) -> MailSearchBodySearch {
        MailSearchBodySearch(bodySearched: searched, startsChain: starts, accountIDs: [AccountID("account")], atProvider: true)
    }
}

/// A provider phase scripted per page call; each call waits until the test completes it.
private actor ProviderPhaseProbe: MailProviderPhaseSearching {
    private let accounts: [AccountID]
    private var accountRequests = 0
    private var requests: [MailSearchRequest] = []
    private var continuations: [Int: CheckedContinuation<MailSearchResponse, Error>] = [:]
    private var cancelled: Set<Int> = []

    init(accounts: [AccountID] = [AccountID("account")]) { self.accounts = accounts }

    func providerAccounts(in scope: MailSearchSelectionScope) async -> [AccountID] {
        accountRequests += 1
        return accounts
    }

    func page(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        let index = requests.count
        requests.append(request)
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuations[index] = $0 }
        } onCancel: {
            Task { await self.cancel(index) }
        }
    }

    func accountCalls() -> Int { accountRequests }
    func pageCount() -> Int { requests.count }
    func request(at index: Int) -> MailSearchRequest { requests[index] }
    func queries() -> [String] { requests.map(\.query) }
    func waitForPages(_ count: Int) async { while requests.count < count { await Task.yield() } }
    func waitForCancelled(_ count: Int) async { while cancelled.count < count { await Task.yield() } }
    func complete(_ index: Int, with response: MailSearchResponse) {
        continuations.removeValue(forKey: index)?.resume(returning: response)
    }

    private func cancel(_ index: Int) { cancelled.insert(index) }
}

/// The core's field grammar (`TestCoreGrammar`), which every view model here parses with.
private let grammar = TestCoreGrammar.searchQueryParser()

/// A field grammar that answers as the core's and records what it was asked.
private final class RecordingQueryParser: MailSearchQueryParsing, @unchecked Sendable {
    private let lock = NSLock()
    private var contexts: [String] = []
    private var tokens: [String] = []

    func suggestionContext(in query: String, selection: MailSearchTextRange) -> MailSearchSuggestionContext? {
        lock.withLock { contexts.append(query) }
        return grammar.suggestionContext(in: query, selection: selection)
    }

    func presentationTokens(in query: String) -> [MailSearchPresentationToken]? {
        lock.withLock { tokens.append(query) }
        return grammar.presentationTokens(in: query)
    }

    func parse(_ query: String) throws -> MailSearchParsedQuery {
        try grammar.parse(query)
    }

    func contextQueries() -> [String] { lock.withLock { contexts } }
    func tokenQueries() -> [String] { lock.withLock { tokens } }
}
