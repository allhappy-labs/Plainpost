import CryptoKit
import GRDB
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeSeeding
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import PlainpostTestSupport
@testable import PlainpostUI

/// Attachments left for later (issue #60): a Direct account's sync stores a part over 1 MiB without its bytes, and
/// the apps download it when it is opened. The code under test is shared, so one run covers the Mac and the iPhone.
final class LazyAttachmentTests: XCTestCase {
    private static let report = IncomingMessageAttachmentPayload(
        partPath: "2", filename: "report.txt", mimeType: "text/plain", data: Data("the quarterly numbers".utf8))
    private static let messageID = MessageID("msg_lazy")
    /// The size the server declares for the part before it is downloaded: an estimate, not the stored size.
    private static let declaredBytes = 24

    /// A device-wide Direct runtime over a message whose one attachment waits for its download.
    @MainActor
    private func fixture(_ name: String) throws -> (runtime: PlainpostAppRuntime, store: SQLiteMailStore, cleanup: () -> Void) {
        let databaseURL = SQLiteTestFiles.databaseURL(name)
        let account = PlainpostFixtures.personalAccount
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        try seed.cacheAccounts([account])
        _ = try seed.replaceMailSource(
            AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                              providerIdentity: nil, generation: 1),
            expectedGeneration: 0)
        _ = try seed.commitIncomingMessage(
            MessageSummary(id: Self.messageID, threadID: nil, from: account.email, subject: "Report",
                           preview: "Attached", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [],
                attachments: [.init(filename: Self.report.filename, mimeType: Self.report.mimeType)],
                messageIdentifiers: []),
            attachments: [Self.report], accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1,
            notificationEligible: false)
        try Self.leaveForLater(in: seed)
        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: databaseURL,
                runtimeDependencies: InMemoryAppRuntimeDependencies(credentials: InMemoryCredentialVault())),
            notificationScheduler: NoopLocalNotificationScheduler(),
            packagedOperationWorkerSignalFactory: { nil },
            browserNativeHostStartup: { _ in })
        return (runtime, seed, {
            Task { await runtime.shutdown() }
            FileManager.default.removeSQLiteDatabase(at: databaseURL)
        })
    }

    /// The row as the sync writes a part it leaves for later: no bytes, no digest, the declared size.
    private static func leaveForLater(in store: SQLiteMailStore) throws {
        try store.databasePool.write { database in
            try database.execute(sql: """
                UPDATE incoming_message_attachments SET payload = x'', sha256 = '', byte_count = ?
                WHERE message_id = ? AND part_path = ?
                """, arguments: [declaredBytes, messageID.rawValue, report.partPath])
        }
    }

    /// What the core's download does to the row.
    private static func storeDownloaded(in store: SQLiteMailStore) throws {
        let digest = SHA256.hash(data: report.data).map { String(format: "%02x", $0) }.joined()
        try store.databasePool.write { database in
            try database.execute(sql: """
                UPDATE incoming_message_attachments SET payload = ?, sha256 = ?, byte_count = ?
                WHERE message_id = ? AND part_path = ?
                """, arguments: [report.data, digest, report.data.count, messageID.rawValue, report.partPath])
        }
    }

    /// Records the downloads asked for and answers each with `outcome`, storing the bytes first when it is
    /// `downloaded`.
    private final class Downloads: @unchecked Sendable {
        private let lock = NSLock()
        private var asked: [CoreAPIV1.DownloadAttachments] = []
        var requests: [CoreAPIV1.DownloadAttachments] { lock.withLock { asked } }

        func downloads(_ outcome: CoreAPIV1.DownloadAttachmentsResultOutcome, store: SQLiteMailStore) -> AttachmentDownloads {
            AttachmentDownloads { [self] request in
                lock.withLock { asked.append(request) }
                guard outcome == .downloaded else { return .init(outcome: outcome, stored: []) }
                try LazyAttachmentTests.storeDownloaded(in: store)
                return .init(outcome: .downloaded, stored: request.partPaths ?? [LazyAttachmentTests.report.partPath])
            }
        }
    }

    @MainActor
    private func shownAttachment(_ runtime: PlainpostAppRuntime) throws -> MailAttachment {
        try XCTUnwrap(runtime.forwardAttachmentSources(for: Self.messageID.rawValue).first)
    }

    @MainActor
    func testAWaitingAttachmentIsShownWithItsDeclaredSizeAndNoThumbnail() async throws {
        let (runtime, store, cleanup) = try fixture("lazy-shown")
        defer { cleanup() }
        let metadata = try XCTUnwrap(store.incomingMessageAttachmentMetadata(messageID: Self.messageID).first)
        XCTAssertTrue(metadata.isPending)
        XCTAssertEqual(metadata.byteCount, Self.declaredBytes)

        let downloads = Downloads()
        runtime.attachmentDownloads = downloads.downloads(.downloaded, store: store)
        let shown = try shownAttachment(runtime)
        XCTAssertEqual(shown.byteCount, Self.declaredBytes)
        XCTAssertEqual(shown.contentDigest, "")
        // Drawing the reader never downloads: the thumbnail of a waiting part is skipped.
        let preview = await runtime.attachmentPreviewData(shown)
        XCTAssertNil(preview)
        XCTAssertEqual(downloads.requests, [])
        // Nor does the read that doesn't wait for a download.
        XCTAssertThrowsError(try runtime.saveDirectAttachmentArtifact(shown))
    }

    @MainActor
    func testTheReaderMarksAWaitingAttachmentAndNotAStoredOne() throws {
        let (runtime, store, cleanup) = try fixture("lazy-mark")
        defer { cleanup() }
        let shown = try shownAttachment(runtime)
        XCTAssertTrue(shown.awaitsDownload)
        XCTAssertEqual(shown.rowSymbol, MailAttachment.awaitsDownloadSymbol)
        XCTAssertEqual(shown.accessibilityHint, "Downloads when opened. TXT · 24 bytes")

        try Self.storeDownloaded(in: store)
        let stored = try shownAttachment(runtime)
        XCTAssertFalse(stored.awaitsDownload)
        XCTAssertEqual(stored.rowSymbol, "paperclip")
        XCTAssertEqual(stored.accessibilityHint, stored.typeAndSizeLabel)
    }

    /// Issue #80: one wording on both apps; the iPhone shows title and message, the Mac the line.
    func testAFailedOpenSaysWhatHappenedToTheNamedFile() {
        let file = MailAttachment(id: "a", filename: "report.pdf", mimeType: "application/pdf", disposition: "attachment",
                                  byteCount: 1, contentDigest: "", awaitsDownload: true)
        let offline = PlainpostAttachmentFailure(opening: file, error: AttachmentDownloads.Failure.unavailable)
        XCTAssertEqual(offline, PlainpostAttachmentFailure(
            title: "Couldn't download report.pdf", message: "Check your connection and try again."))
        XCTAssertEqual(offline.line, "Couldn't download report.pdf. Check your connection and try again.")
        XCTAssertEqual(PlainpostAttachmentFailure(opening: file, error: AttachmentDownloads.Failure.gone), PlainpostAttachmentFailure(
            title: "Couldn't download report.pdf", message: "The message is no longer on the mail server."))
        XCTAssertEqual(
            PlainpostAttachmentFailure(opening: file, error: PlainpostError.validationFailed("Attachment metadata has changed.")),
            PlainpostAttachmentFailure(title: "Couldn't open report.pdf", message: "Attachment metadata has changed."))
        let unnamed = MailAttachment(id: "b", filename: "", mimeType: "text/plain", disposition: "attachment",
                                     byteCount: 1, contentDigest: nil)
        XCTAssertEqual(PlainpostAttachmentFailure(opening: unnamed, error: AttachmentDownloads.Failure.gone).title,
                       "Couldn't download the attachment")
    }

    /// The tile's spinner follows the one open in flight, and stops when its outcome arrives or the reader clears.
    @MainActor
    func testTheOpeningAttachmentIsTheOneInFlight() throws {
        let state = PlainpostAttachmentState(accountID: "acct")
        XCTAssertNil(state.openingAttachmentID)
        let first = state.begin(attachmentID: "a")
        XCTAssertEqual(state.openingAttachmentID, "a")
        let second = state.begin(attachmentID: "b")
        XCTAssertEqual(state.openingAttachmentID, "b")
        // The first open's late outcome is not this tile's and changes nothing.
        state.publish(PlainpostAttachmentEvent(accountID: "acct", attachmentID: "a", operationToken: first,
                                               outcome: .failed(.init(title: "t", message: "m"))))
        XCTAssertEqual(state.openingAttachmentID, "b")
        state.publish(PlainpostAttachmentEvent(accountID: "acct", attachmentID: "b", operationToken: second,
                                               outcome: .failed(.init(title: "t", message: "m"))))
        XCTAssertNil(state.openingAttachmentID)
        _ = state.begin(attachmentID: "c")
        state.clear()
        XCTAssertNil(state.openingAttachmentID)
    }

    /// The flag travels in JSON only when set, and JSON written before it still decodes.
    func testTheNotDownloadedFlagKeepsOldJSONReadable() throws {
        let old = #"{"id":"a","filename":"f.txt","mimeType":"text/plain","disposition":"attachment","byteCount":3}"#
        let decoded = try JSONDecoder().decode(MailAttachment.self, from: Data(old.utf8))
        XCTAssertFalse(decoded.awaitsDownload)
        XCTAssertNil(decoded.contentDigest)
        let stored = MailAttachment(id: "a", filename: "f.txt", mimeType: "text/plain", disposition: "attachment",
                                    byteCount: 3, contentDigest: "x")
        XCTAssertFalse(String(decoding: try JSONEncoder().encode(stored), as: UTF8.self).contains("awaitsDownload"))
        let waiting = MailAttachment(id: "a", filename: "f.txt", mimeType: "text/plain", disposition: "attachment",
                                     byteCount: 3, contentDigest: "", awaitsDownload: true)
        XCTAssertEqual(try JSONDecoder().decode(MailAttachment.self, from: JSONEncoder().encode(waiting)), waiting)
    }

    @MainActor
    func testOpeningAWaitingAttachmentDownloadsItFirst() async throws {
        let (runtime, store, cleanup) = try fixture("lazy-open")
        defer { cleanup() }
        let downloads = Downloads()
        runtime.attachmentDownloads = downloads.downloads(.downloaded, store: store)
        let shown = try shownAttachment(runtime)

        let artifact = try await runtime.saveDownloadedDirectAttachmentArtifact(shown)
        XCTAssertEqual(try Data(contentsOf: artifact.url), Self.report.data)
        try artifact.cleanup()
        XCTAssertEqual(downloads.requests, [.init(
            accountID: PlainpostFixtures.personalAccount.id.rawValue, messageID: Self.messageID.rawValue,
            partPaths: [Self.report.partPath])])

        // The reader may still show the part as it was while it waited: it opens, and nothing downloads again.
        let again = try await runtime.saveDownloadedDirectAttachmentArtifact(shown)
        XCTAssertEqual(try Data(contentsOf: again.url), Self.report.data)
        try again.cleanup()
        XCTAssertEqual(downloads.requests.count, 1)
        // A part shown as waiting that isn't this one is still refused.
        let other = MailAttachment(id: shown.id, filename: "other.txt", mimeType: shown.mimeType,
                                   disposition: shown.disposition, byteCount: shown.byteCount, contentDigest: "")
        do {
            _ = try await runtime.saveDownloadedDirectAttachmentArtifact(other)
            XCTFail("a different file opened")
        } catch {}
    }

    @MainActor
    func testADownloadThatFailsSaysWhy() async throws {
        let (runtime, store, cleanup) = try fixture("lazy-fails")
        defer { cleanup() }
        let shown = try shownAttachment(runtime)
        for (outcome, failure) in [(CoreAPIV1.DownloadAttachmentsResultOutcome.unavailable, AttachmentDownloads.Failure.unavailable),
                                   (.gone, .gone)] {
            runtime.attachmentDownloads = Downloads().downloads(outcome, store: store)
            do {
                _ = try await runtime.saveDownloadedDirectAttachmentArtifact(shown)
                XCTFail("opened without its bytes")
            } catch {
                XCTAssertEqual(error as? AttachmentDownloads.Failure, failure)
                XCTAssertEqual(error.localizedDescription, failure.errorDescription)
            }
        }
        // A core that can't be asked (no writer, a thrown call) reads as "not now".
        runtime.attachmentDownloads = AttachmentDownloads { _ in throw CoreWriteBoundaryError.noCoreWriter(function: "test") }
        do {
            _ = try await runtime.saveDownloadedDirectAttachmentArtifact(shown)
            XCTFail("opened without its bytes")
        } catch {
            XCTAssertEqual(error as? AttachmentDownloads.Failure, .unavailable)
        }
    }

    @MainActor
    func testForwardingDownloadsWaitingAttachmentsAndGoesWithoutTheOnesItCannotGet() async throws {
        let (runtime, store, cleanup) = try fixture("lazy-forward")
        defer { cleanup() }
        // Offline: the file is named, and the forward goes without it.
        runtime.attachmentDownloads = Downloads().downloads(.unavailable, store: store)
        let offline = await runtime.forwardAttachments(for: Self.messageID.rawValue)
        XCTAssertEqual(offline.attachments, [])
        XCTAssertEqual(offline.unavailable, [Self.report.filename])

        let composer = ComposerViewModel.preview()
        composer.prepareForward(
            context: ComposerForwardContext(
                sourceMessageID: Self.messageID, subject: "Report", senderName: "A", senderAddress: "a@example.com",
                dateLabel: "today", quotedBody: "Attached"),
            attachments: offline.attachments, unavailable: offline.unavailable)
        XCTAssertEqual(composer.statusMessage, "Couldn't attach report.txt. Forwarding without it.")

        // Online: it is downloaded, then attached.
        let downloads = Downloads()
        runtime.attachmentDownloads = downloads.downloads(.downloaded, store: store)
        let online = await runtime.forwardAttachments(for: Self.messageID.rawValue)
        XCTAssertEqual(online.attachments.map(\.data), [Self.report.data])
        XCTAssertEqual(online.unavailable, [])
        XCTAssertEqual(downloads.requests.count, 1)
    }

    // MARK: Inline images

    private static let png = Data([0x89, 0x50, 0x4E, 0x47])
    private static let html = #"<p>Hi</p><img src="cid:photo@x">"#

    @MainActor
    func testAnInlineImageThatWaitsShowsAPlaceholderThenTheImage() async {
        var stored = false
        var downloads = 0
        let loader = InlineImagePartsLoader(
            load: { _ in
                [InlineImagePart(contentID: "photo@x", filename: "photo.png", mimeType: "image/png",
                                 data: stored ? Self.png : Data(), isPending: !stored)]
            },
            download: { _ in
                downloads += 1
                stored = true
                return true
            })
        var shown: [String] = []
        await loader.resolve(html: Self.html, messageID: "m") { shown.append($0) }
        XCTAssertEqual(shown, [
            #"<p>Hi</p><img src="\#(InlineImageResolver.placeholderURL)">"#,
            #"<p>Hi</p><img src="data:image/png;base64,\#(Self.png.base64EncodedString())">"#,
        ])
        XCTAssertEqual(downloads, 1)
    }

    @MainActor
    func testAnInlineImageThatCannotBeDownloadedKeepsItsPlaceholder() async {
        var downloads = 0
        let loader = InlineImagePartsLoader(
            load: { _ in [InlineImagePart(contentID: "photo@x", filename: "photo.png", mimeType: "image/png",
                                          data: Data(), isPending: true)] },
            download: { _ in
                downloads += 1
                return false
            })
        var shown: [String] = []
        await loader.resolve(html: Self.html, messageID: "m") { shown.append($0) }
        XCTAssertEqual(shown, [#"<p>Hi</p><img src="\#(InlineImageResolver.placeholderURL)">"#])
        XCTAssertEqual(downloads, 1)
    }

    @MainActor
    func testImagesOnTheDeviceNeverAskForADownload() async {
        var downloads = 0
        let loader = InlineImagePartsLoader(
            load: { _ in [InlineImagePart(contentID: "photo@x", filename: "photo.png", mimeType: "image/png", data: Self.png)] },
            download: { _ in
                downloads += 1
                return true
            })
        var shown: [String] = []
        await loader.resolve(html: Self.html, messageID: "m") { shown.append($0) }
        XCTAssertEqual(shown.count, 1)
        // A body without `cid:` images reads no parts at all.
        await InlineImagePartsLoader(load: { _ in XCTFail("read parts"); return [] }, download: { _ in true })
            .resolve(html: "<p>plain</p>", messageID: "m") { shown.append($0) }
        XCTAssertEqual(shown.count, 1)
        XCTAssertEqual(downloads, 0)
    }

    @MainActor
    func testTheRuntimeDownloadsInlineImagesWithinTheInlineBound() async throws {
        let (runtime, store, cleanup) = try fixture("lazy-inline")
        defer { cleanup() }
        let downloads = Downloads()
        runtime.attachmentDownloads = downloads.downloads(.downloaded, store: store)
        let worthReading = await runtime.downloadInlineImages(for: Self.messageID.rawValue)
        XCTAssertTrue(worthReading)
        XCTAssertEqual(downloads.requests, [.init(
            accountID: PlainpostFixtures.personalAccount.id.rawValue, messageID: Self.messageID.rawValue,
            inlineWithin: InlineImageResolver.maximumImageBytes)])

        runtime.attachmentDownloads = Downloads().downloads(.unavailable, store: store)
        let offline = await runtime.downloadInlineImages(for: Self.messageID.rawValue)
        XCTAssertFalse(offline)
        let unknown = await runtime.downloadInlineImages(for: "msg_unknown")
        XCTAssertFalse(unknown)
    }
}
