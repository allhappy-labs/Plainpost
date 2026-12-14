import CryptoKit
import Foundation
import PlainpostAccountProtocol

/// A draft upload's state on the Node: `receivedBytes` is the received prefix; it equals
/// `totalBytes` only once every piece is there and the Node checked the SHA-256.
public struct NodeSyncDraftUploadStatus: Equatable, Sendable {
    public let digest: Data
    public let receivedBytes: Int
    public let totalBytes: Int

    public var isComplete: Bool { receivedBytes == totalBytes }
}

/// A held draft as `POST /v1/held-drafts/read` answers it: inline (`rfc5322`), or, over the
/// inline cap, named by SHA-256 and length, its bytes read in pieces from
/// `POST /v1/held-drafts/chunk`.
public struct NodeSyncHeldDraftHead: Equatable, Sendable {
    public let draftID: String
    public let revision: String
    public let rfc5322: Data?
    public let rfc5322Digest: Data?
    public let rfc5322Bytes: Int
    public let bcc: [String]
    public let bodyMarkdown: String?
}

public extension NodeSyncPlatformCodec {
    static let draftUploadReadPath = "/v1/draft-uploads/read"
    static let draftUploadChunkPath = "/v1/draft-uploads/chunk"
    static let heldDraftChunkPath = "/v1/held-drafts/chunk"

    static func encodeDraftUploadReadRequest(digest: Data, totalBytes: Int) throws -> Data {
        guard digest.count == 32, (1...NodeSyncLimits.maximumUploadedDraftBytes).contains(totalBytes) else { throw NodeSyncError.invalidValue }
        return try canonical(DraftUploadReadRequestWire(
            digest: NodeSyncCodec.encodeBase64URLForPlatform(digest), kind: "node-sync.draft-upload-read-request.v1", totalBytes: totalBytes))
    }

    /// `offset` is a multiple of the piece size; every piece but the last is a whole one.
    static func encodeDraftUploadChunk(digest: Data, totalBytes: Int, offset: Int, chunk: Data) throws -> Data {
        let size = NodeSyncLimits.draftUploadChunkBytes
        guard digest.count == 32, (1...NodeSyncLimits.maximumUploadedDraftBytes).contains(totalBytes),
              offset >= 0, offset % size == 0, !chunk.isEmpty, chunk.count <= size, offset + chunk.count <= totalBytes,
              chunk.count == size || offset + chunk.count == totalBytes else { throw NodeSyncError.invalidValue }
        return try canonical(DraftUploadChunkWire(
            chunk: NodeSyncCodec.encodeBase64URLForPlatform(chunk), chunkBytes: chunk.count,
            digest: NodeSyncCodec.encodeBase64URLForPlatform(digest), kind: "node-sync.draft-upload-chunk.v1",
            offset: offset, totalBytes: totalBytes))
    }

    static func decodeDraftUploadReadRequest(_ data: Data) throws -> (digest: Data, totalBytes: Int) {
        let wire: DraftUploadReadRequestWire = try decodeFamily(data, "node-sync.draft-upload-read-request.v1")
        guard let digest = NodeSyncCodec.decodeBase64URLForPlatform(wire.digest) else { throw NodeSyncError.invalidValue }
        _ = try encodeDraftUploadReadRequest(digest: digest, totalBytes: wire.totalBytes)
        return (digest, wire.totalBytes)
    }

    static func decodeDraftUploadChunk(_ data: Data) throws -> (digest: Data, totalBytes: Int, offset: Int, chunk: Data) {
        let wire: DraftUploadChunkWire = try decodeFamily(data, "node-sync.draft-upload-chunk.v1")
        guard let digest = NodeSyncCodec.decodeBase64URLForPlatform(wire.digest),
              let chunk = NodeSyncCodec.decodeBase64URLForPlatform(wire.chunk), chunk.count == wire.chunkBytes else { throw NodeSyncError.invalidValue }
        _ = try encodeDraftUploadChunk(digest: digest, totalBytes: wire.totalBytes, offset: wire.offset, chunk: chunk)
        return (digest, wire.totalBytes, wire.offset, chunk)
    }

    /// The received prefix ends on a piece boundary, or at the end.
    static func decodeDraftUploadStatus(_ data: Data) throws -> NodeSyncDraftUploadStatus {
        let wire: DraftUploadStatusWire = try decodeFamily(data, "node-sync.draft-upload.v1")
        guard let digest = NodeSyncCodec.decodeBase64URLForPlatform(wire.digest), digest.count == 32,
              (1...NodeSyncLimits.maximumUploadedDraftBytes).contains(wire.totalBytes),
              (0...wire.totalBytes).contains(wire.receivedBytes),
              wire.receivedBytes == wire.totalBytes || wire.receivedBytes % NodeSyncLimits.draftUploadChunkBytes == 0
        else { throw NodeSyncError.invalidValue }
        return NodeSyncDraftUploadStatus(digest: digest, receivedBytes: wire.receivedBytes, totalBytes: wire.totalBytes)
    }

    static func encodeDraftUploadStatus(_ value: NodeSyncDraftUploadStatus) throws -> Data {
        try canonical(DraftUploadStatusWire(digest: NodeSyncCodec.encodeBase64URLForPlatform(value.digest), kind: "node-sync.draft-upload.v1",
                                            receivedBytes: value.receivedBytes, totalBytes: value.totalBytes))
    }

    static func encodeHeldDraftChunkRequest(draftID: String, logicalMailboxID: LogicalMailboxID, revision: String, offset: Int) throws -> Data {
        guard NodeSyncValidation.identifier(draftID), NodeSyncValidation.decimal(revision, allowZero: true),
              offset >= 0, offset % NodeSyncLimits.draftUploadChunkBytes == 0 else { throw NodeSyncError.invalidValue }
        return try canonical(HeldDraftChunkRequestWire(
            draftID: draftID, kind: "node-sync.held-draft-chunk-request.v1",
            logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID), offset: offset, revision: revision))
    }

    static func decodeHeldDraftChunkRequest(_ data: Data) throws -> (draftID: String, logicalMailboxID: LogicalMailboxID, revision: String, offset: Int) {
        let wire: HeldDraftChunkRequestWire = try decodeFamily(data, "node-sync.held-draft-chunk-request.v1")
        let logical = try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID)
        _ = try encodeHeldDraftChunkRequest(draftID: wire.draftID, logicalMailboxID: logical, revision: wire.revision, offset: wire.offset)
        return (wire.draftID, logical, wire.revision, wire.offset)
    }

    /// Any piece: its bytes match its count, and it starts on a piece boundary.
    static func decodeHeldDraftChunk(_ data: Data) throws -> (offset: Int, chunk: Data) {
        let wire: HeldDraftChunkWire = try decodeFamily(data, "node-sync.held-draft-chunk.v1")
        guard wire.offset >= 0, wire.offset % NodeSyncLimits.draftUploadChunkBytes == 0,
              (1...NodeSyncLimits.draftUploadChunkBytes).contains(wire.chunkBytes),
              let chunk = NodeSyncCodec.decodeBase64URLForPlatform(wire.chunk), chunk.count == wire.chunkBytes else { throw NodeSyncError.invalidValue }
        return (wire.offset, chunk)
    }

    /// The piece at `offset`, exactly `expectedBytes` long.
    static func decodeHeldDraftChunk(_ data: Data, offset: Int, expectedBytes: Int) throws -> Data {
        let piece = try decodeHeldDraftChunk(data)
        guard piece.offset == offset, piece.chunk.count == expectedBytes else { throw NodeSyncError.invalidValue }
        return piece.chunk
    }

    static func encodeHeldDraftChunk(offset: Int, chunk: Data) throws -> Data {
        try canonical(HeldDraftChunkWire(chunk: NodeSyncCodec.encodeBase64URLForPlatform(chunk), chunkBytes: chunk.count,
                                         kind: "node-sync.held-draft-chunk.v1", offset: offset))
    }
}

public extension NodeSyncClient {
    /// Puts `content` (a draft's exact RFC 5322 bytes) on the Node as a draft upload and
    /// returns its SHA-256, which a `saveDraftReference` names. Content-addressed and
    /// resumable: it asks the Node how much it already has (all of it after an earlier try,
    /// part after a dropped one) and sends only the rest, piece by piece; sending a piece
    /// again changes nothing. An older Node without uploads answers 404
    /// (`NodeSyncClientError.notFound`); a Node that found other bytes under the digest
    /// answers `.conflict` and dropped the upload.
    func uploadDraftContent(_ content: Data) async throws -> Data {
        guard (1...NodeSyncLimits.maximumUploadedDraftBytes).contains(content.count) else { throw NodeSyncError.invalidValue }
        let digest = Data(SHA256.hash(data: content))
        let read = try await execute(method: "POST", path: NodeSyncPlatformCodec.draftUploadReadPath,
                                     body: try NodeSyncPlatformCodec.encodeDraftUploadReadRequest(digest: digest, totalBytes: content.count),
                                     retryable: true)
        var status = try Self.uploadStatus(read.body, digest: digest, totalBytes: content.count)
        let size = NodeSyncLimits.draftUploadChunkBytes
        // The received prefix always ends on a piece boundary or at the end.
        var offset = status.receivedBytes - status.receivedBytes % size
        while !status.isComplete {
            try Task.checkCancellation()
            guard offset < content.count else { throw NodeSyncClientError.invalidResponse }
            let end = min(offset + size, content.count)
            let body = try NodeSyncPlatformCodec.encodeDraftUploadChunk(
                digest: digest, totalBytes: content.count, offset: offset, chunk: content.subdata(in: offset..<end))
            let response = try await execute(method: "POST", path: NodeSyncPlatformCodec.draftUploadChunkPath, body: body, retryable: true)
            status = try Self.uploadStatus(response.body, digest: digest, totalBytes: content.count)
            // Normally the next piece; a Node holding more (another try's pieces) skips ahead.
            offset = max(end, status.receivedBytes - status.receivedBytes % size)
        }
        return digest
    }

    private static func uploadStatus(_ body: Data, digest: Data, totalBytes: Int) throws -> NodeSyncDraftUploadStatus {
        let status = try NodeSyncPlatformCodec.decodeDraftUploadStatus(body)
        guard status.digest == digest, status.totalBytes == totalBytes else { throw NodeSyncClientError.invalidResponse }
        return status
    }

    /// The bytes of a held draft read by reference, in pieces at `revision`, checked
    /// against the digest the read named.
    internal func heldDraftContent(_ head: NodeSyncHeldDraftHead, logicalMailboxID: LogicalMailboxID) async throws -> Data {
        guard let digest = head.rfc5322Digest else { throw NodeSyncClientError.invalidResponse }
        var content = Data()
        content.reserveCapacity(head.rfc5322Bytes)
        let size = NodeSyncLimits.draftUploadChunkBytes
        while content.count < head.rfc5322Bytes {
            try Task.checkCancellation()
            let offset = content.count
            let body = try NodeSyncPlatformCodec.encodeHeldDraftChunkRequest(
                draftID: head.draftID, logicalMailboxID: logicalMailboxID, revision: head.revision, offset: offset)
            let response = try await execute(method: "POST", path: NodeSyncPlatformCodec.heldDraftChunkPath, body: body, retryable: true)
            content.append(try NodeSyncPlatformCodec.decodeHeldDraftChunk(
                response.body, offset: offset, expectedBytes: min(size, head.rfc5322Bytes - offset)))
        }
        guard Data(SHA256.hash(data: content)) == digest else { throw NodeSyncClientError.invalidResponse }
        return content
    }
}

private struct DraftUploadReadRequestWire: Codable, PlatformKindWire { let digest: String; let kind: String; let totalBytes: Int }
private struct DraftUploadChunkWire: Codable, PlatformKindWire {
    let chunk: String; let chunkBytes: Int; let digest: String; let kind: String; let offset: Int; let totalBytes: Int
}
private struct DraftUploadStatusWire: Codable, PlatformKindWire { let digest: String; let kind: String; let receivedBytes: Int; let totalBytes: Int }
private struct HeldDraftChunkRequestWire: Codable, PlatformKindWire {
    let draftID: String; let kind: String; let logicalMailboxID: String; let offset: Int; let revision: String
}
private struct HeldDraftChunkWire: Codable, PlatformKindWire { let chunk: String; let chunkBytes: Int; let kind: String; let offset: Int }
