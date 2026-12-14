import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostProtocolTypes

/// A held draft's full composition as `POST /v1/held-drafts/read` returns it, in
/// `save_draft`'s encoding: the exact RFC 5322 bytes (attachments are MIME parts in
/// them), the envelope-only Bcc, the Markdown source when the save carried one
/// (nil for a draft an older app saved), and the revision a save must expect.
public struct NodeSyncHeldDraft: Equatable, Sendable {
    public let draftID: String
    public let revision: String
    public let rfc5322: Data
    public let bcc: [String]
    public let bodyMarkdown: String?

    public init(draftID: String, revision: String, rfc5322: Data, bcc: [String] = [], bodyMarkdown: String? = nil) throws {
        let markdownBytes = bodyMarkdown.map { Data($0.utf8).count } ?? 0
        guard NodeSyncValidation.identifier(draftID), NodeSyncValidation.decimal(revision, allowZero: true),
              !rfc5322.isEmpty, bodyMarkdown != "", bodyMarkdown.map(NodeSyncValidation.markdownHasNoNUL) ?? true,
              Self.withinCap(rfc5322Bytes: rfc5322.count, markdownBytes: markdownBytes),
              bcc.count <= NodeSyncV1PlatformSchema.heldDraftBccMaxItems, bcc.allSatisfy(NodeSyncValidation.envelopeAddress) else { throw NodeSyncError.invalidValue }
        self.draftID = draftID
        self.revision = revision
        self.rfc5322 = rfc5322
        self.bcc = bcc
        self.bodyMarkdown = bodyMarkdown
    }

    /// `save_draft`'s caps: inline, bytes and Markdown source together within the inline cap;
    /// a draft that went up as an upload, its bytes within the upload cap and its source within
    /// the referenced save's.
    static func withinCap(rfc5322Bytes: Int, markdownBytes: Int) -> Bool {
        rfc5322Bytes + markdownBytes <= NodeSyncLimits.maximumDraftBytes
            || (rfc5322Bytes <= NodeSyncLimits.maximumUploadedDraftBytes && markdownBytes <= NodeSyncLimits.maximumReferencedDraftMarkdownBytes)
    }
}

public extension NodeSyncPlatformCodec {
    static let heldDraftReadPath = "/v1/held-drafts/read"

    static func encodeHeldDraftReadRequest(draftID: String, logicalMailboxID: LogicalMailboxID) throws -> Data {
        guard NodeSyncValidation.identifier(draftID) else { throw NodeSyncError.invalidValue }
        return try canonical(HeldDraftReadRequestWire(draftID: draftID, kind: "node-sync.held-draft-read-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID)))
    }

    static func decodeHeldDraftReadRequest(_ data: Data) throws -> (draftID: String, logicalMailboxID: LogicalMailboxID) {
        let wire: HeldDraftReadRequestWire = try decodeFamily(data, "node-sync.held-draft-read-request.v1")
        guard NodeSyncValidation.identifier(wire.draftID) else { throw NodeSyncError.invalidValue }
        return (wire.draftID, try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID))
    }

    /// An inline held draft. One read by reference (over the inline cap) is not one: its
    /// bytes come from `NodeSyncClient.heldDraft`.
    static func decodeHeldDraft(_ data: Data) throws -> NodeSyncHeldDraft {
        let head = try decodeHeldDraftHead(data)
        guard let bytes = head.rfc5322 else { throw NodeSyncError.invalidValue }
        return try NodeSyncHeldDraft(draftID: head.draftID, revision: head.revision, rfc5322: bytes, bcc: head.bcc, bodyMarkdown: head.bodyMarkdown)
    }

    /// Either form of the read's answer. A referenced one is only for a draft over the inline cap.
    static func decodeHeldDraftHead(_ data: Data) throws -> NodeSyncHeldDraftHead {
        let wire: HeldDraftWire = try decodeFamily(data, "node-sync.held-draft.v1")
        guard wire.bcc?.isEmpty != true, (1...NodeSyncLimits.maximumUploadedDraftBytes).contains(wire.rfc5322Bytes) else { throw NodeSyncError.invalidValue }
        var bytes: Data?
        var digest: Data?
        switch (wire.rfc5322, wire.rfc5322Digest) {
        case let (inline?, nil):
            guard let decoded = NodeSyncCodec.decodeBase64URLForPlatform(inline), decoded.count == wire.rfc5322Bytes else { throw NodeSyncError.invalidValue }
            bytes = decoded
        case let (nil, named?):
            guard let decoded = NodeSyncCodec.decodeBase64URLForPlatform(named), decoded.count == 32 else { throw NodeSyncError.invalidValue }
            digest = decoded
        default:
            throw NodeSyncError.invalidValue
        }
        // Both Markdown members, or neither.
        guard (wire.bodyMarkdown == nil) == (wire.bodyMarkdownBytes == nil) else { throw NodeSyncError.invalidValue }
        var markdown: String?
        if let encoded = wire.bodyMarkdown, let count = wire.bodyMarkdownBytes {
            guard let source = NodeSyncCodec.decodeBase64URLForPlatform(encoded), !source.isEmpty, source.count == count,
                  let text = NodeSyncValidation.markdownSource(source) else { throw NodeSyncError.invalidValue }
            markdown = text
        }
        let markdownBytes = markdown.map { Data($0.utf8).count } ?? 0
        guard NodeSyncValidation.identifier(wire.draftID), NodeSyncValidation.decimal(wire.revision, allowZero: true),
              NodeSyncHeldDraft.withinCap(rfc5322Bytes: wire.rfc5322Bytes, markdownBytes: markdownBytes),
              digest == nil || wire.rfc5322Bytes + markdownBytes > NodeSyncLimits.maximumDraftBytes
        else { throw NodeSyncError.invalidValue }
        return NodeSyncHeldDraftHead(draftID: wire.draftID, revision: wire.revision, rfc5322: bytes, rfc5322Digest: digest,
                                     rfc5322Bytes: wire.rfc5322Bytes, bcc: wire.bcc ?? [], bodyMarkdown: markdown)
    }

    static func encodeHeldDraft(_ value: NodeSyncHeldDraft) throws -> Data {
        try canonical(HeldDraftWire(
            bcc: value.bcc.isEmpty ? nil : value.bcc,
            bodyMarkdown: value.bodyMarkdown.map { NodeSyncCodec.encodeBase64URLForPlatform(Data($0.utf8)) },
            bodyMarkdownBytes: value.bodyMarkdown.map { Data($0.utf8).count },
            draftID: value.draftID, kind: "node-sync.held-draft.v1", revision: value.revision,
            rfc5322: NodeSyncCodec.encodeBase64URLForPlatform(value.rfc5322), rfc5322Bytes: value.rfc5322.count, rfc5322Digest: nil))
    }

    static func encodeHeldDraftHead(_ value: NodeSyncHeldDraftHead) throws -> Data {
        try canonical(HeldDraftWire(
            bcc: value.bcc.isEmpty ? nil : value.bcc,
            bodyMarkdown: value.bodyMarkdown.map { NodeSyncCodec.encodeBase64URLForPlatform(Data($0.utf8)) },
            bodyMarkdownBytes: value.bodyMarkdown.map { Data($0.utf8).count },
            draftID: value.draftID, kind: "node-sync.held-draft.v1", revision: value.revision,
            rfc5322: value.rfc5322.map(NodeSyncCodec.encodeBase64URLForPlatform), rfc5322Bytes: value.rfc5322Bytes,
            rfc5322Digest: value.rfc5322Digest.map(NodeSyncCodec.encodeBase64URLForPlatform)))
    }

    /// A held draft read by reference, as a Node over the inline cap answers it.
    static func encodeHeldDraftReference(_ value: NodeSyncHeldDraft) throws -> Data {
        try canonical(HeldDraftWire(
            bcc: value.bcc.isEmpty ? nil : value.bcc,
            bodyMarkdown: value.bodyMarkdown.map { NodeSyncCodec.encodeBase64URLForPlatform(Data($0.utf8)) },
            bodyMarkdownBytes: value.bodyMarkdown.map { Data($0.utf8).count },
            draftID: value.draftID, kind: "node-sync.held-draft.v1", revision: value.revision,
            rfc5322: nil, rfc5322Bytes: value.rfc5322.count,
            rfc5322Digest: NodeSyncCodec.encodeBase64URLForPlatform(Data(SHA256.hash(data: value.rfc5322)))))
    }
}

private struct HeldDraftReadRequestWire: Codable, PlatformKindWire { let draftID: String; let kind: String; let logicalMailboxID: String }
private struct HeldDraftWire: Codable, PlatformKindWire {
    let bcc: [String]?; let bodyMarkdown: String?; let bodyMarkdownBytes: Int?
    let draftID: String; let kind: String; let revision: String; let rfc5322: String?; let rfc5322Bytes: Int; let rfc5322Digest: String?
}
