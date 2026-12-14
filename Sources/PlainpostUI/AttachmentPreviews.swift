import CoreGraphics
import Foundation
import ImageIO
import PlainpostCore
import SwiftUI

// MARK: - File kinds

/// What an attachment is, as far as the reader's tile shows it: a thumbnail for the kinds
/// that draw cheaply (images, the first page of a PDF), a typed icon for everything else.
enum AttachmentFileKind: Equatable, Sendable {
    case image, pdf, video, audio, word, spreadsheet, presentation, archive, text, calendar, contact, generic

    init(filename: String, mimeType: String) {
        let ext = (filename as NSString).pathExtension.lowercased()
        let mime = mimeType.lowercased()
        if let kind = Self.byExtension[ext] {
            self = kind
        } else if mime == "application/pdf" {
            self = .pdf
        } else if mime.hasPrefix("image/") {
            self = .image
        } else if mime.hasPrefix("video/") {
            self = .video
        } else if mime.hasPrefix("audio/") {
            self = .audio
        } else if mime == "text/calendar" {
            self = .calendar
        } else if mime == "text/vcard" || mime == "text/x-vcard" {
            self = .contact
        } else if mime.contains("wordprocessing") || mime == "application/msword" || mime.contains("opendocument.text") {
            self = .word
        } else if mime.contains("spreadsheet") || mime == "application/vnd.ms-excel" {
            self = .spreadsheet
        } else if mime.contains("presentation") || mime == "application/vnd.ms-powerpoint" {
            self = .presentation
        } else if mime.contains("zip") || mime.contains("compressed") || mime.contains("x-tar") || mime.contains("x-7z") {
            self = .archive
        } else if mime.hasPrefix("text/") {
            self = .text
        } else {
            self = .generic
        }
    }

    private static let byExtension: [String: AttachmentFileKind] = {
        var map: [String: AttachmentFileKind] = [:]
        for ext in ["png", "jpg", "jpeg", "gif", "heic", "heif", "webp", "bmp", "tif", "tiff"] { map[ext] = .image }
        map["pdf"] = .pdf
        for ext in ["mov", "mp4", "m4v", "avi", "mkv", "webm", "3gp"] { map[ext] = .video }
        for ext in ["mp3", "m4a", "wav", "aac", "aiff", "aif", "flac", "ogg", "opus", "amr"] { map[ext] = .audio }
        for ext in ["doc", "docx", "dot", "dotx", "odt", "rtf", "pages"] { map[ext] = .word }
        for ext in ["xls", "xlsx", "xlsm", "ods", "csv", "tsv", "numbers"] { map[ext] = .spreadsheet }
        for ext in ["ppt", "pptx", "pps", "ppsx", "odp", "key"] { map[ext] = .presentation }
        for ext in ["zip", "rar", "7z", "tar", "gz", "tgz", "bz2", "xz"] { map[ext] = .archive }
        for ext in ["txt", "md", "log", "json", "xml", "html", "htm", "eml"] { map[ext] = .text }
        for ext in ["ics", "ical", "vcs"] { map[ext] = .calendar }
        for ext in ["vcf", "vcard"] { map[ext] = .contact }
        return map
    }()

    /// Whether the reader draws this kind's thumbnail from its bytes.
    var rendersThumbnail: Bool { self == .image || self == .pdf }

    var symbol: String {
        switch self {
        case .image: "photo"
        case .pdf: "doc.richtext"
        case .video: "film"
        case .audio: "waveform"
        case .word: "doc.text"
        case .spreadsheet: "tablecells"
        case .presentation: "rectangle.on.rectangle.angled"
        case .archive: "doc.zipper"
        case .text: "text.alignleft"
        case .calendar: "calendar"
        case .contact: "person.crop.square"
        case .generic: "doc"
        }
    }

    var tint: Color {
        #if os(macOS)
        // The Mac's one-accent chrome: a file's kind shows in its glyph, not in a colour.
        return PlainpostTokens.Palette.secondaryIcon
        #else
        return iosTint
        #endif
    }

    private var iosTint: Color {
        switch self {
        case .image: .teal
        case .pdf: .red
        case .video: .purple
        case .audio: .pink
        case .word: .blue
        case .spreadsheet: .green
        case .presentation: .orange
        case .archive: .brown
        case .text, .generic: .gray
        case .calendar: .red
        case .contact: .indigo
        }
    }
}

extension MailAttachment {
    var fileKind: AttachmentFileKind { AttachmentFileKind(filename: filename, mimeType: mimeType) }

    /// "PDF · 240 KB": the file's type and size, under its name on the tile.
    var typeAndSizeLabel: String {
        let ext = (filename as NSString).pathExtension.uppercased()
        let size = ByteCountFormatter.string(fromByteCount: Int64(byteCount), countStyle: .file)
        return ext.isEmpty ? size : "\(ext) · \(size)"
    }

    /// The glyph of a file row (the contact pane's recent files): a download arrow while it isn't on the device.
    var rowSymbol: String { awaitsDownload ? Self.awaitsDownloadSymbol : "paperclip" }

    /// The mark of a file that downloads when it is opened (issue #80).
    static let awaitsDownloadSymbol = "arrow.down.circle"

    /// What VoiceOver says after the name: whether it downloads first, then its type and size.
    var accessibilityHint: String {
        awaitsDownload ? "Downloads when opened. \(typeAndSizeLabel)" : typeAndSizeLabel
    }
}

// MARK: - Thumbnails

/// Draws small thumbnails from attachment bytes with ImageIO and CoreGraphics, without
/// decoding a full-size image or rendering past a PDF's first page.
enum AttachmentThumbnailRenderer {
    /// The thumbnail's longest side in pixels: a tile at 3× scale.
    static let maximumPixelSize = 540

    static func thumbnail(from data: Data, kind: AttachmentFileKind, maximumPixelSize: Int = maximumPixelSize) -> CGImage? {
        switch kind {
        case .image: imageThumbnail(from: data, maximumPixelSize: maximumPixelSize)
        case .pdf: pdfThumbnail(from: data, maximumPixelSize: maximumPixelSize)
        default: nil
        }
    }

    static func imageThumbnail(from data: Data, maximumPixelSize: Int) -> CGImage? {
        guard let source = CGImageSourceCreateWithData(data as CFData, [kCGImageSourceShouldCache: false] as CFDictionary),
              CGImageSourceGetCount(source) > 0 else { return nil }
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceShouldCacheImmediately: true,
            kCGImageSourceThumbnailMaxPixelSize: maximumPixelSize,
        ]
        return CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary)
    }

    static func pdfThumbnail(from data: Data, maximumPixelSize: Int) -> CGImage? {
        guard let provider = CGDataProvider(data: data as CFData),
              let document = CGPDFDocument(provider),
              !document.isEncrypted || document.unlockWithPassword(""),
              let page = document.page(at: 1) else { return nil }
        let box = page.getBoxRect(.cropBox)
        guard box.width > 0, box.height > 0 else { return nil }
        let rotated = abs(page.rotationAngle) % 180 == 90
        let pageSize = rotated ? CGSize(width: box.height, height: box.width) : box.size
        let scale = CGFloat(maximumPixelSize) / max(pageSize.width, pageSize.height)
        let width = max(1, Int((pageSize.width * scale).rounded()))
        let height = max(1, Int((pageSize.height * scale).rounded()))
        guard let context = CGContext(
            data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0,
            space: CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue
        ) else { return nil }
        context.interpolationQuality = .high
        context.setFillColor(CGColor(red: 1, green: 1, blue: 1, alpha: 1))
        context.fill(CGRect(x: 0, y: 0, width: width, height: height))
        // Scale first, then let the page fit its (rotated) crop box into the scaled rect.
        context.scaleBy(x: scale, y: scale)
        let target = CGRect(origin: .zero, size: pageSize)
        context.concatenate(page.getDrawingTransform(.cropBox, rect: target, rotate: 0, preserveAspectRatio: true))
        context.clip(to: box)
        context.drawPDFPage(page)
        return context.makeImage()
    }
}

/// A thumbnail shared across tasks; CGImage is immutable once made.
final class AttachmentThumbnail: @unchecked Sendable {
    let image: CGImage
    init(_ image: CGImage) { self.image = image }
}

/// Fetches and draws attachment thumbnails behind the conversation: at most two at a time,
/// at utility priority, each drawn once per attachment and kept in a small memory cache.
actor AttachmentPreviewPipeline {
    static let shared = AttachmentPreviewPipeline()

    /// Read without the actor so a tile shown again draws its thumbnail on the first frame.
    nonisolated static func cachedThumbnail(for attachment: MailAttachment) -> AttachmentThumbnail? {
        cache.object(forKey: cacheKey(for: attachment) as NSString)
    }

    nonisolated private static func cacheKey(for attachment: MailAttachment) -> String {
        attachment.contentDigest.map { "sha:\($0)" } ?? "id:\(attachment.id)"
    }

    nonisolated(unsafe) private static let cache: NSCache<NSString, AttachmentThumbnail> = {
        let cache = NSCache<NSString, AttachmentThumbnail>()
        cache.countLimit = 120
        return cache
    }()

    private let maximumConcurrentLoads: Int
    private var activeLoads = 0
    private var waiters: [CheckedContinuation<Void, Never>] = []
    /// Attachments whose bytes did not draw, so a reopened conversation does not fetch them again.
    private var failedKeys: Set<String> = []

    init(maximumConcurrentLoads: Int = 2) {
        self.maximumConcurrentLoads = maximumConcurrentLoads
    }

    func thumbnail(
        for attachment: MailAttachment,
        load: @escaping @MainActor (MailAttachment) async -> Data?
    ) async -> AttachmentThumbnail? {
        let kind = attachment.fileKind
        guard kind.rendersThumbnail else { return nil }
        let key = Self.cacheKey(for: attachment)
        if let cached = Self.cache.object(forKey: key as NSString) { return cached }
        guard !failedKeys.contains(key) else { return nil }

        await acquire()
        defer { release() }
        // Another tile for the same bytes may have drawn it while this one waited.
        if let cached = Self.cache.object(forKey: key as NSString) { return cached }
        guard !Task.isCancelled else { return nil }

        // Unavailable bytes (offline Node, not yet stored) are tried again next time.
        guard let data = await load(attachment) else { return nil }
        guard !Task.isCancelled else { return nil }
        let image = await Task.detached(priority: .utility) {
            AttachmentThumbnailRenderer.thumbnail(from: data, kind: kind).map(AttachmentThumbnail.init)
        }.value
        guard let image else {
            failedKeys.insert(key)
            return nil
        }
        Self.cache.setObject(image, forKey: key as NSString)
        return image
    }

    private func acquire() async {
        if activeLoads < maximumConcurrentLoads {
            activeLoads += 1
            return
        }
        // The slot passes straight to the waiter, so activeLoads stays counted for it.
        await withCheckedContinuation { waiters.append($0) }
    }

    private func release() {
        if waiters.isEmpty {
            activeLoads -= 1
        } else {
            waiters.removeFirst().resume()
        }
    }
}

/// Reads the bytes of an attachment the reader draws a thumbnail of.
struct AttachmentPreviewLoader {
    let load: @MainActor (MailAttachment) async -> Data?
}

private struct AttachmentPreviewLoaderKey: EnvironmentKey {
    static let defaultValue = AttachmentPreviewLoader { _ in nil }
}

extension EnvironmentValues {
    var attachmentPreviewLoader: AttachmentPreviewLoader {
        get { self[AttachmentPreviewLoaderKey.self] }
        set { self[AttachmentPreviewLoaderKey.self] = newValue }
    }

    /// The reader's attachment state, whose `openingAttachmentID` puts a spinner on that tile. Both apps set it
    /// where they set the preview loader; a reader without one shows no spinner.
    var attachmentOpenState: PlainpostAttachmentState? {
        get { self[AttachmentOpenStateKey.self] }
        set { self[AttachmentOpenStateKey.self] = newValue }
    }
}

private struct AttachmentOpenStateKey: EnvironmentKey {
    static let defaultValue: PlainpostAttachmentState? = nil
}

/// The corner mark of a tile: a spinner while the file opens (it may be downloading), else a download arrow while
/// it isn't on the device. The spinner waits a moment, so a file on the device opens without a flash.
private struct AttachmentTileStatus: View {
    @ObservedObject var state: PlainpostAttachmentState
    let attachment: MailAttachment

    var body: some View {
        AttachmentTileMark(attachment: attachment, isOpening: state.openingAttachmentID == attachment.id)
    }
}

private struct AttachmentTileMark: View {
    let attachment: MailAttachment
    let isOpening: Bool
    @State private var showsSpinner = false

    var body: some View {
        Group {
            if isOpening && showsSpinner {
                ProgressView()
                    .controlSize(.small)
                    .accessibilityLabel(attachment.awaitsDownload ? "Downloading" : "Opening")
            } else if attachment.awaitsDownload {
                Image(systemName: MailAttachment.awaitsDownloadSymbol)
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityHidden(true)
            }
        }
        .padding(5)
        .background {
            if (isOpening && showsSpinner) || attachment.awaitsDownload {
                Circle().fill(PlainpostTokens.Palette.cardFill)
            }
        }
        .padding(6)
        .task(id: isOpening) {
            guard isOpening else {
                showsSpinner = false
                return
            }
            try? await Task.sleep(for: .milliseconds(250))
            guard !Task.isCancelled else { return }
            withAnimation(.easeOut(duration: 0.15)) { showsSpinner = true }
        }
    }
}

// MARK: - Views

/// The message's attachments as tiles. Thumbnails load only once `loadsPreviews` is true,
/// which the reader sets after the message body has rendered.
extension MailAttachment {
    /// An image the HTML body shows in place (a logo, an icon, a signature picture): an inline
    /// part with a Content-ID. It isn't a file the sender sent, so file lists leave it out.
    var isBodyImage: Bool {
        disposition.lowercased() == "inline" && mimeType.lowercased().hasPrefix("image/")
    }

    /// The files of a message, without the images its body shows in place.
    static func files(_ attachments: [MailAttachment]) -> [MailAttachment] {
        attachments.filter { !$0.isBodyImage }
    }
}

struct AttachmentPreviewGrid: View {
    let attachments: [MailAttachment]
    let loadsPreviews: Bool
    let openAttachment: (MailAttachment) async -> Void

    private let columns = [GridItem(.adaptive(minimum: 140, maximum: 220), spacing: 10, alignment: .top)]

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(attachments.count == 1 ? "1 Attachment" : "\(attachments.count) Attachments")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            LazyVGrid(columns: columns, alignment: .leading, spacing: 10) {
                ForEach(attachments, id: \.id) { attachment in
                    AttachmentPreviewTile(
                        attachment: attachment,
                        loadsPreview: loadsPreviews,
                        open: { Task { await openAttachment(attachment) } }
                    )
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

struct AttachmentPreviewTile: View {
    let attachment: MailAttachment
    let loadsPreview: Bool
    let open: () -> Void

    @State private var thumbnail: AttachmentThumbnail?
    @Environment(\.attachmentPreviewLoader) private var loader
    @Environment(\.attachmentOpenState) private var openState

    static let previewHeight: CGFloat = 104

    init(attachment: MailAttachment, loadsPreview: Bool, open: @escaping () -> Void) {
        self.attachment = attachment
        self.loadsPreview = loadsPreview
        self.open = open
        _thumbnail = State(initialValue: AttachmentPreviewPipeline.cachedThumbnail(for: attachment))
    }

    var body: some View {
        let kind = attachment.fileKind
        Button(action: open) {
            VStack(alignment: .leading, spacing: 0) {
                preview(kind: kind)
                    .frame(maxWidth: .infinity)
                    .frame(height: Self.previewHeight)
                    .clipped()
                    .overlay(alignment: .topTrailing) {
                        if let openState {
                            AttachmentTileStatus(state: openState, attachment: attachment)
                        } else {
                            AttachmentTileMark(attachment: attachment, isOpening: false)
                        }
                    }
                VStack(alignment: .leading, spacing: 2) {
                    Text(attachment.filename.isEmpty ? "Attachment" : attachment.filename)
                        .font(.footnote.weight(.medium))
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .lineLimit(1)
                        .truncationMode(.middle)
                    Text(attachment.typeAndSizeLabel)
                        .font(.caption2)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(1)
                }
                .padding(.horizontal, 10)
                .padding(.vertical, 8)
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .background(PlainpostTokens.Palette.cardFill)
            .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
                    .stroke(PlainpostTokens.Palette.strongHairline)
            )
            .contentShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Open attachment \(attachment.filename)")
        .accessibilityHint(attachment.accessibilityHint)
        .task(id: PreviewTaskID(attachmentID: attachment.id, enabled: loadsPreview)) {
            guard loadsPreview, thumbnail == nil, kind.rendersThumbnail else { return }
            let loaded = await AttachmentPreviewPipeline.shared.thumbnail(for: attachment, load: loader.load)
            guard !Task.isCancelled, let loaded else { return }
            withAnimation(.easeOut(duration: 0.18)) { thumbnail = loaded }
        }
    }

    @ViewBuilder
    private func preview(kind: AttachmentFileKind) -> some View {
        if let thumbnail {
            // A fixed base the filled image overlays, so a tall page shows its top and the
            // badge stays inside the tile.
            Color.clear
                .overlay(alignment: .top) {
                    Image(decorative: thumbnail.image, scale: 1)
                        .resizable()
                        .scaledToFill()
                }
                .clipped()
                .overlay(alignment: .bottomLeading) {
                    if kind == .pdf {
                        badge("PDF", tint: kind.tint).padding(6)
                    }
                }
                .transition(.opacity)
        } else {
            ZStack {
                kind.tint.opacity(0.12)
                Image(systemName: kind.symbol)
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.hero))
                    .foregroundStyle(kind.tint)
                    .symbolRenderingMode(.hierarchical)
            }
        }
    }

    private func badge(_ text: String, tint: Color) -> some View {
        Text(text)
            .font(.caption2.weight(.bold))
            .foregroundStyle(.white)
            .padding(.horizontal, 5)
            .padding(.vertical, 2)
            .background(tint, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous))
    }

    private struct PreviewTaskID: Hashable {
        let attachmentID: String
        let enabled: Bool
    }
}
