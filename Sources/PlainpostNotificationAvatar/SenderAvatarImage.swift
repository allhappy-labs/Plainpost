import CoreGraphics
import CoreText
import Foundation
import ImageIO
#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

/// The small square images a notification shows as the sender's photo: a contact photo or site
/// icon scaled to one size, or the app's solid monogram (`MailSenderAvatar.Style.solid`) drawn
/// without SwiftUI, so the notification service extension can draw it too. The system masks a
/// communication notification's sender image to a circle; the monogram is a disc anyway.
public enum SenderAvatarImage {
    /// Every notification avatar's width and height in pixels: the 40 pt sender image at @3x.
    public static let pixelSize = 120

    /// The monogram as PNG: the sender's two colours as a diagonal gradient disc, white
    /// initials (or the brand's glyph) on it, as the mail list's solid avatar.
    public static func monogramPNG(_ monogram: SenderMonogram, pixelSize: Int = pixelSize) -> Data? {
        let side = CGFloat(pixelSize)
        guard pixelSize > 0, let context = bitmapContext(side: pixelSize) else { return nil }
        let colors = monogram.colors
        context.saveGState()
        context.addEllipse(in: CGRect(x: 0, y: 0, width: side, height: side))
        context.clip()
        if let gradient = CGGradient(
            colorsSpace: CGColorSpace(name: CGColorSpace.sRGB),
            colors: [cgColor(colors.light), cgColor(colors.deep)] as CFArray,
            locations: [0, 1]
        ) {
            // Top leading to bottom trailing; Core Graphics' origin is the bottom left.
            context.drawLinearGradient(gradient, start: CGPoint(x: 0, y: side), end: CGPoint(x: side, y: 0), options: [])
        }
        context.restoreGState()
        if let symbol = monogram.brand.symbol, drawSymbol(symbol, pointSize: max(11, side * 0.36), in: context, side: side) {
            // Drawn.
        } else {
            drawInitials(monogram.avatarInitials(size: 40), pointSize: max(10, side * 0.32), in: context, side: side)
        }
        guard let image = context.makeImage() else { return nil }
        return encode(image, opaque: false)
    }

    /// `data` (any image ImageIO reads) centre-cropped to a square and scaled to `pixelSize`:
    /// JPEG when `opaque` (a contact photo), PNG otherwise (a site icon keeps its transparency).
    /// Nil when it isn't an image.
    public static func normalized(_ data: Data, opaque: Bool, pixelSize: Int = pixelSize) -> Data? {
        guard pixelSize > 0, let source = CGImageSourceCreateWithData(data as CFData, nil),
              CGImageSourceGetCount(source) > 0,
              let properties = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
              let width = (properties[kCGImagePropertyPixelWidth] as? NSNumber)?.doubleValue,
              let height = (properties[kCGImagePropertyPixelHeight] as? NSNumber)?.doubleValue,
              width > 0, height > 0 else { return nil }
        // Decode no larger than the square needs: the short side at `pixelSize`.
        let scale = Double(pixelSize) / min(width, height)
        let longest = Int((max(width, height) * min(scale, 1)).rounded(.up))
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: max(longest, 1),
            kCGImageSourceShouldCacheImmediately: true,
        ]
        guard let decoded = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary),
              let context = bitmapContext(side: pixelSize) else { return nil }
        let side = CGFloat(pixelSize)
        let fill = max(side / CGFloat(decoded.width), side / CGFloat(decoded.height))
        let drawn = CGSize(width: CGFloat(decoded.width) * fill, height: CGFloat(decoded.height) * fill)
        context.interpolationQuality = .high
        context.draw(decoded, in: CGRect(x: (side - drawn.width) / 2, y: (side - drawn.height) / 2, width: drawn.width, height: drawn.height))
        guard let image = context.makeImage() else { return nil }
        return encode(image, opaque: opaque)
    }

    // MARK: Drawing

    private static func bitmapContext(side: Int) -> CGContext? {
        CGContext(
            data: nil, width: side, height: side, bitsPerComponent: 8, bytesPerRow: 0,
            space: CGColorSpace(name: CGColorSpace.sRGB) ?? CGColorSpaceCreateDeviceRGB(),
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        )
    }

    private static func cgColor(_ hex: UInt32) -> CGColor {
        CGColor(
            srgbRed: CGFloat((hex >> 16) & 0xFF) / 255, green: CGFloat((hex >> 8) & 0xFF) / 255,
            blue: CGFloat(hex & 0xFF) / 255, alpha: 1
        )
    }

    private static func drawInitials(_ text: String, pointSize: CGFloat, in context: CGContext, side: CGFloat) {
        let base = CTFontCreateUIFontForLanguage(.system, pointSize, nil)
            ?? CTFontCreateWithName("Helvetica" as CFString, pointSize, nil)
        let font = CTFontCreateCopyWithSymbolicTraits(base, pointSize, nil, .traitBold, .traitBold) ?? base
        let attributes: [CFString: Any] = [
            kCTFontAttributeName: font,
            kCTForegroundColorAttributeName: CGColor(srgbRed: 1, green: 1, blue: 1, alpha: 1),
        ]
        guard let string = CFAttributedStringCreate(nil, text as CFString, attributes as CFDictionary) else { return }
        let line = CTLineCreateWithAttributedString(string)
        // Centre the letters' ink, not their line box, as SwiftUI's Text centres in the disc.
        let bounds = CTLineGetImageBounds(line, context)
        context.textPosition = CGPoint(x: (side - bounds.width) / 2 - bounds.minX, y: (side - bounds.height) / 2 - bounds.minY)
        CTLineDraw(line, context)
    }

    /// Draws the SF Symbol in white, centred; false when the platform has no such symbol.
    private static func drawSymbol(_ name: String, pointSize: CGFloat, in context: CGContext, side: CGFloat) -> Bool {
#if canImport(UIKit)
        let configuration = UIImage.SymbolConfiguration(pointSize: pointSize, weight: .semibold)
        guard let image = UIImage(systemName: name, withConfiguration: configuration)?
            .withTintColor(.white, renderingMode: .alwaysOriginal) else { return false }
        let size = image.size
        // UIKit draws top-down: flip for it, then restore.
        context.saveGState()
        context.translateBy(x: 0, y: side)
        context.scaleBy(x: 1, y: -1)
        UIGraphicsPushContext(context)
        image.draw(in: CGRect(x: (side - size.width) / 2, y: (side - size.height) / 2, width: size.width, height: size.height))
        UIGraphicsPopContext()
        context.restoreGState()
        return true
#elseif canImport(AppKit)
        let configuration = NSImage.SymbolConfiguration(pointSize: pointSize, weight: .semibold)
            .applying(NSImage.SymbolConfiguration(paletteColors: [.white]))
        guard let image = NSImage(systemSymbolName: name, accessibilityDescription: nil)?
            .withSymbolConfiguration(configuration) else { return false }
        let size = image.size
        NSGraphicsContext.saveGraphicsState()
        NSGraphicsContext.current = NSGraphicsContext(cgContext: context, flipped: false)
        image.draw(in: CGRect(x: (side - size.width) / 2, y: (side - size.height) / 2, width: size.width, height: size.height))
        NSGraphicsContext.restoreGraphicsState()
        return true
#else
        return false
#endif
    }

    private static func encode(_ image: CGImage, opaque: Bool) -> Data? {
        let data = NSMutableData()
        let type = (opaque ? "public.jpeg" : "public.png") as CFString
        guard let destination = CGImageDestinationCreateWithData(data, type, 1, nil) else { return nil }
        let properties: [CFString: Any] = opaque ? [kCGImageDestinationLossyCompressionQuality: 0.82] : [:]
        CGImageDestinationAddImage(destination, image, properties as CFDictionary)
        guard CGImageDestinationFinalize(destination) else { return nil }
        return data as Data
    }
}
