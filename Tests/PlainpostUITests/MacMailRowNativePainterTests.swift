#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostUI
import PlainpostMailClassifier

/// The Mac list draws its common rows with Core Text (`MacMailRowNativePainter`) and only
/// the row under the pointer with SwiftUI. The two must look the same, or a row would shift
/// as the pointer reaches it: each variant here is drawn both ways and compared pixel by pixel.
@MainActor
final class MacMailRowNativePainterTests: XCTestCase {
    private struct Variant {
        let name: String
        let row: MessageRowModel
        var selected = false
        var inSelection = false
        var hovered = false
        /// What the row leaves empty at its trailing side (a wide window's cap, a panel).
        var trailingInset: CGFloat = 0
    }

    private static func row(
        _ id: String, unread: Bool, flagged: Bool = false, pinned: Bool = false, count: Int = 1,
        subject: String = "Quarterly planning: the numbers for next week",
        preview: String = "Here are the figures we talked about, with the changes from Monday's review.",
        date: String = "Yesterday", senderName: String = "Ada Lovelace", sender: String = "ada@engines.example"
    ) -> MessageRowModel {
        let row = MessageRowModel(
            id: id, sender: sender, senderDisplayName: senderName, subject: subject,
            preview: preview, category: .personal, categoryLabel: "Personal", isUnread: unread, isPinned: pinned,
            dateLabel: date, actions: [], threadMessageCount: count
        )
        return flagged ? row.replacing(isFlagged: true) : row
    }

    private let variants: [Variant] = [
        Variant(name: "unread", row: row("a", unread: true)),
        Variant(name: "read", row: row("b", unread: false)),
        Variant(name: "thread", row: row("c", unread: true, count: 3, date: "10:42")),
        Variant(name: "starred", row: row("d", unread: false, flagged: true)),
        Variant(name: "pinned", row: row("e", unread: true, pinned: true)),
        Variant(name: "long", row: row("f", unread: true, subject: String(repeating: "A subject that runs on ", count: 6),
                                       preview: String(repeating: "and a preview that runs on ", count: 8))),
        Variant(name: "selected", row: row("g", unread: true), selected: true),
        Variant(name: "ticked", row: row("h", unread: false), inSelection: true),
        Variant(name: "empty", row: row("m", unread: true, subject: "", preview: "", date: "")),
        Variant(name: "no-preview", row: row("n", unread: false, preview: "")),
        Variant(name: "long-sender", row: row("o", unread: true, senderName: "Gregor Ojstersek from Engineering Leadership")),
        Variant(name: "hovered-long-sender", row: row("p", unread: true, senderName: "Gregor Ojstersek from Engineering Leadership"), hovered: true),
        // A newsletter's preview: an emoji and a zero-width space, cut well short. String drawing
        // squeezed such a line before cutting it, so it spread apart under the pointer.
        Variant(name: "newsletter", row: row(
            "r", unread: false, subject: "When worker threads beat processes for efficiency",
            preview: "#\u{200B}643 — October 8, 2026 — Read on the Web 📝 We're back after taking last week off – you didn't miss an issue :-) If you want one neat thing to check out today, read on",
            date: "8 Oct", senderName: "Weekly Digest", sender: "digest@weekly.example"
        )),
        Variant(name: "thread-starred-pinned", row: row("s", unread: false, flagged: true, pinned: true, count: 12, date: "4 Sep")),
        Variant(name: "hovered-thread", row: row("t", unread: true, count: 2, date: "20:17"), hovered: true),
        // Label chips before the date: two and "+N", a long title cut short.
        Variant(name: "labels", row: row("s", unread: true).replacing(labelTitles: ["Work", "Receipts", "Travel"])),
        Variant(name: "label-long", row: row("t", unread: false).replacing(labelTitles: ["Quarterly planning and budget reviews"])),
        Variant(name: "hovered-labels", row: row("u", unread: false).replacing(labelTitles: ["Work"]), hovered: true),
        // Two wide chips don't fit the fixed chip slot: one chip and "+2" do.
        Variant(name: "labels-fallback", row: row("w2", unread: false, flagged: true)
            .replacing(labelTitles: ["Quarterly planning", "Receipts and invoices", "Travel"])),
        Variant(name: "selected-labels", row: row("v", unread: true).replacing(labelTitles: ["Family", "Travel"]), selected: true),
        Variant(name: "hovered-unread", row: row("i", unread: true), hovered: true),
        Variant(name: "hovered-read", row: row("j", unread: false), hovered: true),
        Variant(name: "hovered-starred", row: row("k", unread: false, flagged: true), hovered: true),
        Variant(name: "hovered-selected", row: row("l", unread: true), selected: true, hovered: true),
        Variant(name: "selected-starred-thread", row: row("u", unread: true, flagged: true, count: 2, date: "04:12"), selected: true),
        Variant(name: "hovered-starred-thread", row: row("v", unread: true, flagged: true, count: 2, date: "04:12"), hovered: true),
        Variant(name: "hovered-pinned-starred", row: row("w", unread: false, flagged: true, pinned: true), hovered: true),
        // The count after the name: a long name cuts short to leave it room.
        Variant(name: "long-sender-thread", row: row("y", unread: false, count: 4, senderName: "Gregor Ojstersek from Engineering Leadership")),
        Variant(name: "selected-read-thread", row: row("z", unread: false, count: 3, date: "09:12"), selected: true),
        Variant(name: "wide-date-big-count", row: row("x", unread: false, count: 128, date: "4 Nov 2025")),
        // A wide window's row, stopped at `MailboxListMetrics.maxRowWidth`.
        Variant(name: "capped-labels", row: row("c1", unread: true, flagged: true).replacing(labelTitles: ["Work"]),
                selected: true, trailingInset: 140),
        Variant(name: "capped-hovered", row: row("c2", unread: false), hovered: true, trailingInset: 140),
    ]

    func testNativeRowsMatchTheSwiftUIRowsInBothAppearances() throws {
        let painter = MacMailRowPainter()
        let size = CGSize(width: 1_180, height: MailboxListMetrics.wide.fixedRowHeight)
        let out = FileManager.default.temporaryDirectory.appendingPathComponent("native-rows", isDirectory: true)
        try? FileManager.default.createDirectory(at: out, withIntermediateDirectories: true)
        var report: [String] = []
        for appearanceName in [NSAppearance.Name.darkAqua, .aqua] {
            let appearance = try XCTUnwrap(NSAppearance(named: appearanceName))
            for variant in variants {
                let content = AnyView(MailMessageListRow(
                    row: variant.row, selected: variant.selected, widthClass: .wide, mailActions: .preview(),
                    labelActions: .preview(), quickActionFocus: .init(), openMessage: { _ in },
                    openLabelCommandCenter: { _ in }, performMessageAction: { _, _ in },
                    inSelection: variant.inSelection
                )
                .padding(.horizontal, MacMailRowNativePainter.rowInset)
                .padding(.trailing, variant.trailingInset)
                .environment(\.mailAccessibilityPreviewOverrides,
                             MailAccessibilityPreviewOverrides(hoveredMailboxRowID: variant.hovered ? variant.row.id : nil)))
                _ = painter.paint(content, size: size, appearance: appearance)
                // The trailing slot fades between the date and the actions: draw it once settled.
                RunLoop.main.run(until: Date().addingTimeInterval(0.3))
                let swiftUI = try XCTUnwrap(painter.paint(content, size: size, appearance: appearance))
                let scale = CGFloat(swiftUI.width) / size.width
                let native = try XCTUnwrap(MacMailRowNativePainter.paint(
                    variant.row,
                    look: .init(selected: variant.selected, inSelection: variant.inSelection,
                                overlayInset: variant.trailingInset, hovered: variant.hovered,
                                quickActions: variant.hovered),
                    size: size, scale: scale, appearance: appearance
                ))
                let name = "\(appearanceName.rawValue)-\(variant.name)"
                write(swiftUI, to: out.appendingPathComponent("\(name)-swiftui.png"))
                write(native, to: out.appendingPathComponent("\(name)-native.png"))
                let difference = Self.difference(swiftUI, native)
                report.append("\(name): \(String(format: "%.3f%%", difference.fraction * 100)) differ, columns \(difference.columns)")
                // The action icons line up to a hundredth of a pixel; their edges are smoothed a
                // little differently, which this allows. Everything else is drawn the same.
                let tolerance = variant.hovered ? 0.006 : 0.0005
                XCTAssertLessThan(difference.fraction, tolerance, "\(name) differs: \(difference.columns)")
            }
        }
        print("NATIVE_ROW_REPORT (\(out.path))\n" + report.joined(separator: "\n"))
    }

    /// The date headers are painted too, and must match `MailListDateHeader`.
    func testNativeDateHeadersMatchTheSwiftUIHeaderInBothAppearances() throws {
        let painter = MacMailRowPainter()
        for appearanceName in [NSAppearance.Name.darkAqua, .aqua] {
            let appearance = try XCTUnwrap(NSAppearance(named: appearanceName))
            for isFirst in [true, false] {
                let size = CGSize(width: 1_180, height: MailListDateHeaderMetrics.height(isFirst: isFirst))
                let content = AnyView(MailListDateHeader(title: "Earlier this month")
                    .padding(.horizontal, MacMailRowNativePainter.rowInset))
                let swiftUI = try XCTUnwrap(painter.paint(content, size: size, appearance: appearance))
                let scale = CGFloat(swiftUI.width) / size.width
                let native = try XCTUnwrap(MacMailRowNativePainter.paintHeader(
                    "Earlier this month", size: size, scale: scale, appearance: appearance
                ))
                let difference = Self.difference(swiftUI, native)
                XCTAssertLessThan(difference.fraction, 0.0005, "\(appearanceName.rawValue) header (first: \(isFirst)) differs: \(difference.columns)")
            }
        }
    }

    private func write(_ image: CGImage, to url: URL) {
        let rep = NSBitmapImageRep(cgImage: image)
        try? rep.representation(using: .png, properties: [:])?.write(to: url)
    }

    /// The share of pixels that differ visibly, and the x ranges (in pixels) where they do.
    private static func difference(_ a: CGImage, _ b: CGImage) -> (fraction: Double, columns: String) {
        let width = a.width, height = a.height
        guard b.width == width, b.height == height else { return (1, "sizes \(a.width)x\(a.height) vs \(b.width)x\(b.height)") }
        func pixels(_ image: CGImage) -> [UInt8] {
            var data = [UInt8](repeating: 0, count: width * height * 4)
            let context = CGContext(data: &data, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
                                    space: CGColorSpace(name: CGColorSpace.sRGB)!, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
            context.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))
            return data
        }
        let pa = pixels(a), pb = pixels(b)
        var differing = 0
        var columns = [Bool](repeating: false, count: width)
        for y in 0..<height {
            for x in 0..<width {
                let i = (y * width + x) * 4
                let delta = (0..<4).map { abs(Int(pa[i + $0]) - Int(pb[i + $0])) }.max() ?? 0
                if delta > 48 { differing += 1; columns[x] = true }
            }
        }
        var ranges: [String] = []
        var start: Int?
        for x in 0...width {
            let on = x < width && columns[x]
            if on, start == nil { start = x }
            if !on, let s = start { ranges.append("\(s)-\(x - 1)"); start = nil }
        }
        return (Double(differing) / Double(width * height), ranges.prefix(12).joined(separator: " "))
    }
}
#endif
