import XCTest
@testable import PlainpostUI

/// The Mac's ⌘K compose palette: its shortcut table, filtering as you type, and Return.
final class ComposeCommandPaletteTests: XCTestCase {
    func testTheShortcutTable() {
        let table = Dictionary(uniqueKeysWithValues: ComposeCommand.allCases.map { ($0, $0.shortcut?.label) })
        XCTAssertEqual(table, [
            .remindMe: "⇧⌘H", .sendLater: "⇧⌘L", .insertSnippet: "⌘;", .addCc: "⇧⌘C", .addBcc: "⇧⌘B",
            .changeFrom: "⇧⌘F", .attach: "⇧⌘A", .ai: "⌘J", .sendSeparately: nil, .sendAndDone: "⇧⌘↩",
            .popOut: "⌥⌘↩", .discard: "⇧⌘,",
        ])
        let labels = ComposeCommand.allCases.compactMap(\.shortcut?.label)
        XCTAssertEqual(Set(labels).count, labels.count, "no two commands share a shortcut")
        XCTAssertFalse(labels.contains("⌘K"), "⌘K opens the palette itself")
        XCTAssertFalse(labels.contains("⌘↩"), "⌘↩ is Send")
    }

    func testAnEmptyQueryListsEveryAvailableCommandInOrder() {
        XCTAssertEqual(ComposeCommand.matching("", in: ComposeCommand.allCases), ComposeCommand.allCases)
        XCTAssertEqual(ComposeCommand.matching("  ", in: [.attach, .ai]), [.attach, .ai])
    }

    func testTypingFiltersByTitleWordsAndKeywords() {
        let all = ComposeCommand.allCases
        XCTAssertEqual(ComposeCommand.matching("send", in: all), [.sendLater, .sendSeparately, .sendAndDone, .changeFrom])
        XCTAssertEqual(ComposeCommand.matching("bcc", in: all), [.addBcc])
        XCTAssertEqual(ComposeCommand.matching("ADD CC", in: all), [.addCc])
        XCTAssertEqual(ComposeCommand.matching("parat", in: all), [.sendSeparately], "inside a title, from three letters")
        XCTAssertEqual(ComposeCommand.matching("schedule", in: all), [.sendLater])
        XCTAssertEqual(ComposeCommand.matching("templ", in: all), [.insertSnippet])
        XCTAssertEqual(ComposeCommand.matching("window", in: all), [.popOut])
        XCTAssertEqual(ComposeCommand.matching("remíndme", in: all), [], "words are matched, not squashed")
        XCTAssertEqual(ComposeCommand.matching("rémind", in: all), [.remindMe], "accents are ignored")
        XCTAssertEqual(ComposeCommand.matching("zzz", in: all), [])
    }

    func testOnlyAvailableCommandsAreOffered() {
        XCTAssertEqual(ComposeCommand.matching("send", in: [.attach, .sendSeparately]), [.sendSeparately])
    }

    func testArrowsMoveTheHighlightAndReturnRunsIt() {
        let all = ComposeCommand.allCases
        var state = ComposeCommandPaletteState()
        state.setQuery("add")
        XCTAssertEqual(state.entries(all), [.addCc, .addBcc, .attach])
        XCTAssertEqual(state.chosen(in: all), .addCc)
        state.move(by: 1, in: all)
        XCTAssertEqual(state.chosen(in: all), .addBcc)
        state.move(by: 5, in: all)
        XCTAssertEqual(state.chosen(in: all), .attach, "stops at the last row")
        state.move(by: -9, in: all)
        XCTAssertEqual(state.chosen(in: all), .addCc)
        state.move(by: 2, in: all)
        state.setQuery("add b")
        XCTAssertEqual(state.chosen(in: all), .addBcc, "typing starts again at the top")
        state.setQuery("nothing here")
        XCTAssertNil(state.chosen(in: all))
    }
}
