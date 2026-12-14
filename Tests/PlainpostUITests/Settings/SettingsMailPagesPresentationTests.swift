import Foundation
import PlainpostCore
import PlainpostOperations
import XCTest
@testable import PlainpostUI

/// The shared words and states of Settings › Inbox, Privacy, Advanced and Calendars on the form kit (one test
/// covers both apps).
@MainActor
final class SettingsMailPagesPresentationTests: XCTestCase {
    func testASplitsSecondLineSaysWhenItIsAlsoInImportant() {
        let split = InboxSplit(id: InboxSplitID("label.work"), title: "Work", source: .label(id: "work"), position: 4,
                               alsoShowInImportant: true, updatedAt: Date())
        let rows = InboxSettingsSplitRow.rows(splits: [split], labels: [])
        XCTAssertEqual(rows[1].subtitle, "Label: Work · Also in Important")
        XCTAssertEqual(rows[0].subtitle, "Always first")
    }

    func testTheNotificationPermissionRowOffersOneActionByState() {
        let allowed = NotificationPermissionRowPresentation(.authorized)
        XCTAssertEqual(allowed.statusKind, .ok)
        XCTAssertNil(allowed.action)
        XCTAssertEqual(NotificationPermissionRowPresentation(.notDetermined).action, .allow)
        let denied = NotificationPermissionRowPresentation(.denied)
        XCTAssertEqual(denied.action, .openSettings)
        XCTAssertEqual(denied.statusKind, .attention)
        XCTAssertEqual(NotificationPermissionRowPresentation(nil), .unavailable, "no permission model reads as unavailable")
        XCTAssertNil(NotificationPermissionRowPresentation(.unavailable).action, "no button beside an unknown state")
    }

    func testContactsStatusKinds() {
        XCTAssertEqual(ContactsAccessAction.statusKind(for: .authorized), .ok)
        XCTAssertEqual(ContactsAccessAction.statusKind(for: .denied), .attention)
        XCTAssertEqual(ContactsAccessAction.statusKind(for: .notDetermined), .note)
        XCTAssertEqual(ContactsAccessAction.allow.title, "Allow Access")
    }

    func testAnOperationRowsStatusAndProgress() {
        func row(_ state: PlainpostOperationState, current: Int = 0, total: Int? = nil, partial: Bool = false) -> OperationActivityRowModel {
            OperationActivityRowModel(
                id: "j", title: "Organizing Smart Inbox", state: state, phase: "Classifying", detail: "", providerID: nil,
                modelID: nil, resultDetail: nil, isPartialFailure: partial, current: current, total: total,
                createdAt: Date(), updatedAt: Date())
        }
        XCTAssertEqual(OperationActivityPresentation.statusKind(row(.running)), .working)
        XCTAssertEqual(OperationActivityPresentation.statusKind(row(.paused)), .attention)
        XCTAssertEqual(OperationActivityPresentation.statusKind(row(.completed)), .ok)
        XCTAssertEqual(OperationActivityPresentation.statusKind(row(.completed, partial: true)), .attention)
        XCTAssertEqual(OperationActivityPresentation.subtitle(row(.running, current: 42, total: 100), now: Date()),
                       "Classifying · 42 of 100 · 42%")
        XCTAssertEqual(OperationActivityPresentation.subtitle(row(.running), now: Date()), "Classifying")
    }

    func testMailEngineCrashedIsCalledOut() {
        let crashed = MailEngineDiagnosticsPresentation(status: .crashed(Date()), recoveredErrors: 0, canShare: true)
        XCTAssertTrue(crashed.isCrashed)
        XCTAssertFalse(MailEngineDiagnosticsPresentation(status: .noCrashes, recoveredErrors: 0, canShare: false).isCrashed)
    }

    func testCopyCase() {
        XCTAssertEqual(GeneralSettingsCopy.replayTourButton, "Replay Tour")
        XCTAssertEqual(CustomizeActionsCopy.barTitle, "Conversation bar", "section headers are sentence case")
    }
}
