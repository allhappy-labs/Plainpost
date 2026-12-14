#if os(macOS)
import AppKit
import XCTest
@testable import PlainpostUI

final class PaletteKeysTests: XCTestCase {
    func testArrowsReturnAndEscapeDriveThePalette() {
        XCTAssertEqual(PaletteKey.resolve(keyCode: 126, modifiers: [.function, .numericPad], isComposing: false), .up)
        XCTAssertEqual(PaletteKey.resolve(keyCode: 125, modifiers: [.function, .numericPad], isComposing: false), .down)
        XCTAssertEqual(PaletteKey.resolve(keyCode: 36, modifiers: [], isComposing: false), .submit)
        XCTAssertEqual(PaletteKey.resolve(keyCode: 76, modifiers: [], isComposing: false), .submit, "keypad Enter")
        XCTAssertEqual(PaletteKey.resolve(keyCode: 53, modifiers: [], isComposing: false), .close)
    }

    func testModifiedKeysTypingAndCompositionPass() {
        XCTAssertNil(PaletteKey.resolve(keyCode: 125, modifiers: [.command], isComposing: false), "⌘↓ stays the field's")
        XCTAssertNil(PaletteKey.resolve(keyCode: 125, modifiers: [.shift], isComposing: false))
        XCTAssertNil(PaletteKey.resolve(keyCode: 36, modifiers: [.option], isComposing: false))
        XCTAssertNil(PaletteKey.resolve(keyCode: 0, modifiers: [], isComposing: false), "letters are typed")
        XCTAssertNil(PaletteKey.resolve(keyCode: 36, modifiers: [], isComposing: true), "↩ finishes an input method's text")
        XCTAssertNil(PaletteKey.resolve(keyCode: 53, modifiers: [], isComposing: true), "Esc cancels it")
    }
}
#endif
