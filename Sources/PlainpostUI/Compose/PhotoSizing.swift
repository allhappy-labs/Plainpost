import Foundation
import ImageIO
import PlainpostCore
import UniformTypeIdentifiers

/// Smaller versions of picked photos that are over the per-file attachment cap, for Compose to
/// offer before attaching: Compress keeps every pixel and lowers the JPEG quality; Medium and
/// Small also scale the photo down. Each version is encoded up front, so the sizes offered are
/// the sizes attached. Versions keep the photo's date and camera details but not its location.
enum PhotoSizing {
    enum Option: String, CaseIterable, Identifiable, Sendable {
        case compressed
        case medium
        case small

        var id: String { rawValue }

        /// The longest side, in pixels; nil keeps the photo's own size.
        var longSide: Int? {
            switch self {
            case .compressed: nil
            case .medium: 2_048
            case .small: 1_024
            }
        }

        var title: String {
            switch self {
            case .compressed: "Compress"
            case .medium: "Medium"
            case .small: "Small"
            }
        }
    }

    /// Below this a photo gets visibly blocky, so Compress gives up instead.
    static let qualitySteps: [Double] = [0.8, 0.7, 0.6, 0.5]

    struct Version: Equatable, Sendable {
        let url: URL
        let bytes: Int
        let pixelWidth: Int
        let pixelHeight: Int
    }

    struct OversizedPhoto: Equatable, Sendable {
        let filename: String
        let bytes: Int
        let versions: [Option: Version]
    }

    enum Entry: Equatable, Sendable {
        /// Attached as picked: it fits, or it isn't a photo that can be made smaller.
        case asPicked(URL)
        case oversized(OversizedPhoto)
    }

    struct Offer: Equatable, Sendable {
        let entries: [Entry]
        /// The options that bring every oversized photo under the per-file cap and keep the
        /// message under its total cap. Empty: nothing fits, so the files attach as picked and
        /// the import names why.
        let options: [Option]
        /// The folder holding the encoded versions; `discard()` removes it.
        let folder: URL

        var oversized: [OversizedPhoto] {
            entries.compactMap { if case let .oversized(photo) = $0 { photo } else { nil } }
        }

        /// The files to attach: smaller versions for `option`, or none of the oversized photos
        /// for nil (Cancel attaches only what fits).
        func urls(for option: Option?) -> [URL] {
            entries.compactMap { entry in
                switch entry {
                case let .asPicked(url): url
                case let .oversized(photo): option.flatMap { photo.versions[$0]?.url }
                }
            }
        }

        func bytes(for option: Option) -> Int {
            oversized.reduce(0) { $0 + ($1.versions[option]?.bytes ?? 0) }
        }

        var title: String {
            let photos = oversized
            return photos.count == 1
                ? "\(photos[0].filename) is too large to attach"
                : "\(photos.count) photos are too large to attach"
        }

        var message: String {
            let photos = oversized
            let limit = PhotoSizing.megabytes(DraftAttachmentContract.maximumBytesPerAttachment)
            let lead = photos.count == 1
                ? "It's \(PhotoSizing.megabytes(photos[0].bytes)); an attachment can be at most \(limit)."
                : "An attachment can be at most \(limit)."
            let cancel = entries.count > photos.count
                ? " Cancel attaches only the files that fit."
                : ""
            return "\(lead) Choose a smaller version to send.\(cancel)"
        }

        func label(for option: Option) -> String {
            let photos = oversized
            let size = PhotoSizing.megabytes(bytes(for: option))
            guard photos.count == 1, let version = photos[0].versions[option] else {
                let what = option == .compressed ? "same size" : "smaller"
                return "\(option.title) – \(what), \(size) total"
            }
            let what = option == .compressed ? "same size" : "\(version.pixelWidth) × \(version.pixelHeight)"
            return "\(option.title) – \(what), \(size)"
        }

        func discard() {
            try? FileManager.default.removeItem(at: folder)
        }
    }

    /// Looks for picked photos over the per-file cap and encodes their smaller versions. Nil
    /// when nothing needs one, and nothing was written. Blocking: call it off the main thread.
    static func offer(for urls: [URL], existingBytes: Int) -> Offer? {
        let folder = FileManager.default.temporaryDirectory
            .appendingPathComponent("ComposePhotoSizes", isDirectory: true)
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        var entries: [Entry] = []
        var pickedBytes = 0
        for (index, url) in urls.enumerated() {
            guard let photo = oversizedPhoto(at: url, into: folder.appendingPathComponent("\(index)")) else {
                entries.append(.asPicked(url))
                pickedBytes += (try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize) ?? 0
                continue
            }
            entries.append(.oversized(photo))
        }
        let photos = entries.compactMap { if case let .oversized(photo) = $0 { photo } else { nil } }
        guard !photos.isEmpty else { return nil }
        let room = DraftAttachmentContract.maximumAggregateBytes - existingBytes - pickedBytes
        let options = Option.allCases.filter { option in
            let versions = photos.compactMap { $0.versions[option] }
            return versions.count == photos.count && versions.reduce(0) { $0 + $1.bytes } <= room
        }
        return Offer(entries: entries, options: options, folder: folder)
    }

    private static func oversizedPhoto(at url: URL, into folder: URL) -> OversizedPhoto? {
        guard canResize(UTType(filenameExtension: url.pathExtension)) else { return nil }
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        if let size = try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize,
           size <= DraftAttachmentContract.maximumBytesPerAttachment {
            return nil
        }
        guard let data = try? AttachmentImport.coordinatedRead(url),
              data.count > DraftAttachmentContract.maximumBytesPerAttachment else { return nil }
        let name = (url.lastPathComponent as NSString).deletingPathExtension
        let filename = "\(name.isEmpty ? "Photo" : name).jpg"
        var versions: [Option: Version] = [:]
        for option in Option.allCases {
            guard let encoded = jpeg(data, longSide: option.longSide, fitting: DraftAttachmentContract.maximumBytesPerAttachment)
            else { continue }
            let target = folder.appendingPathComponent(option.rawValue, isDirectory: true)
            do {
                try FileManager.default.createDirectory(at: target, withIntermediateDirectories: true)
                let file = target.appendingPathComponent(filename)
                try encoded.data.write(to: file)
                versions[option] = Version(url: file, bytes: encoded.data.count, pixelWidth: encoded.width, pixelHeight: encoded.height)
            } catch {
                continue
            }
        }
        return OversizedPhoto(filename: url.lastPathComponent, bytes: data.count, versions: versions)
    }

    /// Still images that survive becoming a JPEG. A GIF would lose its animation, so it doesn't.
    static func canResize(_ type: UTType?) -> Bool {
        guard let type, type.conforms(to: .image) else { return false }
        return !type.conforms(to: .gif)
    }

    /// The photo upright as a JPEG no longer than `longSide` (nil: its own size), at the highest
    /// of `qualitySteps` that fits `budget`. Nil when even the lowest doesn't.
    static func jpeg(_ data: Data, longSide: Int?, fitting budget: Int) -> (data: Data, width: Int, height: Int)? {
        guard let source = CGImageSourceCreateWithData(data as CFData, nil),
              let properties = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
              let width = properties[kCGImagePropertyPixelWidth] as? Int,
              let height = properties[kCGImagePropertyPixelHeight] as? Int else { return nil }
        let ownLongSide = max(width, height)
        // Drawn upright, so the JPEG carries orientation 1.
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: min(longSide ?? ownLongSide, ownLongSide),
        ]
        guard let image = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary) else { return nil }
        let metadata = keptMetadata(properties)
        for quality in qualitySteps {
            let output = NSMutableData()
            guard let destination = CGImageDestinationCreateWithData(output, UTType.jpeg.identifier as CFString, 1, nil)
            else { return nil }
            var imageProperties = metadata
            imageProperties[kCGImageDestinationLossyCompressionQuality] = quality
            CGImageDestinationAddImage(destination, image, imageProperties as CFDictionary)
            guard CGImageDestinationFinalize(destination) else { return nil }
            if output.length <= budget { return (output as Data, image.width, image.height) }
        }
        return nil
    }

    /// The date taken and camera details; no location, and upright orientation.
    private static func keptMetadata(_ properties: [CFString: Any]) -> [CFString: Any] {
        var kept: [CFString: Any] = [kCGImagePropertyOrientation: 1]
        if let exif = properties[kCGImagePropertyExifDictionary] { kept[kCGImagePropertyExifDictionary] = exif }
        if var tiff = properties[kCGImagePropertyTIFFDictionary] as? [CFString: Any] {
            tiff[kCGImagePropertyTIFFOrientation] = 1
            kept[kCGImagePropertyTIFFDictionary] = tiff
        }
        return kept
    }

    static func megabytes(_ bytes: Int) -> String {
        let value = Double(bytes) / (1_024 * 1_024)
        return value >= 10 ? "\(Int(value.rounded())) MB" : String(format: "%.1f MB", max(value, 0.1))
    }
}
