import CoreGraphics
import ImageIO
import UniformTypeIdentifiers
import XCTest
import PlainpostTestSupport
import PlainpostCore
@testable import PlainpostUI
import PlainpostDB

/// A phone photo is usually over the 2 MB cap: Compose offers a compressed or smaller version.
final class PhotoSizingTests: XCTestCase {
    private var folder: URL!

    override func setUpWithError() throws {
        folder = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: folder)
    }

    /// A gradient with grain, saved without loss: photo-like, and well over the cap as a PNG.
    private func photo(
        named name: String,
        type: UTType = .png,
        width: Int = 4_032,
        height: Int = 3_024,
        grain: Int = 24,
        properties: [CFString: Any] = [:]
    ) throws -> URL {
        var pixels = [UInt8](repeating: 255, count: width * height * 4)
        var seed: UInt64 = 7
        for y in 0..<height {
            for x in 0..<width {
                seed = seed &* 6_364_136_223_846_793_005 &+ 1
                let noise = Int(seed >> 59) * grain / 32 - grain / 2
                let offset = (y * width + x) * 4
                pixels[offset] = UInt8(clamping: x * 255 / width + noise)
                pixels[offset + 1] = UInt8(clamping: y * 255 / height + noise)
                pixels[offset + 2] = UInt8(clamping: 128 + noise)
            }
        }
        let context = try XCTUnwrap(CGContext(
            data: &pixels, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
            space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue
        ))
        let image = try XCTUnwrap(context.makeImage())
        let url = folder.appendingPathComponent(name)
        let destination = try XCTUnwrap(CGImageDestinationCreateWithURL(url as CFURL, type.identifier as CFString, 1, nil))
        CGImageDestinationAddImage(destination, image, properties as CFDictionary)
        XCTAssertTrue(CGImageDestinationFinalize(destination))
        return url
    }

    private func size(_ url: URL) throws -> Int {
        try XCTUnwrap(url.resourceValues(forKeys: [.fileSizeKey]).fileSize)
    }

    func testAPhotoUnderTheCapNeedsNoOffer() throws {
        let small = try photo(named: "small.png", width: 400, height: 300)
        XCTAssertNil(PhotoSizing.offer(for: [small], existingBytes: 0))
    }

    func testCompressKeepsEveryPixelAndEachVersionFitsTheCap() throws {
        let url = try photo(named: "IMG_7123.png")
        XCTAssertGreaterThan(try size(url), DraftAttachmentContract.maximumBytesPerAttachment)

        let offer = try XCTUnwrap(PhotoSizing.offer(for: [url], existingBytes: 0))
        defer { offer.discard() }

        XCTAssertEqual(offer.options, [.compressed, .medium, .small])
        let versions = try XCTUnwrap(offer.oversized.first?.versions)
        let compressed = try XCTUnwrap(versions[.compressed])
        XCTAssertEqual([compressed.pixelWidth, compressed.pixelHeight], [4_032, 3_024])
        XCTAssertEqual(versions[.medium].map { [$0.pixelWidth, $0.pixelHeight] }, [2_048, 1_536])
        XCTAssertEqual(versions[.small].map { [$0.pixelWidth, $0.pixelHeight] }, [1_024, 768])
        for version in versions.values {
            XCTAssertEqual(try size(version.url), version.bytes)
            XCTAssertLessThanOrEqual(version.bytes, DraftAttachmentContract.maximumBytesPerAttachment)
            XCTAssertEqual(version.url.lastPathComponent, "IMG_7123.jpg")
        }

        XCTAssertEqual(offer.title, "IMG_7123.png is too large to attach")
        XCTAssertTrue(offer.label(for: .compressed).hasPrefix("Compress – same size, "), offer.label(for: .compressed))
        XCTAssertTrue(offer.label(for: .medium).hasPrefix("Medium – 2048 × 1536, "), offer.label(for: .medium))
    }

    /// The version attached is the one chosen, through the same import as any picked file.
    func testTheChosenVersionIsWhatAttaches() throws {
        let url = try photo(named: "IMG_1.png")
        let offer = try XCTUnwrap(PhotoSizing.offer(for: [url], existingBytes: 0))
        defer { offer.discard() }

        let chosen = try XCTUnwrap(offer.urls(for: .medium).first)
        let attachment = try AttachmentImport.attachment(from: chosen)

        XCTAssertEqual(attachment.filename, "IMG_1.jpg")
        XCTAssertEqual(attachment.mimeType, "image/jpeg")
        XCTAssertEqual(attachment.data.count, offer.oversized.first?.versions[.medium]?.bytes)
    }

    func testCancelAttachesOnlyTheFilesThatFit() throws {
        let fits = try photo(named: "fits.png", width: 400, height: 300)
        let large = try photo(named: "large.png")
        let offer = try XCTUnwrap(PhotoSizing.offer(for: [fits, large], existingBytes: 0))
        defer { offer.discard() }

        XCTAssertEqual(offer.urls(for: nil), [fits])
        XCTAssertEqual(offer.urls(for: .small).count, 2)
        XCTAssertEqual(offer.urls(for: .small).first, fits, "the picked order is kept")
        XCTAssertTrue(offer.message.hasSuffix("Cancel attaches only the files that fit."), offer.message)
    }

    func testAVersionThatWouldTakeTheMessageOverItsTotalIsNotOffered() throws {
        let url = try photo(named: "IMG_2.png")
        let offer = try XCTUnwrap(PhotoSizing.offer(
            for: [url],
            existingBytes: DraftAttachmentContract.maximumAggregateBytes - 400 * 1_024
        ))
        defer { offer.discard() }

        XCTAssertFalse(offer.options.contains(.compressed))
        for option in offer.options {
            XCTAssertLessThanOrEqual(offer.bytes(for: option), 400 * 1_024)
        }
    }

    /// Too detailed to compress at full size within the quality floor: only resizing is offered.
    func testCompressIsLeftOutWhenTheQualityFloorCantFitTheCap() throws {
        let url = try photo(named: "busy.png", grain: 255)
        let offer = try XCTUnwrap(PhotoSizing.offer(for: [url], existingBytes: 0))
        defer { offer.discard() }

        XCTAssertFalse(offer.options.contains(.compressed), offer.label(for: .compressed))
        XCTAssertTrue(offer.options.contains(.small))
    }

    func testAGIFIsNeverResized() throws {
        let url = try photo(named: "loop.gif", type: .gif, grain: 255)
        XCTAssertGreaterThan(try size(url), DraftAttachmentContract.maximumBytesPerAttachment)
        XCTAssertNil(PhotoSizing.offer(for: [url], existingBytes: 0))
    }

    func testVersionsKeepTheDateTakenButNotTheLocation() throws {
        let url = try photo(named: "IMG_3.tiff", type: .tiff, properties: [
            kCGImagePropertyExifDictionary: [kCGImagePropertyExifDateTimeOriginal: "2026:10:23 14:05:09"],
            kCGImagePropertyGPSDictionary: [kCGImagePropertyGPSLatitude: 47.37, kCGImagePropertyGPSLatitudeRef: "N"],
        ])
        let offer = try XCTUnwrap(PhotoSizing.offer(for: [url], existingBytes: 0))
        defer { offer.discard() }

        let version = try XCTUnwrap(offer.urls(for: .small).first)
        let source = try XCTUnwrap(CGImageSourceCreateWithURL(version as CFURL, nil))
        let properties = try XCTUnwrap(CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any])
        let exif = properties[kCGImagePropertyExifDictionary] as? [CFString: Any]
        XCTAssertEqual(exif?[kCGImagePropertyExifDateTimeOriginal] as? String, "2026:10:23 14:05:09")
        XCTAssertNil(properties[kCGImagePropertyGPSDictionary])
    }

    func testDiscardRemovesTheVersions() throws {
        let url = try photo(named: "IMG_4.png")
        let offer = try XCTUnwrap(PhotoSizing.offer(for: [url], existingBytes: 0))
        let version = try XCTUnwrap(offer.urls(for: .small).first)
        offer.discard()
        XCTAssertFalse(FileManager.default.fileExists(atPath: version.path))
    }

    /// Both apps' compose ask only when a smaller version fits; with no room left at all the
    /// offer is dropped (its versions removed) and the files attach as picked, the import naming why.
    func testChoiceAsksOnlyWhenAVersionFits() async throws {
        let url = try photo(named: "IMG_9.png")
        let choice = await PhotoSizing.choice(for: [url], existingBytes: 0)
        let offer = try XCTUnwrap(choice)
        XCTAssertFalse(offer.options.isEmpty)
        offer.discard()

        let none = await PhotoSizing.choice(for: [url], existingBytes: DraftAttachmentContract.maximumAggregateBytes)
        XCTAssertNil(none)
        let small = try photo(named: "small.png", width: 400, height: 300)
        let fits = await PhotoSizing.choice(for: [small], existingBytes: 0)
        XCTAssertNil(fits)
    }

    #if os(macOS)
    /// The Mac's compose asks the iPhone's question: Compress, Medium or Small, each with its size.
    @MainActor
    func testMacOffersTheSmallerVersionsInAnAlert() async throws {
        let url = try photo(named: "IMG_8.png")
        let choice = await PhotoSizing.choice(for: [url], existingBytes: 0)
        let offer = try XCTUnwrap(choice)
        defer { offer.discard() }
        var chosen: [PhotoSizing.Option?] = []
        let host = AcceptanceHost(
            PhotoSizingAlertHost(initial: PendingPhotoSizing(offer: offer)) { chosen.append($1) },
            size: NSSize(width: 560, height: 560)
        )
        defer { host.close() }
        let shown = await host.waitFor(seconds: 6) { _ in host.window.attachedSheet != nil }
        XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
        try await Task.sleep(for: .milliseconds(400))
        XCTAssertTrue(host.allTexts().contains { $0.contains("IMG_8.png is too large to attach") }, host.axDump().joined(separator: "\n"))
        if let folder = ProcessInfo.processInfo.environment["PLAINPOST_TEST_SHOTS"] {
            let process = Process()
            process.executableURL = URL(fileURLWithPath: "/usr/sbin/screencapture")
            process.arguments = ["-x", "-o", "-l", "\(host.window.windowNumber)", "\(folder)/mac-photo-sizing.png"]
            try? process.run()
            try process.waitForExit()
        }
        XCTAssertTrue(host.elements(in: host.window.attachedSheet).contains {
            HostedAX.role($0) == "AXButton" && HostedAX.texts($0).contains("Cancel")
        }, "Cancel attaches only what fits\n" + host.axDump().joined(separator: "\n"))
        try await host.press(label: offer.label(for: .small), in: host.window.attachedSheet)
        _ = await host.waitFor(seconds: 4) { _ in !chosen.isEmpty }
        XCTAssertEqual(chosen, [.small])
    }

    /// The Mac's compose, as the iPhone's (`testComposeOffersASmallerVersionOfALargePhoto`):
    /// attaching a photo over the cap offers smaller versions, and Small attaches a JPEG.
    @MainActor
    func testMacComposeOffersASmallerVersionOfALargePhoto() async throws {
        let url = try photo(named: "IMG_7.png")
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        let host = AcceptanceHost(
            ComposeSurface(composer: composer, aiMenu: nil,
                           suggestions: RecipientSuggestionProvider(contacts: nil, history: { .empty }),
                           style: .window, close: {}, attachesOnAppear: [url]),
            size: NSSize(width: 760, height: 620)
        )
        defer { host.close() }
        let shown = await host.waitFor(seconds: 20) { _ in host.window.attachedSheet != nil }
        XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
        try await Task.sleep(for: .milliseconds(400))
        XCTAssertTrue(host.allTexts().contains { $0.contains("IMG_7.png is too large to attach") }, host.axDump().joined(separator: "\n"))
        let buttons = host.elements(in: host.window.attachedSheet).filter { HostedAX.role($0) == "AXButton" }
        XCTAssertTrue(buttons.contains { HostedAX.texts($0).contains("Cancel") })
        let small = try XCTUnwrap(buttons.flatMap(HostedAX.texts).first { $0.hasPrefix("Small – 1024 × ") },
                                  host.axDump().joined(separator: "\n"))
        try await host.press(label: small, in: host.window.attachedSheet)

        let attached = await host.waitFor(seconds: 15) { _ in !composer.attachmentItems.isEmpty }
        XCTAssertTrue(attached, composer.statusMessage ?? "")
        XCTAssertEqual(composer.attachmentItems.count, 1)
        XCTAssertTrue(composer.attachmentItems[0].filename.hasSuffix(".jpg"), composer.attachmentItems[0].filename)
        XCTAssertLessThanOrEqual(composer.attachmentItems[0].byteCount, DraftAttachmentContract.maximumBytesPerAttachment)
    }
    #endif
}

#if os(macOS)
import SwiftUI

private struct PhotoSizingAlertHost: View {
    let initial: PendingPhotoSizing
    @State private var pending: PendingPhotoSizing?
    let choose: (PendingPhotoSizing, PhotoSizing.Option?) -> Void

    var body: some View {
        Color.clear
            .photoSizingAlert($pending) { pending, option in
                self.pending = nil
                choose(pending, option)
            }
            .task { pending = initial }
    }
}
#endif
