import XCTest
import SwiftUI
@testable import PlainpostUI
#if os(macOS)
import AppKit
#endif

final class PlainpostTooltipTests: XCTestCase {
    /// Half a second into a hover, not the system's several; at once on the next control while
    /// one just showed.
    func testTooltipShowsAfterHalfASecondThenAtOnceAlongTheBar() {
        let now = Date(timeIntervalSinceReferenceDate: 1_000)
        XCTAssertEqual(PlainpostTooltipTiming.delay(lastHidden: nil, now: now), .milliseconds(500))
        XCTAssertEqual(PlainpostTooltipTiming.delay(lastHidden: now.addingTimeInterval(-0.3), now: now), .zero)
        XCTAssertEqual(PlainpostTooltipTiming.delay(lastHidden: now.addingTimeInterval(-2), now: now), .milliseconds(500))
    }

    /// The arrow's tip sits on the control: centred, or a control's half width in from the
    /// bubble's edge for a control on the window's edge, and never on a rounded corner.
    func testArrowTipLandsOnTheControl() {
        let arrow = CGSize(width: 12, height: 6)
        let rect = CGRect(x: 0, y: 0, width: 160, height: 30)
        func tipX(_ x: PlainpostTooltipShape.ArrowX) -> CGFloat {
            let path = PlainpostTooltipShape(arrowX: x, arrow: arrow, cornerRadius: 7).path(in: rect)
            var tip = CGPoint(x: 0, y: CGFloat.greatestFiniteMagnitude)
            path.forEach { element in
                if case .line(let point) = element, point.y < tip.y { tip = point }
            }
            return tip.x
        }
        XCTAssertEqual(tipX(.center), 80)
        XCTAssertEqual(tipX(.fromTrailing(14)), 146)
        XCTAssertEqual(tipX(.fromLeading(14)), 14)
        // Too close to the edge for the arrow's base: it stops where the corner ends.
        XCTAssertEqual(tipX(.fromLeading(2)), 13)
    }

    #if os(macOS)
    /// ⌘ held alone (or ⌥) shows each control's key; a chord on its way doesn't.
    func testHoldingCommandOrOptionAloneRevealsKeys() {
        XCTAssertTrue(ConversationKeyReveal.reveals(.command))
        XCTAssertTrue(ConversationKeyReveal.reveals(.option))
        XCTAssertFalse(ConversationKeyReveal.reveals([.command, .shift]))
        XCTAssertFalse(ConversationKeyReveal.reveals([.command, .option]))
        XCTAssertFalse(ConversationKeyReveal.reveals([]))
    }

    /// Focus given to an empty recipients field selects its invisible sentinel: the selection
    /// becomes a caret at the end, so the field shows it has the keyboard. A click's caret, and
    /// a field without the sentinel, are left alone.
    @MainActor
    func testFocusedEmptyRecipientFieldShowsCaret() {
        let editor = NSTextView()
        editor.isFieldEditor = true
        editor.string = ChipTokenSentinel.character
        editor.setSelectedRange(NSRange(location: 0, length: 1))
        ChipTokenSentinel.placeCaretAtEnd(in: editor)
        XCTAssertEqual(editor.selectedRange(), NSRange(location: 1, length: 0))

        editor.string = ChipTokenSentinel.character + "ann"
        editor.setSelectedRange(NSRange(location: 2, length: 0))
        ChipTokenSentinel.placeCaretAtEnd(in: editor)
        XCTAssertEqual(editor.selectedRange(), NSRange(location: 2, length: 0))

        editor.string = "Subject"
        editor.setSelectedRange(NSRange(location: 0, length: 7))
        ChipTokenSentinel.placeCaretAtEnd(in: editor)
        XCTAssertEqual(editor.selectedRange(), NSRange(location: 0, length: 7))
    }
    #endif
}
