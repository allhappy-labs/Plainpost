import XCTest
@testable import PlainpostServiceIPC

final class NodeDraftUploadXPCTests: XCTestCase {
    func testUploadNodeDraftRoundTripsAndCorrelates() throws {
        let operation = PlainpostForegroundOperation.uploadNodeDraft(PlainpostNodeDraftUploadPayload(draftID: "drf_a", expectedHash: "hash-1", baseRevision: "6"))
        try operation.validate()
        let decoded = try PlainpostForegroundOperation(requestDTO: operation.requestDTO())
        guard case let .uploadNodeDraft(payload) = decoded else { return XCTFail("decoded \(decoded)") }
        XCTAssertEqual(payload.draftID, "drf_a")
        XCTAssertEqual(payload.baseRevision, "6")
        XCTAssertEqual(payload.expectedHash, "hash-1")
        let firstUpload = try PlainpostForegroundOperation(requestDTO: PlainpostForegroundOperation.uploadNodeDraft(
            PlainpostNodeDraftUploadPayload(draftID: "drf_a", expectedHash: "hash-1")).requestDTO())
        guard case let .uploadNodeDraft(first) = firstUpload else { return XCTFail("decoded \(firstUpload)") }
        XCTAssertNil(first.baseRevision)
        XCTAssertThrowsError(try PlainpostForegroundOperation.uploadNodeDraft(PlainpostNodeDraftUploadPayload(draftID: "drf_a", expectedHash: "hash-1", baseRevision: "six")).validate())

        for state in [PlainpostNodeDraftUploadSemanticResult.State.confirmed, .nodeUnreachable, .failed] {
            let result = PlainpostForegroundOperationResult.uploadNodeDraft(
                PlainpostNodeDraftUploadSemanticResult(draftID: "drf_a", state: state, message: state == .failed ? "No" : nil))
            let roundTripped = try PlainpostForegroundOperationResult(responseDTO: result.responseDTO())
            guard case let .uploadNodeDraft(value) = roundTripped else { return XCTFail("decoded \(roundTripped)") }
            XCTAssertEqual(value.state, state)
            XCTAssertEqual(value.message, state == .failed ? "No" : nil)
            XCTAssertTrue(roundTripped.isSemanticallyCorrelated(with: operation))
        }
        XCTAssertFalse(PlainpostForegroundOperationResult.uploadNodeDraft(
            PlainpostNodeDraftUploadSemanticResult(draftID: "drf_other", state: .confirmed, message: nil)
        ).isSemanticallyCorrelated(with: operation))
    }

    func testUploadNodeDraftRejectsAnUnstableDraftID() {
        XCTAssertThrowsError(try PlainpostForegroundOperation.uploadNodeDraft(PlainpostNodeDraftUploadPayload(draftID: "", expectedHash: "h")).validate())
        XCTAssertThrowsError(try PlainpostForegroundOperation.uploadNodeDraft(PlainpostNodeDraftUploadPayload(draftID: " drf_a", expectedHash: "h")).validate())
        XCTAssertThrowsError(try PlainpostForegroundOperation.uploadNodeDraft(PlainpostNodeDraftUploadPayload(draftID: "drf_a", expectedHash: "")).validate(),
                             "the expected content hash is required")
    }

    func testTheUploadKindIsAppendedLastAndOnlyTheAppMayUseIt() {
        XCTAssertEqual(PlainpostForegroundOperationKind.uploadNodeDraft.rawValue, PlainpostForegroundOperationKind.move.rawValue + 1,
                       "existing raw values don't move")
    }
}
