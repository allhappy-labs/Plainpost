import Foundation
import PlainpostAccountProtocol
import SwiftUI
import UniformTypeIdentifiers

/// Download my data (spec §7.6, Rulings): one file, `Plainpost Sync data.json`, written
/// canonically (members in byte order) — `{"accessAudit":<hosted.access-audit.v1 as received>,
/// "downloadedAt":"<UTC>","kind":"plainpost-sync.data-download.v1","node":<node-account.data-export.v1
/// as received>,"warningEmail":"<address, when one is held>"}`. Both documents are embedded byte for byte.
public struct PlainpostSyncDataDownload: FileDocument {
    public static let filename = "Plainpost Sync data.json"
    public static let kind = "plainpost-sync.data-download.v1"
    public static var readableContentTypes: [UTType] { [.json] }

    public let data: Data

    /// `node` is the Node's export and `accessAudit` Plainpost Sync's access audit, each as received.
    /// `warningEmail` is the address Central holds about this person, when it holds one.
    public init(node: Data, accessAudit: Data, downloadedAt: Date, warningEmail: String? = nil) {
        var members = [
            ("accessAudit", NodeAccountJSON.raw(accessAudit)),
            ("downloadedAt", NodeAccountJSON.string(NodeAccountTime.string(downloadedAt))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("node", NodeAccountJSON.raw(node)),
        ]
        if let warningEmail { members.append(("warningEmail", NodeAccountJSON.string(warningEmail))) }
        data = NodeAccountJSON.data(members)
    }

    public init(configuration: ReadConfiguration) throws {
        guard let data = configuration.file.regularFileContents else { throw CocoaError(.fileReadCorruptFile) }
        self.data = data
    }

    public func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}
