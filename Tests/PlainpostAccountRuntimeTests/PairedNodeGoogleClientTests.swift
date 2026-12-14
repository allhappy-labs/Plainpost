import Foundation
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostAccountRuntime

/// #76: the Google client a move or Sign In Again signs in with is the Node the code is for: the target membership's
/// paired Node, or the Node that serves the account.
final class PairedNodeGoogleClientTests: XCTestCase {
    private final class Asked: @unchecked Sendable {
        private let lock = NSLock()
        private var value: [CoreAPIV1.Request] = []
        func append(_ request: CoreAPIV1.Request) { lock.withLock { value.append(request) } }
        var requests: [CoreAPIV1.Request] { lock.withLock { value } }
    }

    private func ask(nodeAccountID: String? = nil, accountID: String? = nil) async throws -> CoreAPIV1.Request? {
        let asked = Asked()
        _ = try await CoreCalendarService.pairedNodeGoogleClientID(nodeAccountID: nodeAccountID, accountID: accountID) { request in
            asked.append(request)
            return .calendarCapabilitiesResult(.init(enabled: true, version: 1, providers: [.caldav], google: .init(configured: false)))
        }
        return asked.requests.first
    }

    func testAMoveAsksTheTargetMembershipsPairedNode() async throws {
        let request = try await ask(nodeAccountID: "member-2")
        XCTAssertEqual(request, .calendarCapabilities(.init(pairedNode: true, nodeAccountID: "member-2")))
    }

    func testSignInAgainAsksTheNodeServingTheAccount() async throws {
        let request = try await ask(nodeAccountID: "member-2", accountID: "acc-b")
        XCTAssertEqual(request, .calendarCapabilities(.init(accountID: "acc-b")))
    }

    func testWithoutAMembershipTheFirstNodeAnswers() async throws {
        let unnamed = try await ask()
        let empty = try await ask(nodeAccountID: "")
        XCTAssertEqual(unnamed, .calendarCapabilities(.init(pairedNode: true)))
        XCTAssertEqual(empty, .calendarCapabilities(.init(pairedNode: true)))
    }
}
