import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// Attachments left for later (issue #60). A Direct account's sync stores a part over 1 MiB without its bytes
/// (`SQLiteIncomingAttachmentMetadata.isPending`); the core downloads it from the account's server when the person
/// opens it, forwards its message, or opens a message whose body shows it. Nothing downloads in the background, and
/// nothing is retried: the next open asks again. Both apps reach it through `PlainpostAppRuntime`.
struct AttachmentDownloads: Sendable {
    /// The core's `DownloadAttachments`. It waits on the mail server.
    let submit: @Sendable (CoreAPIV1.DownloadAttachments) async throws -> CoreAPIV1.DownloadAttachmentsResult

    /// Why a part isn't on the device after a download.
    enum Failure: LocalizedError, Equatable {
        /// The server can't be read now (offline, a refused sign-in, a failed read).
        case unavailable
        /// No copy of the message is left on the server.
        case gone

        var errorDescription: String? {
            switch self {
            case .unavailable: "Check your connection and try again."
            case .gone: "The message is no longer on the mail server."
            }
        }
    }

    init(submit: @escaping @Sendable (CoreAPIV1.DownloadAttachments) async throws -> CoreAPIV1.DownloadAttachmentsResult) {
        self.submit = submit
    }

    /// Through the writer of the core that owns `store`'s mail.
    init(store: SQLiteMailStore) {
        self.init { request in
            guard let writer = store.coreMailWriter else {
                throw CoreWriteBoundaryError.noCoreWriter(function: "downloadAttachments")
            }
            return try await writer.downloadAttachments(request)
        }
    }

    /// Downloads one part of a message. Returns once it is on the device; otherwise throws a `Failure`.
    func download(partPath: String, of messageID: MessageID, accountID: AccountID) async throws {
        let result: CoreAPIV1.DownloadAttachmentsResult
        do {
            result = try await submit(.init(
                accountID: accountID.rawValue, messageID: messageID.rawValue, partPaths: [partPath]))
        } catch {
            throw Failure.unavailable
        }
        switch result.outcome {
        case .downloaded: return
        case .unavailable: throw Failure.unavailable
        case .gone: throw Failure.gone
        }
    }

    /// Downloads the images a message's body can show inline. True when the body is worth resolving again: they
    /// are all on the device, or at least one arrived.
    func downloadInlineImages(of messageID: MessageID, accountID: AccountID) async -> Bool {
        guard let result = try? await submit(.init(
            accountID: accountID.rawValue, messageID: messageID.rawValue,
            inlineWithin: InlineImageResolver.maximumImageBytes)) else { return false }
        return result.outcome == .downloaded || !result.stored.isEmpty
    }
}

/// What both apps say when an attachment didn't open: the iPhone's alert title and message, the Mac's status line.
public struct PlainpostAttachmentFailure: Equatable, Sendable {
    public let title: String
    public let message: String

    public init(title: String, message: String) {
        self.title = title
        self.message = message
    }

    /// "Couldn't download report.pdf" when the file isn't on the device and couldn't be downloaded (issue #80);
    /// "Couldn't open report.pdf" with the error's text otherwise.
    init(opening attachment: MailAttachment, error: any Error) {
        let name = attachment.filename.isEmpty ? "the attachment" : attachment.filename
        if let failure = error as? AttachmentDownloads.Failure {
            self.init(title: "Couldn't download \(name)", message: failure.errorDescription ?? "")
        } else if let plainpost = error as? PlainpostError {
            // PlainpostError isn't a LocalizedError: its own text, not "The operation couldn't be completed".
            switch plainpost {
            case .permissionDenied(let text), .validationFailed(let text), .notFound(let text):
                self.init(title: "Couldn't open \(name)", message: text)
            }
        } else {
            self.init(title: "Couldn't open \(name)", message: error.localizedDescription)
        }
    }

    /// One line for the Mac's status line.
    public var line: String { message.isEmpty ? title : "\(title). \(message)" }
}
