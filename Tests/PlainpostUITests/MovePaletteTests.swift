import PlainpostCore
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

/// V's folder picker: what a query shows and which row Return moves to.
final class MovePaletteTests: XCTestCase {
    private let account = AccountID("a1")

    private func folder(_ name: String, role: MailboxFolder.Role = .other) -> MailFolderRef {
        MailFolderRef(accountID: account, path: name, name: name, role: role)
    }

    private var folders: [MailFolderRef] {
        [folder("Archive", role: .archive), folder("Work"), folder("Receipts"), folder("Trash", role: .trash)]
    }

    func testMovePaletteFiltersByName() {
        var model = MovePaletteModel(folders: folders)
        XCTAssertEqual(model.visible.map(\.name), ["Archive", "Work", "Receipts", "Trash"])
        model.query = "wor"
        XCTAssertEqual(model.visible.map(\.name), ["Work"])
        model.query = "  RECE "
        XCTAssertEqual(model.visible.map(\.name), ["Receipts"], "case and surrounding spaces don't matter")
        model.query = "zzz"
        XCTAssertTrue(model.visible.isEmpty)
    }

    func testArrowsMoveTheHighlightWithinTheVisibleFolders() {
        var model = MovePaletteModel(folders: folders)
        XCTAssertEqual(model.highlighted?.name, "Archive")
        model.move(by: 1)
        XCTAssertEqual(model.highlighted?.name, "Work")
        model.move(by: 10)
        XCTAssertEqual(model.highlighted?.name, "Trash", "clamped at the end")
        model.move(by: -10)
        XCTAssertEqual(model.highlighted?.name, "Archive")
        model.move(by: 2)
        model.query = "r"
        XCTAssertEqual(model.highlighted?.name, model.visible.first?.name, "a new query starts at the top")
        model.query = "zzz"
        XCTAssertNil(model.highlighted)
    }
}
