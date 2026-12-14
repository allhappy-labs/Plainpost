
import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import SwiftUI
import UniformTypeIdentifiers

public extension UTType {
    static let plainpostServerSetup = UTType(exportedAs: "com.marynavdovenko.plainpost.server-setup", conformingTo: .json)
}

@MainActor
struct SyncNodeBootstrapFileAccess {
    let startAccessing: (URL) -> Bool
    let stopAccessing: (URL) -> Void
    let read: (URL, Int) throws -> Data

    static let live = SyncNodeBootstrapFileAccess(
        startAccessing: { $0.startAccessingSecurityScopedResource() },
        stopAccessing: { $0.stopAccessingSecurityScopedResource() },
        read: { url, maximumBytes in
            let values = try url.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
            guard values.isRegularFile == true, values.isSymbolicLink != true else {
                throw AccountRuntimeError.untrustedResponse
            }
            let handle = try FileHandle(forReadingFrom: url)
            defer { try? handle.close() }
            let document = try handle.read(upToCount: maximumBytes + 1) ?? Data()
            guard !document.isEmpty, document.count <= maximumBytes else {
                throw AccountRuntimeError.untrustedResponse
            }
            return document
        }
    )
}

/// Reads a Server Setup file into the one Server Setup slot (Set Up a Sync Node).
@MainActor
public final class SyncNodeBootstrapImportViewModel: ObservableObject {
    public enum Presentation: Equatable {
        case empty
        case imported(origin: String, nodeFingerprint: String)
        case failure(message: String)
    }

    public static let failureMessage = "Server setup couldn’t be imported. Check the file and try again."

    @Published public private(set) var presentation: Presentation = .empty

    private let store: any SyncNodeBootstrapProfileStoring
    var fileAccess: SyncNodeBootstrapFileAccess

    public init(store: any SyncNodeBootstrapProfileStoring) {
        self.store = store
        fileAccess = .live
        reloadPresentation()
    }

    init(store: any SyncNodeBootstrapProfileStoring, fileAccess: SyncNodeBootstrapFileAccess) {
        self.store = store
        self.fileAccess = fileAccess
        reloadPresentation()
    }

    public func importFile(at url: URL) {
        guard url.isFileURL, url.pathExtension == "plainpostserver" else {
            presentation = .failure(message: Self.failureMessage)
            return
        }
        let scoped = fileAccess.startAccessing(url)
        defer {
            if scoped { fileAccess.stopAccessing(url) }
        }
        do {
            var document = try fileAccess.read(url, SyncNodeBootstrapProfile.maximumDocumentBytes)
            defer { document.resetBytes(in: document.startIndex ..< document.endIndex) }
            let profile = try SyncNodeBootstrapProfile.decode(document)
            try store.importProfile(profile)
            publish(profile)
        } catch {
            presentation = .failure(message: Self.failureMessage)
        }
    }

    public func loadProfile() throws -> SyncNodeBootstrapProfile? {
        try store.load()
    }

    private func reloadPresentation() {
        do {
            guard let profile = try store.load() else {
                presentation = .empty
                return
            }
            publish(profile)
        } catch {
            presentation = .failure(message: Self.failureMessage)
        }
    }

    private func publish(_ profile: SyncNodeBootstrapProfile) {
        presentation = .imported(
            origin: profile.canonicalOrigin.url.absoluteString,
            nodeFingerprint: profile.signingKeyDigest.prefix(6).map { String(format: "%02X", $0) }.joined(separator: ":")
        )
    }
}
