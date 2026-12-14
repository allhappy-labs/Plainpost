import CoreGraphics
import Foundation
import ImageIO
import PlainpostCore
import UniformTypeIdentifiers
import XCTest
@testable import PlainpostUI

final class AttachmentPreviewTests: XCTestCase {
    func testKindPrefersExtensionAndFallsBackToMIMEType() {
        XCTAssertEqual(AttachmentFileKind(filename: "image001.png", mimeType: "application/octet-stream"), .image)
        XCTAssertEqual(AttachmentFileKind(filename: "20261030_082312.pdf", mimeType: "application/octet-stream"), .pdf)
        XCTAssertEqual(AttachmentFileKind(filename: "scan", mimeType: "application/pdf"), .pdf)
        XCTAssertEqual(AttachmentFileKind(filename: "Brief.DOCX", mimeType: ""), .word)
        XCTAssertEqual(
            AttachmentFileKind(filename: "report", mimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"),
            .spreadsheet
        )
        XCTAssertEqual(AttachmentFileKind(filename: "clip.mov", mimeType: "video/quicktime"), .video)
        XCTAssertEqual(AttachmentFileKind(filename: "invite.ics", mimeType: "text/calendar"), .calendar)
        XCTAssertEqual(AttachmentFileKind(filename: "blob", mimeType: "application/octet-stream"), .generic)
        XCTAssertTrue(AttachmentFileKind.image.rendersThumbnail)
        XCTAssertTrue(AttachmentFileKind.pdf.rendersThumbnail)
        XCTAssertFalse(AttachmentFileKind.word.rendersThumbnail)
        XCTAssertFalse(AttachmentFileKind.video.rendersThumbnail)
    }

    func testImageThumbnailIsBoundedByMaximumPixelSize() throws {
        let data = try Self.pngData(width: 2_000, height: 1_000)
        let thumbnail = try XCTUnwrap(AttachmentThumbnailRenderer.thumbnail(from: data, kind: .image, maximumPixelSize: 300))
        XCTAssertEqual(thumbnail.width, 300)
        XCTAssertEqual(thumbnail.height, 150)
    }

    func testPDFThumbnailDrawsFirstPageAtPageAspect() throws {
        let data = Self.pdfData(pageSize: CGSize(width: 595, height: 842), pages: 3)
        let thumbnail = try XCTUnwrap(AttachmentThumbnailRenderer.thumbnail(from: data, kind: .pdf, maximumPixelSize: 400))
        XCTAssertEqual(thumbnail.height, 400)
        XCTAssertEqual(thumbnail.width, Int((595.0 * 400 / 842).rounded()))
    }

    func testUndrawableBytesAndIconKindsGiveNoThumbnail() {
        XCTAssertNil(AttachmentThumbnailRenderer.thumbnail(from: Data("not an image".utf8), kind: .image))
        XCTAssertNil(AttachmentThumbnailRenderer.thumbnail(from: Data("not a pdf".utf8), kind: .pdf))
        XCTAssertNil(AttachmentThumbnailRenderer.thumbnail(from: Data("x".utf8), kind: .word))
    }

    func testPipelineCachesThumbnailsAndSkipsIconKinds() async throws {
        let pipeline = AttachmentPreviewPipeline()
        let png = try Self.pngData(width: 40, height: 40)
        let counter = LoadCounter()
        let image = Self.attachment(id: UUID().uuidString, filename: "a.png")
        let first = await pipeline.thumbnail(for: image) { _ in counter.increment(); return png }
        XCTAssertNotNil(first)
        XCTAssertNotNil(AttachmentPreviewPipeline.cachedThumbnail(for: image))
        let second = await pipeline.thumbnail(for: image) { _ in counter.increment(); return png }
        XCTAssertTrue(first === second)
        let word = Self.attachment(id: UUID().uuidString, filename: "a.docx")
        let none = await pipeline.thumbnail(for: word) { _ in counter.increment(); return png }
        XCTAssertNil(none)
        let loads = await counter.value
        XCTAssertEqual(loads, 1)
    }

    func testPipelineRunsAtMostTwoLoadsAtOnce() async throws {
        let pipeline = AttachmentPreviewPipeline(maximumConcurrentLoads: 2)
        let png = try Self.pngData(width: 20, height: 20)
        let gauge = ConcurrencyGauge()
        await withTaskGroup(of: Void.self) { group in
            for index in 0..<6 {
                let attachment = Self.attachment(id: "\(UUID().uuidString)-\(index)", filename: "\(index).png")
                group.addTask {
                    _ = await pipeline.thumbnail(for: attachment) { _ in
                        await gauge.enter()
                        try? await Task.sleep(for: .milliseconds(30))
                        await gauge.leave()
                        return png
                    }
                }
            }
        }
        let peak = await gauge.peak
        let total = await gauge.total
        XCTAssertEqual(total, 6)
        XCTAssertLessThanOrEqual(peak, 2)
    }

    // MARK: Fixtures

    private static func attachment(id: String, filename: String) -> MailAttachment {
        MailAttachment(id: id, filename: filename, mimeType: "application/octet-stream",
                       disposition: "attachment", byteCount: 10, contentDigest: nil)
    }

    private static func pngData(width: Int, height: Int) throws -> Data {
        let context = try XCTUnwrap(CGContext(
            data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0,
            space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ))
        context.setFillColor(CGColor(red: 0.2, green: 0.5, blue: 0.9, alpha: 1))
        context.fill(CGRect(x: 0, y: 0, width: width, height: height))
        let image = try XCTUnwrap(context.makeImage())
        let data = NSMutableData()
        let destination = try XCTUnwrap(CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil))
        CGImageDestinationAddImage(destination, image, nil)
        XCTAssertTrue(CGImageDestinationFinalize(destination))
        return data as Data
    }

    private static func pdfData(pageSize: CGSize, pages: Int) -> Data {
        let data = NSMutableData()
        var box = CGRect(origin: .zero, size: pageSize)
        let consumer = CGDataConsumer(data: data as CFMutableData)!
        let context = CGContext(consumer: consumer, mediaBox: &box, nil)!
        for _ in 0..<pages {
            context.beginPDFPage(nil)
            context.setFillColor(CGColor(red: 0, green: 0, blue: 0, alpha: 1))
            context.fill(CGRect(x: 40, y: 40, width: 200, height: 20))
            context.endPDFPage()
        }
        context.closePDF()
        return data as Data
    }
}

@MainActor
private final class LoadCounter {
    private(set) var value = 0
    func increment() { value += 1 }
}

private actor ConcurrencyGauge {
    private var current = 0
    private(set) var peak = 0
    private(set) var total = 0
    func enter() {
        current += 1
        total += 1
        peak = max(peak, current)
    }
    func leave() { current -= 1 }
}
