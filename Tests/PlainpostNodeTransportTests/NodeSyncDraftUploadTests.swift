import CryptoKit
import Foundation
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

/// Draft uploads (a save over the inline cap) and held drafts read in pieces.
final class NodeSyncDraftUploadTests: XCTestCase {
    private static let logical = LogicalMailboxID(rawValue: Data(repeating: 7, count: 32))!

    func testAReferencedSaveSignsTheDigestNotTheBytes() throws {
        let digest = Data(SHA256.hash(data: Data("x".utf8)))
        let variant = NodeSyncOperationVariant.saveDraftReference(
            draftID: "drf_photo", expectedRevision: "0", rfc5322Digest: digest, rfc5322Bytes: 600_000,
            bcc: ["boss@example.test"], bodyMarkdown: "**Hi**")
        let unsigned = try NodeSyncUnsignedOperation(
            accountID: "aaaaaaaa-bbbb-cccc-8ddd-eeeeeeeeeeee", authorityEpoch: "1", clientID: "11111111-2222-4333-8444-555555555555",
            idempotencyKey: "save-photo", issuedAt: "2026-10-25T11:11:14Z", logicalMailboxID: Self.logical,
            nodeID: "99999999-8888-4777-8666-555555555555", operation: variant, trustEpoch: "1")
        let encoded = try NodeSyncCodec.encodeOperation(try NodeSyncOperation(unsigned: unsigned, signature: Data(repeating: 1, count: 64)))
        XCTAssertEqual(try NodeSyncCodec.decodeOperation(encoded).unsigned.operation, variant)
        let text = String(decoding: encoded, as: UTF8.self)
        XCTAssertTrue(text.contains(#""rfc5322Bytes":600000,"rfc5322Digest":""#), text)
        XCTAssertFalse(text.contains(#""rfc5322":"#))
        XCTAssertEqual(variant.draftSave?.expectedRevision, "0")
    }

    func testAReferencedSaveIsBoundedLikeTheNodes() {
        let digest = Data(repeating: 3, count: 32)
        func valid(_ bytes: Int, markdown: String? = nil, digest: Data = digest) -> Bool {
            NodeSyncValidation.operationVariant(.saveDraftReference(draftID: "d", expectedRevision: "0", rfc5322Digest: digest,
                                                                    rfc5322Bytes: bytes, bodyMarkdown: markdown))
        }
        XCTAssertTrue(valid(NodeSyncLimits.maximumUploadedDraftBytes))
        XCTAssertFalse(valid(NodeSyncLimits.maximumUploadedDraftBytes + 1))
        XCTAssertFalse(valid(0))
        XCTAssertFalse(valid(10, digest: Data(repeating: 3, count: 31)))
        XCTAssertTrue(valid(10, markdown: String(repeating: "a", count: NodeSyncLimits.maximumReferencedDraftMarkdownBytes)))
        XCTAssertFalse(valid(10, markdown: String(repeating: "a", count: NodeSyncLimits.maximumReferencedDraftMarkdownBytes + 1)))
        XCTAssertFalse(valid(10, markdown: ""))
    }

    func testBothBytesAndDigestOrNeitherIsInvalid() throws {
        let base = #"{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":1"#
        for operation in [base + #","rfc5322":"eA","rfc5322Digest":"\#(String(repeating: "A", count: 43))"}"#, base + "}"] {
            let raw = #"{"accountID":"aaaaaaaa-bbbb-cccc-8ddd-eeeeeeeeeeee","actor":{"origin":"human"},"authorityEpoch":"1","clientID":"11111111-2222-4333-8444-555555555555","idempotencyKey":"k","issuedAt":"2026-10-25T11:11:14Z","kind":"node-sync.operation.v2","logicalMailboxID":"\#(try NodeSyncCodec.encodeLogicalMailboxID(Self.logical))","nodeID":"99999999-8888-4777-8666-555555555555","operation":\#(operation),"signature":"\#(String(repeating: "A", count: 86))","trustEpoch":"1"}"#
            XCTAssertThrowsError(try NodeSyncCodec.decodeOperation(Data(raw.utf8)), operation)
        }
    }

    func testAnUploadSendsOnlyWhatTheNodeIsMissingAndReturnsTheDigest() async throws {
        let content = Data((0..<1_300_000).map { UInt8($0 % 251) })
        let node = UploadNode(alreadyHas: NodeSyncLimits.draftUploadChunkBytes)
        let digest = try await NodeSyncClient(sender: node).uploadDraftContent(content)
        XCTAssertEqual(digest, Data(SHA256.hash(data: content)))
        let offsets = await node.chunkOffsets
        XCTAssertEqual(offsets, [524_288, 1_048_576], "the first piece was already there")
        let stored = await node.stored
        XCTAssertEqual(stored, content.subdata(in: NodeSyncLimits.draftUploadChunkBytes..<content.count))
    }

    func testAnOlderNodeAnswers404ToAnUpload() async throws {
        let node = UploadNode(alreadyHas: 0, routes: false)
        do {
            _ = try await NodeSyncClient(sender: node).uploadDraftContent(Data(repeating: 1, count: 300_000))
            XCTFail("no upload routes")
        } catch let error as NodeSyncClientError {
            XCTAssertEqual(error, .notFound)
        }
    }

    func testALargeHeldDraftIsReadInPiecesAndChecked() async throws {
        let rfc5322 = Data(("From: me@x.test\r\nTo: ada@x.test\r\nMessage-ID: <a@x>\r\n\r\n" + String(repeating: "QUJD", count: 300_000)).utf8)
        let held = try NodeSyncHeldDraft(draftID: "drf_photo", revision: "4", rfc5322: rfc5322, bodyMarkdown: "Photo")
        let node = HeldDraftNode(held: held)
        let read = try await NodeSyncClient(sender: node).heldDraft(id: "drf_photo", logicalMailboxID: Self.logical)
        XCTAssertEqual(read, held)
        let offsets = await node.chunkOffsets
        XCTAssertEqual(offsets, [0, 524_288, 1_048_576])

        // Bytes that don't match the digest the read named are refused.
        await node.corrupt()
        do {
            _ = try await NodeSyncClient(sender: node).heldDraft(id: "drf_photo", logicalMailboxID: Self.logical)
            XCTFail("corrupt bytes")
        } catch let error as NodeSyncClientError {
            XCTAssertEqual(error, .invalidResponse)
        }
    }

    /// A piece of up to 512 KiB gets two minutes on a slow link; other requests keep 20 s.
    func testPiecesGetALongerTimeoutThanOtherRequests() throws {
        XCTAssertEqual(NodeTLSClient.transferTimeout(method: "POST", path: "/v1/draft-uploads/chunk"), 120)
        XCTAssertEqual(NodeTLSClient.transferTimeout(method: "POST", path: "/v1/held-drafts/chunk"), 120)
        XCTAssertNil(NodeTLSClient.transferTimeout(method: "POST", path: "/v1/draft-uploads/read"))
        XCTAssertNil(NodeTLSClient.transferTimeout(method: "POST", path: "/v1/mutations"))
        var piece = URLRequest(url: URL(string: "https://node.example.ts.net/v1/draft-uploads/chunk")!)
        piece.httpMethod = "POST"
        XCTAssertTrue(URLSessionNodeHTTPTransport.usesTransferSession(piece))
        piece.url = URL(string: "https://node.example.ts.net/v1/mutations")!
        XCTAssertFalse(URLSessionNodeHTTPTransport.usesTransferSession(piece))
    }

    func testASmallHeldDraftIsStillReadInline() throws {
        let held = try NodeSyncHeldDraft(draftID: "drf_a", revision: "2", rfc5322: Data("From: a@x\r\n\r\nHi".utf8))
        XCTAssertEqual(try NodeSyncPlatformCodec.decodeHeldDraft(try NodeSyncPlatformCodec.encodeHeldDraft(held)), held)
        XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeHeldDraft(try NodeSyncPlatformCodec.encodeHeldDraftReference(held)),
                             "a reference is no inline draft")
    }
}

/// A Node taking draft uploads in pieces; `alreadyHas` bytes are there from an earlier try.
private actor UploadNode: NodeSessionRequestSending {
    private(set) var stored = Data()
    private(set) var chunkOffsets: [Int] = []
    private let routes: Bool
    private var prefix: Int

    init(alreadyHas prefix: Int, routes: Bool = true) {
        self.prefix = prefix
        self.routes = routes
    }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let url = URL(string: "https://node.example.ts.net")!
        guard routes else { return NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data()) }
        struct Request: Decodable { let chunk: String?; let digest: String; let offset: Int?; let totalBytes: Int }
        let request = try JSONDecoder().decode(Request.self, from: body)
        let digest = try XCTUnwrap(NodeSyncCodec.decodeBase64URLForPlatform(request.digest))
        if path == NodeSyncPlatformCodec.draftUploadChunkPath, let chunk = request.chunk, let offset = request.offset {
            let piece = try XCTUnwrap(NodeSyncCodec.decodeBase64URLForPlatform(chunk))
            chunkOffsets.append(offset)
            stored.append(piece)
            prefix = offset + piece.count
        }
        let status = NodeSyncDraftUploadStatus(digest: digest, receivedBytes: prefix, totalBytes: request.totalBytes)
        return NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: try NodeSyncPlatformCodec.encodeDraftUploadStatus(status))
    }
}

/// A Node holding one large draft: the read names its digest, the pieces carry its bytes.
private actor HeldDraftNode: NodeSessionRequestSending {
    private let held: NodeSyncHeldDraft
    private var content: Data
    private(set) var chunkOffsets: [Int] = []

    init(held: NodeSyncHeldDraft) {
        self.held = held
        content = held.rfc5322
    }

    func corrupt() {
        content[content.count - 1] ^= 1
        chunkOffsets = []
    }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let url = URL(string: "https://node.example.ts.net")!
        if path == NodeSyncPlatformCodec.heldDraftReadPath {
            return NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: try NodeSyncPlatformCodec.encodeHeldDraftReference(held))
        }
        struct Request: Decodable { let offset: Int; let revision: String }
        let request = try JSONDecoder().decode(Request.self, from: body)
        XCTAssertEqual(request.revision, held.revision)
        chunkOffsets.append(request.offset)
        let end = min(request.offset + NodeSyncLimits.draftUploadChunkBytes, content.count)
        let chunk = try NodeSyncPlatformCodec.encodeHeldDraftChunk(offset: request.offset, chunk: content.subdata(in: request.offset..<end))
        return NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: chunk)
    }
}
