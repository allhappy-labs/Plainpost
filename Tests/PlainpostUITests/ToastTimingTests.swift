@testable import PlainpostUI
import XCTest

/// A toast with Undo stays longer while VoiceOver runs, so Undo can be reached.
final class ToastTimingTests: XCTestCase {
    func testOnlyAToastWithUndoUnderVoiceOverStaysLonger() {
        XCTAssertEqual(ToastTiming.dismissDelay(hasUndo: true, voiceOverRunning: false), .seconds(8))
        XCTAssertEqual(ToastTiming.dismissDelay(hasUndo: false, voiceOverRunning: true), .seconds(8))
        XCTAssertEqual(ToastTiming.dismissDelay(hasUndo: true, voiceOverRunning: true), .seconds(30))
    }
}
