import Parley
import XCTest

final class ParleyReturnKeyTests: XCTestCase {
    func testMacReturnSendsAndShiftReturnAddsALine() {
        XCTAssertEqual(ParleyReturnKey.action(text: "Hi", isResponding: false, shift: false, platformSendsOnReturn: true), .send)
        XCTAssertEqual(ParleyReturnKey.action(text: "Hi", isResponding: false, shift: true, platformSendsOnReturn: true), .newline)
    }

    func testPhoneReturnAlwaysAddsALine() {
        XCTAssertEqual(ParleyReturnKey.action(text: "Hi", isResponding: false, shift: false, platformSendsOnReturn: false), .newline)
    }

    func testNothingSendsWhileRespondingOrEmpty() {
        XCTAssertEqual(ParleyReturnKey.action(text: "  \n", isResponding: false, shift: false, platformSendsOnReturn: true), .ignore)
        XCTAssertEqual(ParleyReturnKey.action(text: "Hi", isResponding: true, shift: false, platformSendsOnReturn: true), .ignore)
    }
}
