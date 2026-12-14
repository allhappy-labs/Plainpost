@testable import Parley
import SwiftUI
import XCTest

/// After a send the composer's field is empty and stays empty, even when the keyboard puts
/// the sent text back as it finishes its own edit.
@MainActor
final class ParleyComposerClearTests: XCTestCase {
    private final class Field { var text = "" }

    private func binding(_ field: Field) -> Binding<String> {
        Binding(get: { field.text }, set: { field.text = $0 })
    }

    private func nextTick() async {
        await withCheckedContinuation { continuation in DispatchQueue.main.async { continuation.resume() } }
    }

    func testTheFieldIsEmptyAtOnce() {
        let field = Field()
        field.text = "There are many other ones as well"
        ParleyComposer.clear(binding(field))
        XCTAssertEqual(field.text, "")
    }

    /// The keyboard commits its pending edit after the tap is handled, writing the sent text
    /// back; the composer clears once more on the next main-actor tick.
    func testTextTheKeyboardPutsBackIsClearedOnTheNextTick() async {
        let field = Field()
        field.text = "There are many other ones as well"
        ParleyComposer.clear(binding(field))
        field.text = "There are many other ones as well"   // the keyboard's late commit
        await nextTick()
        await nextTick()
        XCTAssertEqual(field.text, "")
    }

    /// Only that one tick clears: what the user types afterwards stays.
    func testTextTypedAfterwardsStays() async {
        let field = Field()
        field.text = "Sent"
        ParleyComposer.clear(binding(field))
        await nextTick()
        await nextTick()
        field.text = "Next question"
        await nextTick()
        await nextTick()
        XCTAssertEqual(field.text, "Next question")
    }
}

/// One line of text sits in the middle of the capsule's one-line height, whatever its height.
final class ParleyComposerLayoutTests: XCTestCase {
    func testOneLineIsCentredInTheCapsule() {
        XCTAssertEqual(ParleyComposer.verticalPadding(lineHeight: 17), (ParleyComposer.minHeight - 17) / 2)
        XCTAssertEqual(ParleyComposer.verticalPadding(lineHeight: 22), (ParleyComposer.minHeight - 22) / 2)
        #if os(macOS)
        XCTAssertEqual(ParleyComposer.minHeight, 40, "no taller than the window's other controls")
        #endif
        XCTAssertEqual(ParleyComposer.verticalPadding(lineHeight: 60), 0)
    }
}
