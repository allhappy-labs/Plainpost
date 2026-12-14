import XCTest
@testable import PlainpostUI

final class RecipientTokenModelTests: XCTestCase {
    func testTypedTextSplitsIntoTokensAndFragment() {
        let model = RecipientTokenModel(text: "a@x.example, b@y.example, ma")
        XCTAssertEqual(model.tokens.map(\.address), ["a@x.example", "b@y.example"])
        XCTAssertEqual(model.fragment, "ma")
        XCTAssertEqual(model.text, "a@x.example, b@y.example, ma")
    }

    func testPrefilledTextIsAllTokens() {
        let model = RecipientTokenModel.prefilled("alice@example.com; bob@example.com,carol@example.com\ndan@example.com;")
        XCTAssertEqual(model.tokens.map(\.address), ["alice@example.com", "bob@example.com", "carol@example.com", "dan@example.com"])
        XCTAssertEqual(model.fragment, "")
        XCTAssertEqual(model.text, "alice@example.com, bob@example.com, carol@example.com, dan@example.com, ")
    }

    func testAPastedMixedListSplitsIntoAChipEach() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("a@x.example; B <b@y.example>\n c")
        XCTAssertEqual(model.tokens.map(\.address), ["a@x.example", "b@y.example", "c"])
        XCTAssertEqual(model.tokens.map(\.name), [nil, "B", nil], "a pasted name stays the chip's name")
        XCTAssertEqual(model.tokens.map(\.isValid), [true, true, false], "a word that isn't an address is a red chip to fix")
        XCTAssertEqual(model.fragment, "")
        XCTAssertEqual(model.text, "a@x.example, B <b@y.example>, c, ", "the composer's text keeps the name")
    }

    func testAPastedLineListBecomesTokens() {
        // A single-line field turns the line breaks of a list from Notes into spaces.
        var model = RecipientTokenModel(text: "")
        model.setFragment("info@eugenmorfpodo.ch info@freipodologie.ch\nthird@c.example")
        XCTAssertEqual(model.tokens.map(\.address), ["info@eugenmorfpodo.ch", "info@freipodologie.ch", "third@c.example"])
    }

    func testWordsBeforeAnAddressNameIt() {
        let entries = RecipientTokenModel.listEntries("Maria Lopez maria@lopez.example, \"Tom O\" <tom@okafor.example>")
        XCTAssertEqual(entries, [
            RecipientToken(address: "maria@lopez.example", name: "Maria Lopez"),
            RecipientToken(address: "tom@okafor.example", name: "Tom O"),
        ])
    }

    func testInvalidAddressesAreFlagged() {
        XCTAssertTrue(RecipientToken(address: "ada@example.com", name: nil).isValid)
        for invalid in ["ada", "ada@", "@example.com", "ada@example", "ada lovelace@example.com"] {
            XCTAssertFalse(RecipientToken(address: invalid, name: nil).isValid, invalid)
        }
    }

    func testCommaSemicolonOrSpaceAfterAnAddressCommits() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("bob@x.example,")
        model.setFragment("carol@y.example;")
        model.setFragment("dan@z.example ")
        XCTAssertEqual(model.tokens.map(\.address), ["bob@x.example", "carol@y.example", "dan@z.example"])
        model.setFragment("Maria ")
        XCTAssertEqual(model.fragment, "Maria ", "a space inside a name keeps typing")
    }

    func testACommaAfterAPartialNameAcceptsTheTopSuggestion() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("mar,", accepting: { typed in
            typed == "mar" ? ("maria.chen@northwind.example", "Maria Chen") : nil
        })
        XCTAssertEqual(model.tokens, [RecipientToken(address: "maria.chen@northwind.example", name: "Maria Chen")])
        XCTAssertEqual(model.fragment, "")
    }

    func testAFullAddressWinsOverASuggestion() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("bob@x.com")
        model.submit(accepting: { _ in ("bob@x.company.example", nil) })
        XCTAssertEqual(model.tokens.map(\.address), ["bob@x.com"], "Return keeps exactly what was typed when it's an address")
    }

    func testReturnWithoutASuggestionMakesARedChip() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("nobody")
        model.submit()
        XCTAssertEqual(model.tokens.map(\.address), ["nobody"])
        XCTAssertFalse(model.tokens[0].isValid)
    }

    func testDuplicatesMergeIgnoringCase() {
        var model = RecipientTokenModel(text: "")
        model.commit("Tom@Okafor.example")
        model.commit("tom@okafor.example")
        XCTAssertEqual(model.tokens.map(\.address), ["Tom@Okafor.example"])
        XCTAssertEqual(model.excluded, ["tom@okafor.example"])
    }

    func testATapSelectsThenRemoveIsTheSecondStep() {
        var model = RecipientTokenModel.prefilled("a@x.example, b@y.example")
        model.removeSelected()
        XCTAssertEqual(model.tokens.count, 2, "nothing selected, nothing removed")
        model.toggleSelection("a@x.example")
        XCTAssertEqual(model.tokens.count, 2, "one tap never removes a recipient")
        model.removeSelected()
        XCTAssertEqual(model.tokens.map(\.address), ["b@y.example"])
        XCTAssertNil(model.selected)
    }

    func testEditPutsAChipBackToTypeOn() {
        var model = RecipientTokenModel.prefilled("a@x.example, typo@y")
        model.edit("typo@y")
        XCTAssertEqual(model.tokens.map(\.address), ["a@x.example"])
        XCTAssertEqual(model.fragment, "typo@y")
    }

    func testMovingAChipBetweenFields() {
        let moved = RecipientTokenModel.move("B@Y.example", from: "a@x.example, b@y.example, ", to: "c@z.example")
        XCTAssertEqual(moved.source, "a@x.example, ")
        XCTAssertEqual(moved.destination, "c@z.example, b@y.example, ")

        let missing = RecipientTokenModel.move("nobody@x.example", from: "a@x.example", to: "")
        XCTAssertEqual(missing.source, "a@x.example", "a token that isn't there moves nothing")
        XCTAssertEqual(missing.destination, "")

        let duplicate = RecipientTokenModel.move("a@x.example", from: "a@x.example", to: "A@x.example")
        XCTAssertEqual(duplicate.source, "")
        XCTAssertEqual(duplicate.destination, "A@x.example, ", "a field already holding the address keeps one")
    }

    func testTheChipShowsTheNameOrTheAddressAndAnInitial() {
        XCTAssertEqual(RecipientToken(address: "maria@northwind.example", name: "Maria Chen").displayName, "Maria Chen")
        XCTAssertEqual(RecipientToken(address: "maria@northwind.example", name: "Maria Chen").initial, "M")
        XCTAssertEqual(RecipientToken(address: "zed@example.com", name: nil).initial, "Z")
    }
}

final class RecipientTokenModelEchoTests: XCTestCase {
    /// The text field hands "mar," back once more after the comma's commit cleared it: the
    /// echo must not add a second, red "mar" chip.
    func testTheFieldEchoingACommittedCommaAddsNoStrayChip() {
        var model = RecipientTokenModel(text: "")
        let suggest: RecipientTokenModel.Suggest = { typed in
            typed == "mar" ? ("maria.chen@northwind.example", "Maria Chen") : nil
        }
        for typed in ["m", "ma", "mar", "mar,", "mar,"] { model.setFragment(typed, accepting: suggest) }
        XCTAssertEqual(model.tokens, [RecipientToken(address: "maria.chen@northwind.example", name: "Maria Chen")])
        XCTAssertTrue(model.tokens.allSatisfy(\.isValid), "no stray red chip")
        XCTAssertEqual(model.fragment, "")

        model.setFragment("t", accepting: suggest)
        XCTAssertEqual(model.fragment, "t", "typing on after the echo works as usual")
    }

    func testAnEchoedPasteAddsNothingTwice() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("a@x.example, b@y.example")
        model.setFragment("a@x.example, b@y.example")
        XCTAssertEqual(model.tokens.map(\.address), ["a@x.example", "b@y.example"])
    }
}

final class RecipientTokenModelBackspaceTests: XCTestCase {
    func testBackspaceWithNothingTypedDeletesTheLastTokenWhole() {
        var model = RecipientTokenModel.prefilled("Ann <ann@x.example>, ben@y.example")
        model.deleteBackward()
        XCTAssertEqual(model.tokens.map(\.address), ["ann@x.example"])
        model.deleteBackward()
        XCTAssertTrue(model.tokens.isEmpty)
        model.deleteBackward()
        XCTAssertTrue(model.tokens.isEmpty)
    }

    func testBackspaceDeletesTheSelectedTokenFirst() {
        var model = RecipientTokenModel.prefilled("ann@x.example, ben@y.example")
        model.toggleSelection("ann@x.example")
        model.deleteBackward()
        XCTAssertEqual(model.tokens.map(\.address), ["ben@y.example"])
        XCTAssertNil(model.selected)
    }

    func testKeystrokesAfterAnEchoedCommitAreTypingNotAnotherRecipient() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("ada@x.example,")
        model.setFragment("ada@x.example,b")
        XCTAssertEqual(model.tokens.map(\.address), ["ada@x.example"])
        XCTAssertEqual(model.fragment, "b")
    }

    /// The field can hand back a stale echo (the name without its comma) before the committed
    /// text with the next keystroke after it: the keystroke is still typing, not a red chip.
    func testAStaleEchoThenTheNextKeystrokeIsStillTyping() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("ada@x.example,")
        model.setFragment("ada@x.example")
        model.setFragment("ada@x.example,b")
        XCTAssertEqual(model.tokens.map(\.address), ["ada@x.example"])
        XCTAssertEqual(model.fragment, "b")
    }

    /// Two names echoed back with a keystroke after them: still typing, nothing added twice.
    func testAnEchoOfSeveralNamesThenAKeystrokeIsStillTyping() {
        var model = RecipientTokenModel.prefilled("a@x.example, b@y.example")
        model.setFragment("a@x.example, b@y.example, c")
        XCTAssertEqual(model.tokens.map(\.address), ["a@x.example", "b@y.example"])
        XCTAssertEqual(model.fragment, "c")
    }

    func testBackspaceLeavesTokensAloneWhileSomethingIsTyped() {
        var model = RecipientTokenModel.prefilled("ann@x.example")
        model.setFragment("be")
        model.deleteBackward()
        XCTAssertEqual(model.tokens.map(\.address), ["ann@x.example"])
    }
}

final class RecipientTokenModelQuotingTests: XCTestCase {
    func testACommaInsideAQuotedNameDoesNotSplitIt() {
        var model = RecipientTokenModel(text: "")
        model.setFragment("\"Doe, John\" <j@x.com>, ada@example.com")
        XCTAssertEqual(model.tokens, [
            RecipientToken(address: "j@x.com", name: "Doe, John"),
            RecipientToken(address: "ada@example.com", name: nil),
        ])
    }

    func testSeparatorsInsideAngleBracketsStayPut() {
        XCTAssertEqual(RecipientTokenModel.listParts("Ann <a,b@x.com>; c@y.com"), ["Ann <a,b@x.com>", " c@y.com"])
    }
}
