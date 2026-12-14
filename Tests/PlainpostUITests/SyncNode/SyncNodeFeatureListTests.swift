import Combine
import PlainpostCore
@testable import PlainpostUI
import XCTest

final class SyncNodeFeatureListTests: XCTestCase {
    func testAdvertisingListsTheFiveSpecRowsWithoutStates() {
        let list = SyncNodeFeatureList(mode: .advertise)
        XCTAssertEqual(list.rows.map(\.title), [
            "Send Later", "Follow-up reminders", "Remind Me",
            "Rules, snippets and writing style on all your devices", "Rules that run while your devices are off",
        ])
        XCTAssertTrue(list.rows.allSatisfy { $0.state == nil })
        XCTAssertTrue(list.rows.allSatisfy { !$0.detail.isEmpty && !$0.systemImage.isEmpty })
    }

    func testConnectedRowsSayOnOnlyWhenEveryCapabilityIsListed() {
        let list = SyncNodeFeatureList(mode: .connected(nodeFeatures: ["rules.v1", "scheduled_send.v1"]))
        let states = Dictionary(uniqueKeysWithValues: list.rows.map { ($0.id, $0.state) })
        XCTAssertEqual(states["send-later"], "On")
        XCTAssertEqual(states["follow-up"], "Needs a server update")
        XCTAssertEqual(states["synced-rules-templates"], "Needs a server update", "templates.v1 is missing")
        XCTAssertEqual(states["node-rules"], "On")
    }

    func testConnectedWithUnknownFeaturesShowsNoState() {
        XCTAssertTrue(SyncNodeFeatureList(mode: .connected(nodeFeatures: nil)).rows.allSatisfy { $0.state == nil })
    }

    /// The Mac runs Sync Node accounts too: its connected list says On like the iPhone's,
    /// with no "later update" caveat.
    func testTheConnectedListSaysOnWhereverItShows() {
        let list = SyncNodeFeatureList(mode: .connected(nodeFeatures: ["rules.v1", "scheduled_send.v1"]))
        XCTAssertEqual(list.rows.first { $0.id == "send-later" }?.state, "On")
        XCTAssertEqual(list.rows.count, 5)
    }
}

/// The enrolled iPhone page reads the device-wide list: it has no Node Settings model.
@MainActor
final class DeviceNodeFeatureSourcePageTests: XCTestCase {
    func testTheEnrolledIPhoneListSaysOnOnceTheNodeAnswers() async {
        let source = DeviceNodeFeatureSource {
            ["scheduled_send.v1", "follow_up.v1", "snooze.v1"]
        }
        var changes = 0
        let subscription = source.objectWillChange.sink { changes += 1 }
        defer { subscription.cancel() }
        XCTAssertTrue(SyncNodeFeatureList(mode: .connected(nodeFeatures: source.features))
            .rows.allSatisfy { $0.state == nil }, "nothing known yet")

        await source.refresh()

        XCTAssertGreaterThan(changes, 0, "the page re-renders when the list arrives")
        let states = Dictionary(uniqueKeysWithValues: SyncNodeFeatureList(
            mode: .connected(nodeFeatures: source.features)
        ).rows.map { ($0.id, $0.state) })
        XCTAssertEqual(states["send-later"], "On")
        XCTAssertEqual(states["follow-up"], "On")
        XCTAssertEqual(states["snooze"], "On")
        XCTAssertEqual(states["node-rules"], "Needs a server update")
    }
}
