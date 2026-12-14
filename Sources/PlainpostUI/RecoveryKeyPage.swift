import CoreGraphics
import PlainpostAccountRuntime
import SwiftUI
import UniformTypeIdentifiers
#if os(macOS)
import AppKit
import PDFKit
#else
import UIKit
#endif

/// What the printed page holds. It lives only while the page is on screen.
public struct RecoveryKeyPageContent: Identifiable, Equatable, Sendable, CustomStringConvertible, CustomReflectable {
    public let id = UUID()
    public let words: [String]
    /// The code in the QR: the seed, and the address on your own server.
    public let code: String
    /// Shown on your own server only; hosted recovery finds it after Sign in with Apple.
    public let address: String?
    public let hosted: Bool

    public static func == (lhs: Self, rhs: Self) -> Bool { lhs.id == rhs.id }
    public var description: String { "RecoveryKeyPageContent" }
    public var customMirror: Mirror { Mirror(self, children: []) }
}

/// One US Letter page, in fixed colors: it is printed.
struct RecoveryKeyPageView: View {
    let content: RecoveryKeyPageContent
    static let pageSize = CGSize(width: 612, height: 792)

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            Text(PlainpostSyncCopy.recoveryKeyPageTitle).font(PlainpostTokens.Typography.printed(24, weight: .bold))
            Text(PlainpostSyncCopy.recoveryKeyPageWarning(hosted: content.hosted)).font(PlainpostTokens.Typography.printed(13))
            Text(PlainpostSyncCopy.recoveryKeyPageWords).font(PlainpostTokens.Typography.printed(15, weight: .semibold))
            LazyVGrid(columns: Array(repeating: GridItem(.flexible(), alignment: .leading), count: 3), alignment: .leading, spacing: 8) {
                ForEach(Array(content.words.enumerated()), id: \.offset) { index, word in
                    // Padded so the words line up past 9.
                    Text(String(format: "%2d. ", index + 1) + word).font(PlainpostTokens.Typography.printed(14, design: .monospaced))
                }
            }
            if let image = NodeJoinQRCode.image(for: content.code) {
                Image(decorative: image, scale: 1).interpolation(.none).resizable().frame(width: 170, height: 170)
            }
            if let address = content.address {
                Text(PlainpostSyncCopy.recoveryKeyPageAddress).font(PlainpostTokens.Typography.printed(13, weight: .semibold))
                Text(address).font(PlainpostTokens.Typography.printed(13, design: .monospaced))
            }
            Spacer(minLength: 0)
        }
        .padding(44)
        .foregroundStyle(.black)
        .frame(width: Self.pageSize.width, height: Self.pageSize.height, alignment: .topLeading)
        .background(.white)
    }
}

/// The page on screen: the printed page, whole, scaled down to the width it's given (an iPhone's
/// sheet, the Mac's 560 pt one) and never up, as a sheet of paper with a hairline edge. The page
/// itself keeps its print size, so the preview is exactly what prints and saves.
struct RecoveryKeyPagePreview: View {
    let content: RecoveryKeyPageContent

    var body: some View {
        let page = RecoveryKeyPageView.pageSize
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous)
        GeometryReader { proxy in
            let scale = min(1, proxy.size.width / page.width)
            RecoveryKeyPageView(content: content)
                .scaleEffect(scale, anchor: .topLeading)
                .frame(width: page.width * scale, height: page.height * scale, alignment: .topLeading)
        }
        .aspectRatio(page.width / page.height, contentMode: .fit)
        .frame(maxWidth: page.width)
        .clipShape(shape)
        .overlay(shape.strokeBorder(PlainpostTokens.Palette.cardStroke, lineWidth: 1))
        .frame(maxWidth: .infinity)
        .accessibilityElement(children: .contain)
    }
}

enum RecoveryKeyPrinting {
    /// The page as a one-page PDF.
    @MainActor
    static func pdfData(_ content: RecoveryKeyPageContent) -> Data? {
        let renderer = ImageRenderer(content: RecoveryKeyPageView(content: content))
        let data = NSMutableData()
        var box = CGRect(origin: .zero, size: RecoveryKeyPageView.pageSize)
        guard let consumer = CGDataConsumer(data: data), let context = CGContext(consumer: consumer, mediaBox: &box, nil) else { return nil }
        renderer.render { _, draw in
            context.beginPDFPage(nil)
            draw(context)
            context.endPDFPage()
        }
        context.closePDF()
        return data as Data
    }

    /// Shows the system's print panel, and says whether the print went. A cancelled one isn't a copy.
    @MainActor
    static func printPage(_ content: RecoveryKeyPageContent, finished: @escaping @MainActor (Bool) -> Void) {
        guard let data = pdfData(content) else { return finished(false) }
        #if os(macOS)
        guard let document = PDFDocument(data: data), let operation = document.printOperation(for: NSPrintInfo.shared, scalingMode: .pageScaleToFit, autoRotate: false) else { return finished(false) }
        finished(operation.run())
        #else
        guard UIPrintInteractionController.isPrintingAvailable else { return finished(false) }
        let controller = UIPrintInteractionController.shared
        let info = UIPrintInfo.printInfo()
        info.jobName = PlainpostSyncCopy.recoveryKeyPageTitle
        info.outputType = .grayscale
        controller.printInfo = info
        controller.printingItem = data
        controller.present(animated: true) { controller, completed, _ in
            // The shared controller would otherwise hold the page's bytes for the app's life.
            controller.printingItem = nil
            controller.printInfo = nil
            MainActor.assumeIsolated { finished(completed) }
        }
        #endif
    }
}

struct RecoveryKeyPDFDocument: FileDocument {
    static var readableContentTypes: [UTType] { [.pdf] }
    let data: Data

    @MainActor
    init(content: RecoveryKeyPageContent) {
        data = RecoveryKeyPrinting.pdfData(content) ?? Data()
    }

    init(configuration: ReadConfiguration) throws {
        guard let data = configuration.file.regularFileContents else { throw CocoaError(.fileReadCorruptFile) }
        self.data = data
    }

    func fileWrapper(configuration: WriteConfiguration) throws -> FileWrapper {
        FileWrapper(regularFileWithContents: data)
    }
}
