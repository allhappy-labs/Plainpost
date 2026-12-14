import XCTest
@testable import PlainpostUI

final class MailboxWorkspaceNavigationTests: XCTestCase {
    private let overview = MailboxListContext.mailbox(destination: .smartInbox)

    @MainActor
    func testNativeSettledVisibilityOrderRestoresLeadingTargetAfterReaderBack() throws {
        let section = MailboxScrollSectionID.mailbox
        let items = [
            MailboxScrollItem(id: "message-a", sectionID: section),
            MailboxScrollItem(id: "message-b", sectionID: section),
            MailboxScrollItem(id: "message-c", sectionID: section),
        ]
        let runtime = MailboxScrollRuntime()
        let contextToken = runtime.installScrollContext(overview)
        runtime.updateOrderedItems(items)
        runtime.updateContentOffset(240)
        _ = runtime.updateVisibleIDs(
            ["message-b", "message-c"],
            using: contextToken
        )
        let request = try XCTUnwrap(
            runtime.requestSettledAnchorMeasurement(
                using: contextToken
            )
        )
        let capture = captureSettledMailboxScrollLocation(
            runtime: runtime,
            request: request,
            contextToken: contextToken,
            anchorViewportOffset: -14,
            selectedMessageID: "b"
        )
        guard case let .accepted(capturedLocation) = capture else {
            return XCTFail("Expected the current request to be accepted")
        }
        let location = try XCTUnwrap(capturedLocation)
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(location, for: overview)

        state.openReader(messageID: "b", from: overview)
        state.returnFromReader()
        state.prepareListRestoration(
            for: overview,
            availableItems: [
                .init(id: "message-inserted", sectionID: section),
                .init(id: "message-a", sectionID: section),
                .init(id: "message-b", sectionID: section),
                .init(id: "message-c", sectionID: section),
            ],
            availableMessageIDs: ["inserted", "a", "b", "c"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .anchor(
                id: "message-b",
                viewportOffset: -14,
                selectedMessageID: "b"
            )
        )
    }

    func testReaderBackRestoresExactOffsetWhenRowsAreUnchanged() {
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(
            MailboxScrollLocation(
                anchorID: "message-b",
                anchorViewportOffset: -14,
                contentOffsetY: 240,
                orderedIDs: ["message-a", "message-b", "message-c"],
                selectedMessageID: "b"
            ),
            for: overview
        )

        state.openReader(messageID: "b", from: overview)
        state.returnFromReader()
        state.prepareListRestoration(
            for: overview,
            availableScrollIDs: ["message-a", "message-b", "message-c"],
            availableMessageIDs: ["a", "b", "c"]
        )

        XCTAssertEqual(state.route, .list(overview))
        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .exact(contentOffsetY: 240, selectedMessageID: "b")
        )
    }

    func testReaderBackUsesNearestSurvivingNeighborWhenAnchorDisappears() {
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(
            MailboxScrollLocation(
                anchorID: "message-b",
                anchorViewportOffset: -12,
                contentOffsetY: 220,
                orderedIDs: ["message-a", "message-b", "message-c"],
                selectedMessageID: "b"
            ),
            for: overview
        )

        state.openReader(messageID: "b", from: overview)
        state.returnFromReader()
        state.prepareListRestoration(
            for: overview,
            availableScrollIDs: ["message-a", "message-c"],
            availableMessageIDs: ["a", "c"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .anchor(id: "message-c", viewportOffset: -12, selectedMessageID: nil)
        )
    }

    func testReaderBackUsesMountedUnreadListAfterSelectedRowStopsMatchingFilter() {
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(
            MailboxScrollLocation(
                anchorID: "message-b",
                anchorViewportOffset: -11,
                contentOffsetY: 210,
                orderedIDs: ["message-a", "message-b", "message-c"],
                selectedMessageID: "b"
            ),
            for: overview
        )

        state.openReader(messageID: "b", from: overview)
        state.returnFromReader()
        state.prepareListRestoration(
            for: overview,
            availableScrollIDs: ["message-a", "message-c"],
            availableMessageIDs: ["a", "c"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .anchor(id: "message-c", viewportOffset: -11, selectedMessageID: nil)
        )
    }

    func testReaderBackUsesMountedOrderAfterRowInsertionAndRetainsSelection() {
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(
            MailboxScrollLocation(
                anchorID: "message-b",
                anchorViewportOffset: -8,
                contentOffsetY: 190,
                orderedIDs: ["message-a", "message-b", "message-c"],
                selectedMessageID: "b"
            ),
            for: overview
        )

        state.openReader(messageID: "b", from: overview)
        state.returnFromReader()
        state.prepareListRestoration(
            for: overview,
            availableScrollIDs: [
                "message-new",
                "message-a",
                "message-b",
                "message-c",
            ],
            availableMessageIDs: ["new", "a", "b", "c"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .anchor(id: "message-b", viewportOffset: -8, selectedMessageID: "b")
        )
    }

    func testReturningToPriorMailboxQueuesItsSavedLocation() {
        let all = MailboxListContext.mailbox(destination: .allInboxes)
        var state = MailboxWorkspaceNavigationState(initialContext: all)
        state.save(.fixture(anchorID: "message-a", y: 180), for: all)

        state.showList(.mailbox(destination: .smartInbox))
        state.showList(all)
        state.prepareListRestoration(
            for: all,
            availableScrollIDs: ["message-a"],
            availableMessageIDs: ["a"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: all),
            .exact(contentOffsetY: 180, selectedMessageID: nil)
        )
    }

    func testVisibleListRefreshUsesNearestSurvivingAnchor() {
        var state = MailboxWorkspaceNavigationState(initialContext: overview)
        state.save(
            MailboxScrollLocation(
                anchorID: "message-b",
                anchorViewportOffset: -9,
                contentOffsetY: 160,
                orderedIDs: ["message-a", "message-b", "message-c"],
                selectedMessageID: "b"
            ),
            for: overview
        )

        state.prepareRefreshRestoration(
            for: overview,
            availableScrollIDs: ["message-a", "message-c"],
            availableMessageIDs: ["a", "c"]
        )

        XCTAssertEqual(
            state.consumeRestoration(for: overview),
            .anchor(id: "message-c", viewportOffset: -9, selectedMessageID: nil)
        )
    }

    @MainActor
    func testSidebarDestinationSetterCapturesActiveScrollBeforeMutation() throws {
        let runtime = activeScrollRuntime()
        var destination = PlainpostDestination.smartInbox
        var events: [String] = []
        var capturedLocation: MailboxScrollLocation?

        MailboxNavigationBoundarySetter.setDestination(
            from: destination,
            to: .archive,
            runtime: runtime,
            selectedMessageID: "c",
            capture: { location in
                events.append("capture-\(destination.rawValue)")
                capturedLocation = location
            },
            assign: { newDestination in
                events.append("assign-\(newDestination.rawValue)")
                destination = newDestination
            }
        )

        XCTAssertEqual(
            events,
            ["capture-smartInbox", "assign-archive"]
        )
        XCTAssertEqual(destination, .archive)
        let location = try XCTUnwrap(capturedLocation)
        XCTAssertEqual(location.anchorID, "message-c")
        XCTAssertEqual(location.contentOffsetY, 612)
        XCTAssertEqual(location.selectedMessageID, "c")
    }

    @MainActor
    private func activeScrollRuntime() -> MailboxScrollRuntime {
        let runtime = MailboxScrollRuntime()
        runtime.updateOrderedItems([
            .init(id: "message-a", sectionID: .mailbox),
            .init(id: "message-b", sectionID: .mailbox),
            .init(id: "message-c", sectionID: .mailbox),
        ])
        runtime.updateVisibleIDs(["message-b", "message-c"])
        runtime.updateContentOffset(420)
        runtime.updateAnchorViewportOffset(-7, for: "message-b")
        _ = runtime.capture(reason: .scrollSettled)

        runtime.updateVisibleIDs(["message-c"])
        runtime.updateContentOffset(612)
        return runtime
    }
}

private extension MailboxScrollLocation {
    static func fixture(anchorID: String, y: Double) -> Self {
        Self(
            anchorID: anchorID,
            anchorViewportOffset: 0,
            contentOffsetY: y,
            orderedIDs: [anchorID],
            selectedMessageID: nil
        )
    }
}
