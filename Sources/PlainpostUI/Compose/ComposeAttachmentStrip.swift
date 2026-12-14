import CoreGraphics
import Foundation
import ImageIO
import PlainpostCore
import SwiftUI

/// Small previews of image attachments, made off the main thread with ImageIO and kept in a
/// cache outside any observed state, so a strip redrawing never decodes or copies a file.
final class ComposeAttachmentThumbnails: @unchecked Sendable {
    static let shared = ComposeAttachmentThumbnails()

    private let cache = NSCache<NSString, CGImage>()

    init() {
        cache.countLimit = 64
    }

    /// The cached preview for an attachment, when there is one already.
    func cached(_ id: String) -> CGImage? { cache.object(forKey: id as NSString) }

    /// A preview at most `maxPixel` pixels on its longer side. `data` is read only on a
    /// background thread, and only when the preview isn't cached.
    func thumbnail(for id: String, maxPixel: Int, data: @escaping @Sendable () -> Data?) async -> CGImage? {
        if let cached = cached(id) { return cached }
        let image = await Task.detached(priority: .utility) { () -> CGImage? in
            guard let data = data() else { return nil }
            return Self.decode(data, maxPixel: maxPixel)
        }.value
        if let image { cache.setObject(image, forKey: id as NSString) }
        return image
    }

    /// ImageIO's own thumbnailer: it reads only what the preview needs and honours the
    /// photo's orientation.
    static func decode(_ data: Data, maxPixel: Int) -> CGImage? {
        guard let source = CGImageSourceCreateWithData(data as CFData, [kCGImageSourceShouldCache: false] as CFDictionary) else {
            return nil
        }
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceShouldCacheImmediately: true,
            kCGImageSourceThumbnailMaxPixelSize: maxPixel,
        ]
        return CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary)
    }
}

/// The attachments under the fields: a thumbnail for each image and a pill for each other
/// file, each with ✕ to remove it. It reads only `attachmentItems`, never the files' bytes.
struct ComposeAttachmentStrip: View {
    let items: [ComposeAttachmentItem]
    /// The bytes behind an item, asked for only when its thumbnail is made (outside any
    /// view body), then decoded off the main thread.
    let data: @MainActor (String) -> Data?
    let remove: (ComposeAttachmentItem) -> Void
    /// The host's text column (the Mac reader's card stack), else 16 pt.
    @Environment(\.composeTextLeading) private var textLeading

    var body: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 10) {
                ForEach(items) { item in
                    if item.isImage {
                        ComposeAttachmentThumbnail(item: item, data: { data(item.id) }, remove: { remove(item) })
                    } else {
                        ComposeAttachmentPill(item: item, remove: { remove(item) })
                    }
                }
            }
            .padding(.leading, textLeading ?? 16)
            .padding(.trailing, 16)
            .padding(.vertical, 10)
        }
        .accessibilityIdentifier("compose.attachments")
    }
}

/// One image attachment: a 64 pt preview, its size, and ✕.
private struct ComposeAttachmentThumbnail: View {
    let item: ComposeAttachmentItem
    let data: @MainActor () -> Data?
    let remove: () -> Void
    @ScaledMetric(relativeTo: .body) private var side: CGFloat = 64
    @Environment(\.displayScale) private var displayScale
    @State private var image: CGImage?

    var body: some View {
        ZStack(alignment: .topTrailing) {
            preview
                .frame(width: side, height: side)
                .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous))
                .overlay(alignment: .bottomLeading) {
                    Text(item.sizeText)
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 5)
                        .padding(.vertical, 2)
                        .background(.black.opacity(0.55), in: Capsule())
                        .padding(4)
                }
                .overlay {
                    RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous).strokeBorder(.quaternary)
                }
            ComposeAttachmentRemoveButton(filename: item.filename, remove: remove)
                .offset(x: 8, y: -8)
        }
        .padding(.top, 8)
        .padding(.trailing, 8)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("\(item.filename), \(item.sizeText)")
        .accessibilityIdentifier("compose.attachment.\(item.id)")
        .task(id: item.id) {
            image = ComposeAttachmentThumbnails.shared.cached(item.id)
            guard image == nil else { return }
            let bytes = data()
            image = await ComposeAttachmentThumbnails.shared.thumbnail(
                for: item.id, maxPixel: Int(side * max(displayScale, 1)), data: { bytes }
            )
        }
    }

    @ViewBuilder
    private var preview: some View {
        if let image {
            Image(decorative: image, scale: 1)
                .resizable()
                .scaledToFill()
        } else {
            Rectangle().fill(.quaternary)
                .overlay { Image(systemName: "photo").foregroundStyle(.secondary) }
        }
    }
}

/// One non-image attachment: its icon, name and size, and ✕.
private struct ComposeAttachmentPill: View {
    let item: ComposeAttachmentItem
    let remove: () -> Void

    var body: some View {
        HStack(spacing: 8) {
            Image(systemName: Self.symbol(for: item))
                .foregroundStyle(.tint)
            VStack(alignment: .leading, spacing: 1) {
                Text(item.filename)
                    .font(.subheadline)
                    .lineLimit(1)
                    .truncationMode(.middle)
                Text(item.sizeText)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            .frame(maxWidth: 160, alignment: .leading)
            ComposeAttachmentRemoveButton(filename: item.filename, remove: remove)
        }
        .padding(.leading, 12)
        .padding(.trailing, 4)
        .padding(.vertical, 6)
        .background(.quaternary.opacity(0.6), in: Capsule())
        .padding(.top, 8)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("\(item.filename), \(item.sizeText)")
        .accessibilityIdentifier("compose.attachment.\(item.id)")
    }

    private static func symbol(for item: ComposeAttachmentItem) -> String {
        let type = item.mimeType.lowercased()
        if type == "application/pdf" { return "doc.richtext" }
        if type.hasPrefix("video/") { return "film" }
        if type.hasPrefix("audio/") { return "waveform" }
        if type.contains("zip") || type.contains("compressed") { return "doc.zipper" }
        return "doc"
    }
}

private struct ComposeAttachmentRemoveButton: View {
    let filename: String
    let remove: () -> Void

    var body: some View {
        Button(action: remove) {
            Image(systemName: "xmark.circle.fill")
                .symbolRenderingMode(.palette)
                .foregroundStyle(.white, .black.opacity(0.6))
                .font(.title3)
                .frame(minWidth: 32, minHeight: 32)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Remove \(filename)")
    }
}
