import XCTest
import PlainpostCore
@testable import PlainpostUI

/// The search suggestions' shared presenter (`MailSearchSuggestions`): what the Mac's popover and the iPhone's
/// compact list show, and what applying a suggestion does in each.
final class MailSearchSuggestionsTests: XCTestCase {
    private func item(_ title: String, insertion: String, range: MailSearchTextRange? = nil) -> MailSearchSuggestionItem {
        MailSearchSuggestionItem(id: title, title: title, detail: "", insertion: insertion, replacementRange: range)
    }

    func testCompactRowsOfferAskMailPeopleAttachmentsAndRecents() {
        let swiss = item("Swiss Post", insertion: "from:noreply@post.example ")
        let recent = item("parcel", insertion: "parcel")
        let rows = MailSearchSuggestions.compactRows(
            query: "parcel",
            sections: [MailSearchSuggestionSection(kind: .people, items: [swiss]),
                       MailSearchSuggestionSection(kind: .recent, items: [recent])],
            canAskMail: true
        )
        XCTAssertEqual(rows, [.person(swiss), .hasAttachment, .recent(recent), .askMail(query: "parcel")])
    }

    func testCompactRowsCapPeopleAtThreeAndRecentsAtFive() {
        let people = (1...5).map { item("p\($0)", insertion: "from:p\($0)") }
        let recents = (1...7).map { item("r\($0)", insertion: "r\($0)") }
        let rows = MailSearchSuggestions.compactRows(
            query: "", sections: [.init(kind: .recent, items: recents), .init(kind: .people, items: people)], canAskMail: true
        )
        XCTAssertEqual(rows, people.prefix(3).map(MailSearchSuggestionRow.person) + [.hasAttachment]
            + recents.prefix(5).map(MailSearchSuggestionRow.recent))
    }

    func testNoAskMailWithoutAProviderOrAQuery() {
        XCTAssertFalse(MailSearchSuggestions.compactRows(query: "parcel", sections: [], canAskMail: false).contains(.askMail(query: "parcel")))
        XCTAssertEqual(MailSearchSuggestions.compactRows(query: "  ", sections: [], canAskMail: true), [.hasAttachment])
    }

    func testHasAttachmentIsOfferedOnce() {
        XCTAssertFalse(MailSearchSuggestions.compactRows(query: "invoice has:attachment", sections: [], canAskMail: false)
            .contains(.hasAttachment))
        XCTAssertEqual(MailSearchSuggestions.addingFilter("has:attachment", to: "invoice"), "invoice has:attachment ")
        XCTAssertEqual(MailSearchSuggestions.addingFilter("has:attachment", to: " invoice  "), "invoice has:attachment ")
        XCTAssertEqual(MailSearchSuggestions.addingFilter("has:attachment", to: ""), "has:attachment ")
    }

    /// The popover's sections: recent, people, fields, filters, each kind once, empty ones dropped.
    func testOrderedSectionsFollowTheOrderAndDropEmptyOnes() {
        let sections: [MailSearchSuggestionSection] = [
            .init(kind: .filters, items: [item("f", insertion: "has:attachment")]),
            .init(kind: .people, items: []),
            .init(kind: .recent, items: [item("r", insertion: "r")]),
            .init(kind: .recent, items: [item("r2", insertion: "r2")]),
        ]
        XCTAssertEqual(MailSearchSuggestions.orderedSections(sections).map(\.kind), [.recent, .filters])
        XCTAssertEqual(MailSearchSuggestions.orderedSections(sections).first?.items.map(\.id), ["r"])
    }

    /// Without a caret (the iPhone) a suggestion replaces its range, or the whole query when it names none.
    func testApplyingWithoutACaretReplacesTheRangeOrTheQuery() {
        let person = item("Swiss Post", insertion: "from:noreply@post.example ", range: MailSearchTextRange(location: 0, length: 7))
        XCTAssertEqual(MailSearchSuggestions.applying(person, to: "from:sw").text, "from:noreply@post.example ")
        let partial = item("Swiss Post", insertion: "from:noreply@post.example", range: MailSearchTextRange(location: 8, length: 7))
        XCTAssertEqual(MailSearchSuggestions.applying(partial, to: "invoice from:sw").text, "invoice from:noreply@post.example")
        XCTAssertEqual(MailSearchSuggestions.applying(item("parcel", insertion: "parcel"), to: "par").text, "parcel")
    }

    /// At a caret (the Mac's field) a suggestion with a range replaces it; one without goes in at the caret,
    /// spaced from its neighbours. The Mac field's request applies a suggestion the same way.
    func testApplyingAtACaretInsertsThere() {
        let caret = NSRange(location: 7, length: 0)
        XCTAssertEqual(MailSearchSuggestions.applying(item("after", insertion: "after:"), to: "invoice", selection: caret).text,
                       "invoice after: ")
        let ranged = item("from", insertion: "from:alex", range: MailSearchTextRange(location: 0, length: 3))
        XCTAssertEqual(MailSearchSuggestions.applying(ranged, to: "fro invoice", selection: caret).text, "from:alex invoice")
        let request = MailSearchInsertionRequest(id: UUID(), suggestion: ranged)
        XCTAssertEqual(request.applied(to: "fro invoice", selection: caret),
                       MailSearchSuggestions.applying(ranged, to: "fro invoice", selection: caret))
    }

    /// Both apps' result rows mark the snippet's matches from these runs.
    func testHighlightRunsMarkTheMatches() throws {
        let snippet = try MailSearchSnippet(text: "Your parcel is out", highlights: [MailSearchTextRange(location: 5, length: 6)])
        let runs = MailSearchPresentation.highlightedRuns(for: snippet)
        XCTAssertEqual(runs.filter(\.isHighlighted).map(\.text), ["parcel"])
        XCTAssertEqual(runs.map(\.text).joined(), snippet.text)
    }

    func testAskMailCardTitleTrimsAndSkipsBlankQueries() {
        XCTAssertEqual(MailSearchAskMailCard.title(for: "  parcel  "), "Ask Mail about “parcel”")
        XCTAssertNil(MailSearchAskMailCard.title(for: ""))
        XCTAssertNil(MailSearchAskMailCard.title(for: "   \n\t "))
    }

    /// Mac suggestion popover appends Ask Mail after real suggestions when available and query is non-blank,
    /// supports ↑/↓ cycling into it, and resolves Return to `.askMail` without hijacking real suggestion items.
    func testPopoverSuggestionIDsAndReturnActionForAskMail() {
        let recent = item("parcel", insertion: "parcel")
        let sections = [MailSearchSuggestionSection(kind: .recent, items: [recent])]

        let ids = MailSearchPresentation.suggestionIDs(sections: sections, query: "parcel", canAskMail: true)
        XCTAssertEqual(ids, ["parcel", MailSearchAskMailCard.suggestionID])
        XCTAssertEqual(
            MailSearchSuggestionNavigator.move(from: "parcel", command: .down, ids: ids),
            MailSearchAskMailCard.suggestionID
        )
        XCTAssertEqual(
            MailSearchPresentation.actionForReturn(
                sections: sections, selectedID: MailSearchAskMailCard.suggestionID,
                isVisible: true, hit: nil, origin: .results, query: "parcel", canAskMail: true
            ),
            .askMail
        )

        // Omitted when unavailable, query is blank, or no real suggestions exist.
        XCTAssertEqual(MailSearchPresentation.suggestionIDs(sections: sections, query: "parcel", canAskMail: false), ["parcel"])
        XCTAssertEqual(MailSearchPresentation.suggestionIDs(sections: sections, query: "   ", canAskMail: true), ["parcel"])
        XCTAssertEqual(MailSearchPresentation.suggestionIDs(sections: [], query: "parcel", canAskMail: true), [])

        // Return does not trigger Ask Mail when hidden, unavailable, or blank.
        XCTAssertEqual(
            MailSearchPresentation.actionForReturn(
                sections: sections, selectedID: MailSearchAskMailCard.suggestionID,
                isVisible: false, hit: nil, origin: .results, query: "parcel", canAskMail: true
            ),
            .submitSearch
        )
        XCTAssertEqual(
            MailSearchPresentation.actionForReturn(
                sections: sections, selectedID: MailSearchAskMailCard.suggestionID,
                isVisible: true, hit: nil, origin: .results, query: "parcel", canAskMail: false
            ),
            .submitSearch
        )
        XCTAssertEqual(
            MailSearchPresentation.actionForReturn(
                sections: sections, selectedID: MailSearchAskMailCard.suggestionID,
                isVisible: true, hit: nil, origin: .results, query: "  ", canAskMail: true
            ),
            .submitSearch
        )

        // A real suggestion item takes precedence over the synthetic Ask Mail ID.
        let realAskMail = item(MailSearchAskMailCard.suggestionID, insertion: "ask-mail")
        let colliding = [MailSearchSuggestionSection(kind: .recent, items: [realAskMail])]
        XCTAssertEqual(
            MailSearchPresentation.actionForReturn(
                sections: colliding, selectedID: MailSearchAskMailCard.suggestionID,
                isVisible: true, hit: nil, origin: .results, query: "parcel", canAskMail: true
            ),
            .applySuggestion(realAskMail)
        )
    }

    /// Shared `MailSearchResultRowPresentation` formats VoiceOver label and state value once for both shells.
    func testSearchResultRowPresentationAccessibilityLabelAndValue() {
        let full = MailSearchResultRowPresentation(
            senderAddress: "noreply@post.example",
            senderName: "Swiss Post",
            subject: [MailSearchTextRun(text: "Parcel update", isHighlighted: false)],
            snippet: [],
            dateLabel: "10:30",
            isUnread: true,
            isFlagged: true,
            threadCount: 2,
            hasAttachments: true
        )
        XCTAssertEqual(full.accessibilityLabel, "Swiss Post, Parcel update")
        XCTAssertEqual(full.accessibilityValue, "Unread, Starred, Has attachment")

        let readPlain = MailSearchResultRowPresentation(
            senderAddress: "alex@example.com",
            senderName: "Alex",
            subject: [MailSearchTextRun(text: "Hello", isHighlighted: false)],
            snippet: [],
            dateLabel: "Yesterday",
            isUnread: false,
            isFlagged: false,
            threadCount: nil,
            hasAttachments: false
        )
        XCTAssertEqual(readPlain.accessibilityValue, "")

        let unreadOnly = MailSearchResultRowPresentation(
            senderAddress: "alex@example.com",
            senderName: "Alex",
            subject: [MailSearchTextRun(text: "Hello", isHighlighted: false)],
            snippet: [],
            dateLabel: "Yesterday",
            isUnread: true,
            isFlagged: false,
            threadCount: nil,
            hasAttachments: false
        )
        XCTAssertEqual(unreadOnly.accessibilityValue, "Unread")
    }

    /// Mac and iPhone share the search Ask Mail card, provider-search LoadingRow + identifier,
    /// highlighted text renderer, unread dot gutter, and a single iOS mode chip.
    func testMacAndIPhoneSearchParity() throws {
        let uiRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI")
        let searchViews = try String(contentsOf: uiRoot.appendingPathComponent("MailSearchViews.swift"), encoding: .utf8)
        let mobileSearch = try String(contentsOf: uiRoot.appendingPathComponent("Mobile/MobileSearchScreen.swift"), encoding: .utf8)

        XCTAssertTrue(searchViews.contains("MailSearchAskMailCard(query: query, action: askMail)"),
                      "Mac MailSearchResultList renders the shared Ask Mail card")
        XCTAssertTrue(searchViews.contains("MailSearchPresentation.showsAskMail(in: viewModel.state)"),
                      "Mac gates result-list Ask Mail on shared MailSearchPresentation.showsAskMail(in:)")
        XCTAssertTrue(mobileSearch.contains("MailSearchAskMailCard(query: search.query, action: askMail)"),
                      "iPhone MobileSearchScreen renders the shared Ask Mail card")
        XCTAssertTrue(mobileSearch.contains("MailSearchPresentation.showsAskMail(in: search.state)"),
                      "iPhone gates Ask Mail card on shared MailSearchPresentation.showsAskMail(in:)")
        XCTAssertFalse(mobileSearch.contains("Ask Mail about"),
                       "iPhone reuses shared MailSearchAskMailCard.title(for:) instead of duplicating copy")
        XCTAssertTrue(mobileSearch.contains("presentation.accessibilityValue"),
                      "iPhone reuses shared MailSearchResultRowPresentation.accessibilityValue")
        XCTAssertTrue(searchViews.contains("LoadingRow(isSearchingProvider ? PlainpostSyncCopy.searchingMoreMessages"),
                      "Mac uses shared LoadingRow for provider search")
        XCTAssertTrue(searchViews.contains("\"search.searching-older\""),
                      "Mac provider-search LoadingRow sets search.searching-older")
        XCTAssertTrue(mobileSearch.contains("LoadingRow(PlainpostSyncCopy.searchingMoreMessages)"),
                      "iPhone uses shared LoadingRow for provider search")
        XCTAssertTrue(mobileSearch.contains("\"search.searching-older\""),
                      "iPhone provider-search LoadingRow sets search.searching-older")
        XCTAssertTrue(searchViews.contains("MailSearchMatchRenderer.text(subject,"),
                      "Mac MailSearchHighlightedLine delegates to shared MailSearchMatchRenderer.text")
        XCTAssertTrue(mobileSearch.contains("MobileMailRow.unreadDotSize"),
                      "iPhone MobileSearchHitRow renders the leading unread dot")
        XCTAssertFalse(searchViews.contains("MailSearchModePicker"),
                       "orphaned MailSearchModePicker is removed")
    }
}
