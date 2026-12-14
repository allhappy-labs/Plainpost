@testable import PlainpostUI
import XCTest

final class MobileSwipeTutorialModelTests: XCTestCase {
    func testStepsAdvanceInOrder() {
        var model = MobileSwipeTutorialModel(aiIsOff: false)
        XCTAssertEqual(model.step, .remindMe)
        model.advance()
        XCTAssertEqual(model.step, .done)
        model.advance()
        XCTAssertEqual(model.step, .autoDrafts)
        model.advance()
        XCTAssertEqual(model.step, .recap)
        model.advance()
        XCTAssertEqual(model.step, .recap, "the recap is the end")
        XCTAssertTrue(model.isFinished)
    }

    func testChipStepOmittedWithAIOff() {
        var model = MobileSwipeTutorialModel(aiIsOff: true)
        model.advance()
        model.advance()
        XCTAssertEqual(model.step, .recap)
    }

    func testChipSwapsTheText() {
        var model = MobileSwipeTutorialModel(aiIsOff: false)
        XCTAssertEqual(model.draft, MobileSwipeTutorialModel.chips[0].text)
        model.choose(chip: 1)
        XCTAssertEqual(model.draft, MobileSwipeTutorialModel.chips[1].text)
    }
}
