#if os(macOS)
import AppKit
import SwiftUI

/// Draws the Mac list's common row (the wide layout: read dot, fixed sender column with the
/// thread's count after the name, subject and preview, then the trailing state slot of pin, star
/// and date, or the hover actions in its place) and the date headers with Core Text, about ten times faster than
/// SwiftUI lays the same row out. It draws what `MailMessageListRow` draws for a row without
/// the pointer over it, label chips included, at the same places (`MacMailRowNativePainterTests`
/// compares the two pixel by pixel), so a row coming to life under the pointer doesn't move. Rows with
/// anything else (a draft marker, signal icons, a reminder chip, the bulk checkbox, the
/// narrow layout) return nil and are drawn by SwiftUI.
@MainActor
enum MacMailRowNativePainter {
    struct Look: Equatable {
        var selected = false
        var inSelection = false
        var overlayInset: CGFloat = 0
        var readStateDisabled = false
        /// The pointer is over the row: the read ring shows on a read row.
        var hovered = false
        /// Done, Remind Me and Star in the state slot, in place of the star and time (hovered).
        var quickActions = false
    }

    // Made once: a font made for each row set up its glyph caches again every time.
    private static let senderUnread = NSFont.systemFont(ofSize: 13, weight: .semibold)
    private static let senderRead = NSFont.systemFont(ofSize: 13, weight: .regular)
    private static let body = NSFont.preferredFont(forTextStyle: .body)
    private static let subjectUnread = NSFont.systemFont(ofSize: body.pointSize, weight: nsWeight(MailboxRowStyle.subjectWeight(unread: true)))
    private static let subjectRead = NSFont.systemFont(ofSize: body.pointSize, weight: nsWeight(MailboxRowStyle.subjectWeight(unread: false)))

    /// `MailboxRowStyle`'s SwiftUI weights for Core Text.
    private static func nsWeight(_ weight: Font.Weight) -> NSFont.Weight {
        switch weight {
        case .semibold: .semibold
        case .medium: .medium
        case .bold: .bold
        default: .regular
        }
    }
    private static let caption = NSFont.preferredFont(forTextStyle: .caption1)
    /// Tabular digits, so the times ("09:44", "18:44") line up down the column.
    private static let dateFont = NSFont.monospacedDigitSystemFont(ofSize: MailboxRowStyle.dateFontSize, weight: .regular)
    private static let countFont = NSFont.monospacedDigitSystemFont(ofSize: MailboxRowStyle.countFontSize, weight: .regular)
    private static let headerFont = NSFont.systemFont(ofSize: MailListDateHeaderMetrics.fontSize, weight: .medium)
    private static let headerColor = NSColor(MailListDateHeaderMetrics.color)
    private static let countColor = NSColor(MailboxRowStyle.countColor)
    // Dynamic colours: each resolves for the appearance it's drawn in.
    private static let primary = NSColor(PlainpostTokens.Palette.primaryText)
    private static let secondary = NSColor(PlainpostTokens.Palette.secondaryText)
    private static let unreadTitle = NSColor(MailboxRowStyle.unreadTitle)
    private static let readSender = NSColor(MailboxRowStyle.readSender)
    private static let readSubject = NSColor(MailboxRowStyle.readSubject)
    private static let preview = NSColor(MailboxRowStyle.preview)
    private static let star = NSColor(MailboxRowStyle.starColor)
    private static let starFont = NSFont.systemFont(ofSize: MailboxRowStyle.starSize)
    private static let unreadDot = NSColor(PlainpostTokens.Palette.accent)
    private static let selectionFill = NSColor(PlainpostTokens.RowSelection.listSelected)
    private static let hoverFill = NSColor(PlainpostTokens.RowSelection.listHover)
    private static let selectionBar = NSColor(PlainpostTokens.Palette.selectionBar)
    private static let actionFont = NSFont.systemFont(ofSize: 13, weight: .medium)

    /// The table cell's margin each side (the inset list's), then the row's own padding.
    static let rowInset: CGFloat = 9

    static func canDraw(_ row: MessageRowModel, widthClass: MailboxListWidthClass, ticking: Bool,
                        replyDraftKeys: Set<String>, autoDraftKeys: Set<String>) -> Bool {
        widthClass == .wide && !ticking && !row.isReturnedReminder
            && SmartInboxSignalSet(priority: row.smartPriority, requiresAction: row.requiresAction).items.isEmpty
            && MailRowContent.draftMarker(for: row, replyDraftKeys: replyDraftKeys, autoDraftKeys: autoDraftKeys) == nil
    }

    static func paint(_ row: MessageRowModel, look: Look, size: CGSize, scale: CGFloat, appearance: NSAppearance,
                      colorSpace: CGColorSpace? = nil) -> CGImage? {
        render(size: size, scale: scale, appearance: appearance, colorSpace: colorSpace) {
            draw(row, look: look, size: size, scale: scale)
        }
    }

    /// A date header ("Today", "October"): its title at the foot of the row, where the rows'
    /// senders start, a quiet 12 pt medium label, no rule. `MailListDateHeader` draws the same.
    static func paintHeader(_ title: String, overlayInset: CGFloat = 0, size: CGSize, scale: CGFloat,
                            appearance: NSAppearance, colorSpace: CGColorSpace? = nil) -> CGImage? {
        render(size: size, scale: scale, appearance: appearance, colorSpace: colorSpace) {
            drawingScale = scale
            let left = rowInset + MailListDateHeaderMetrics.leadingInset
            let right = size.width - rowInset - MailboxListMetrics.horizontalPadding - overlayInset
            guard right > left else { return }
            let line = MailListDateHeaderMetrics.lineHeight
            drawLine(attributed(title, font: headerFont, color: headerColor),
                     in: NSRect(x: left, y: size.height - MailListDateHeaderMetrics.spaceBelow - line, width: right - left, height: line),
                     alignment: .left)
        }
    }

    private static func render(size: CGSize, scale: CGFloat, appearance: NSAppearance, colorSpace: CGColorSpace?,
                               _ body: () -> Void) -> CGImage? {
        let pixelsWide = Int((size.width * scale).rounded(.up)), pixelsHigh = Int((size.height * scale).rounded(.up))
        // In the display's colour space and byte order, so Core Animation shows the picture as
        // it is: a picture in another space was converted, on the main thread, as it went on screen.
        guard pixelsWide > 0, pixelsHigh > 0,
              let cg = CGContext(
                data: nil, width: pixelsWide, height: pixelsHigh, bitsPerComponent: 8, bytesPerRow: 0,
                space: colorSpace ?? CGColorSpace(name: CGColorSpace.sRGB)!,
                bitmapInfo: CGImageAlphaInfo.premultipliedFirst.rawValue | CGBitmapInfo.byteOrder32Little.rawValue
              ) else { return nil }
        // Top-left origin, as the row lays out; a flipped context, so text draws upright.
        cg.scaleBy(x: scale, y: scale)
        cg.translateBy(x: 0, y: size.height)
        cg.scaleBy(x: 1, y: -1)
        let context = NSGraphicsContext(cgContext: cg, flipped: true)
        appearance.performAsCurrentDrawingAppearance {
            NSGraphicsContext.saveGraphicsState()
            NSGraphicsContext.current = context
            body()
            NSGraphicsContext.restoreGraphicsState()
        }
        return cg.makeImage()
    }

    /// The scale the current picture is drawn at (one picture at a time, on the main thread).
    private static var drawingScale: CGFloat = 2

    private static func draw(_ row: MessageRowModel, look: Look, size: CGSize, scale: CGFloat) {
        drawingScale = scale
        let left = rowInset
        let right = size.width - rowInset - look.overlayInset
        guard right > left else { return }
        if look.selected || look.inSelection {
            selectionFill.setFill()
            NSRect(x: left, y: 0, width: right - left, height: size.height).fill()
        } else if look.hovered {
            hoverFill.setFill()
            NSRect(x: left, y: 0, width: right - left, height: size.height).fill()
        }
        if look.selected {
            selectionBar.setFill()
            NSRect(x: left, y: 0, width: PlainpostTokens.Shell.selectionBarWidth, height: size.height).fill()
        }
        let midY = size.height / 2
        let contentLeft = left + MailboxListMetrics.leadingPadding
        let contentRight = right - MailboxListMetrics.horizontalPadding
        let identity = MailSenderIdentity(sender: row.sender, displayName: row.senderDisplayName)
        // The read dot, centred in its gutter where the row starts; no avatar.
        var senderLeft = contentLeft
        if MailboxListMetrics.showsReadDot {
            if row.isUnread {
                let diameter = MailboxListMetrics.unreadDotDiameter
                unreadDot.setFill()
                NSBezierPath(ovalIn: NSRect(x: contentLeft + (MailboxListMetrics.unreadGutterWidth - diameter) / 2,
                                            y: midY - diameter / 2, width: diameter, height: diameter)).fill()
            }
            senderLeft += MailboxListMetrics.readDotRegionWidth
        }
        // The state slot against the trailing edge: [pin][star][date] at rest; under the pointer
        // Done, Remind Me and Star take its place.
        let lanes = trailingLanes(row, scale: scale)
        let slotLeft = contentRight - lanes.slotWidth
        if look.quickActions {
            let width = MailboxListMetrics.quickActionButtonWidth, height = MailboxListMetrics.quickActionButtonSize
            let actionsLeft = contentRight - MailboxListMetrics.trailingActionSlotWidth
            for (index, action) in MailboxRowHoverActions.all.enumerated() {
                let left = actionsLeft + CGFloat(index) * width
                let base = MailboxRowHoverActionBar.usesStarColor(action, isStarred: row.isFlagged) ? star : secondary
                drawSymbol(MailboxRowHoverActionBar.systemImage(action, isStarred: row.isFlagged), font: actionFont,
                           weight: .medium, color: look.readStateDisabled ? scaled(base, by: 0.5) : base,
                           centredIn: NSRect(x: left, y: midY - height / 2, width: width, height: height))
            }
        } else {
            var x = contentRight - lanes.dateWidth
            if let date = lanes.date {
                // Right-aligned in its lane.
                drawLine(date.text, in: NSRect(x: contentRight - date.width, y: 0, width: date.width, height: size.height),
                         alignment: .left)
            }
            x -= MailboxRowStyle.clusterSpacing
            if row.isFlagged {
                _ = drawSymbol("star.fill", font: starFont, color: star, trailingAt: x, midY: midY)
            }
            x -= MailboxRowStyle.starLaneWidth + MailboxRowStyle.clusterSpacing
            if row.isPinned {
                _ = drawSymbol("pin.fill", font: caption, color: secondary, trailingAt: x, midY: midY)
            }
        }
        // The chip lane (`MailRowChipSlot`): the label chips right-aligned 8 pt before the state
        // slot, and the text runs to 8 pt before the first chip; without chips, to 8 pt before
        // the state slot.
        var buttonRight = slotLeft - MailboxListMetrics.chipSlotGap
        if !row.labelTitles.isEmpty {
            let chipsLeft = drawLabelChips(MailRowLabelChips(row.labelTitles), trailingAt: buttonRight, midY: midY, scale: scale)
            buttonRight = chipsLeft - MailboxListMetrics.chipSlotGap
        }
        let senderFont = row.isUnread ? senderUnread : senderRead
        // The fixed sender column, then 16 pt, then the subject: one x for every subject.
        let senderWidth = min(MailboxListMetrics.wide.senderColumnWidth ?? 150, max(0, buttonRight - senderLeft))
        // The name at its own width, cut short to leave the count room, then the count 5 pt
        // after it (`MailRowSenderCountLayout`).
        let count = row.threadMessageCount > 1
            ? attributed("\(row.threadMessageCount)", font: countFont, color: countColor) : nil
        let countWidth = count.map { pixelWidth($0, scale: scale) + MailboxRowStyle.countGap } ?? 0
        let sender = attributed(identity.displayName, font: senderFont, color: row.isUnread ? unreadTitle : readSender)
        let nameWidth = max(0, min(pixelWidth(sender, scale: scale), senderWidth - countWidth))
        drawLine(sender, in: NSRect(x: senderLeft, y: 0, width: nameWidth, height: size.height), alignment: .left)
        if let count {
            drawLine(count, in: NSRect(x: senderLeft + nameWidth + MailboxRowStyle.countGap, y: 0,
                                       width: countWidth - MailboxRowStyle.countGap, height: size.height), alignment: .left)
        }
        let textLeft = senderLeft + senderWidth + MailboxListMetrics.senderSubjectGap
        let available = buttonRight - textLeft
        guard available > 0 else { return }
        let subjectFont = row.isUnread ? subjectUnread : subjectRead
        let subject = attributed(MailboxRowLines.oneLine(row.subject, limit: 200), font: subjectFont,
                                 color: row.isUnread ? unreadTitle : readSubject)
        // SwiftUI sizes a text to the next device pixel.
        let subjectWidth = min((subject.size().width * scale).rounded(.up) / scale, available)
        drawLine(subject, in: NSRect(x: textLeft, y: 0, width: subjectWidth, height: size.height), alignment: .left)
        let previewLeft = textLeft + subjectWidth + MailboxListMetrics.subjectPreviewSpacing
        if buttonRight - previewLeft > 4 {
            let previewText = attributed(MailboxRowLines.oneLine(row.preview, limit: 300), font: body, color: preview)
            drawLine(previewText, in: NSRect(x: previewLeft, y: 0, width: buttonRight - previewLeft, height: size.height), alignment: .left)
        }
    }

    /// Where a row's hover actions sit, in the row's coordinates (`width` wide, the cell's
    /// margins included): the state slot's trailing 72 pt, against the row's trailing edge,
    /// whatever else the row has (a reminder's mark only widens the slot to the left). A click
    /// there on a row shown as a picture brings it to life to take the click.
    static func quickActionsSpan(for row: MessageRowModel, width: CGFloat, overlayInset: CGFloat = 0,
                                 scale: CGFloat = 2) -> ClosedRange<CGFloat> {
        let contentRight = width - rowInset - overlayInset - MailboxListMetrics.horizontalPadding
        let actionsLeft = contentRight - MailboxListMetrics.trailingActionSlotWidth
        return max(0, actionsLeft - 2)...max(0, contentRight + 2)
    }

    private struct ChipKey: Hashable {
        let text: String
        let tintIndex: Int?
        let dark: Bool
        let scale: CGFloat
    }

    /// Chip pictures, drawn once each by SwiftUI (`MailRowLabelChip`, as `MailRowLabelChipsView`
    /// shows it), so a chip here is the live row's to the pixel. A list has few labels: after the
    /// first rows every chip is a cached picture.
    private static var chipImages: [ChipKey: NSImage] = [:]

    private static func chipImage(_ text: String, tintIndex: Int?, scale: CGFloat) -> NSImage? {
        let dark = NSAppearance.currentDrawing().bestMatch(from: [.aqua, .darkAqua]) == .darkAqua
        let key = ChipKey(text: text, tintIndex: tintIndex, dark: dark, scale: scale)
        if let image = chipImages[key] { return image }
        let dot = tintIndex.map { MailRowLabelChips.tints[$0] }
        let renderer = ImageRenderer(content: MailRowLabelChip(text: text, dot: dot)
            .environment(\.colorScheme, dark ? .dark : .light))
        renderer.scale = scale
        guard let cg = renderer.cgImage else { return nil }
        let image = NSImage(cgImage: cg, size: NSSize(width: CGFloat(cg.width) / scale, height: CGFloat(cg.height) / scale))
        if chipImages.count > 512 { chipImages.removeAll() }
        chipImages[key] = image
        return image
    }

    /// `MailRowChipSlot`: the first of the chips' fallbacks (two chips and "+N", one and "+N",
    /// "+N") that fits the slot, 4 pt apart, centred on the row, the last one's trailing edge at
    /// `x`. Returns the first chip's leading edge.
    @discardableResult
    private static func drawLabelChips(_ chips: MailRowLabelChips, trailingAt x: CGFloat, midY: CGFloat, scale: CGFloat) -> CGFloat {
        func images(_ chips: MailRowLabelChips) -> [NSImage] {
            var items: [(String, Int?)] = chips.shown.map { (MailRowLabelChips.chipTitle($0), MailRowLabelChips.tintIndex($0)) }
            if let overflow = chips.overflowText { items.append((overflow, nil)) }
            return items.compactMap { chipImage($0.0, tintIndex: $0.1, scale: scale) }
        }
        func width(_ images: [NSImage]) -> CGFloat {
            images.reduce(0) { $0 + $1.size.width } + CGFloat(max(0, images.count - 1)) * MailRowChipSlot.spacing
        }
        let variants = chips.fallbacks.map(images)
        let images = variants.first { width($0) <= MailboxListMetrics.chipSlotWidth } ?? variants.last ?? []
        let total = width(images)
        var left = x - total
        let start = left
        for image in images {
            let top = ((midY - image.size.height / 2) * scale).rounded() / scale
            image.draw(in: NSRect(x: left, y: top, width: image.size.width, height: image.size.height),
                       from: .zero, operation: .sourceOver, fraction: 1, respectFlipped: true, hints: nil)
            left += image.size.width + MailRowChipSlot.spacing
        }
        return start
    }

    /// A text's width as SwiftUI sizes it: to the next device pixel.
    private static func pixelWidth(_ text: NSAttributedString, scale: CGFloat) -> CGFloat {
        (text.size().width * scale).rounded(.up) / scale
    }

    /// The trailing state slot, measured as `MailMessageListRow` lays it out (pin, the star's
    /// lane, the date's lane; never narrower than the actions).
    private struct Lanes {
        struct Measured {
            let text: NSAttributedString
            let width: CGFloat
        }

        let date: Measured?
        let dateWidth: CGFloat
        let slotWidth: CGFloat
    }

    private static func trailingLanes(_ row: MessageRowModel, scale: CGFloat) -> Lanes {
        // Texts take their width to the next device pixel, as SwiftUI sizes them.
        func measured(_ text: String, font: NSFont) -> Lanes.Measured? {
            guard !text.isEmpty else { return nil }
            let value = attributed(text, font: font, color: secondary)
            return .init(text: value, width: (value.size().width * scale).rounded(.up) / scale)
        }
        let date = measured(row.dateLabel, font: dateFont)
        let dateWidth = max(MailboxRowStyle.dateLaneWidth, date?.width ?? 0)
        var state = MailboxRowStyle.starLaneWidth + MailboxRowStyle.clusterSpacing + dateWidth
        if row.isPinned { state += symbolWidth("pin.fill", font: caption) + MailboxRowStyle.clusterSpacing }
        return Lanes(
            date: date,
            dateWidth: dateWidth,
            slotWidth: max(MailboxListMetrics.trailingActionSlotWidth, state)
        )
    }

    /// A symbol's width as SwiftUI lays it out: its alignment rect's (a 12 pt star's image is
    /// half a point wider than that).
    private static func symbolWidth(_ name: String, font: NSFont) -> CGFloat {
        NSImage(systemSymbolName: name, accessibilityDescription: nil)?
            .withSymbolConfiguration(NSImage.SymbolConfiguration(pointSize: font.pointSize, weight: .regular))?
            .alignmentRect.width ?? 0
    }

    private static func attributed(_ text: String, font: NSFont, color: NSColor) -> NSAttributedString {
        NSAttributedString(string: text, attributes: [.font: font, .foregroundColor: color])
    }

    /// One line, vertically centred in `rect`, cut with an ellipsis where it doesn't fit.
    private static func drawLine(_ text: NSAttributedString, in rect: NSRect, alignment: NSTextAlignment) {
        // An empty subject, preview or name draws nothing (and has no attributes to read).
        guard rect.width > 0, text.length > 0, let font = text.attribute(.font, at: 0, effectiveRange: nil) as? NSFont else { return }
        let lineHeight = (font.ascender - font.descender + font.leading).rounded(.up)
        let paragraph = NSMutableParagraphStyle()
        paragraph.lineBreakMode = .byTruncatingTail
        // String drawing squeezes a line that doesn't fit before it cuts it; SwiftUI's text
        // doesn't, so a long sender's letters spread apart as the row came to life under the
        // pointer.
        paragraph.allowsDefaultTighteningForTruncation = false
        paragraph.alignment = alignment
        let line = NSMutableAttributedString(attributedString: text)
        line.addAttribute(.paragraphStyle, value: paragraph, range: NSRange(location: 0, length: line.length))
        let box = NSRect(x: rect.minX, y: rect.midY - lineHeight / 2, width: rect.width, height: lineHeight)
        line.draw(with: box, options: [.usesLineFragmentOrigin, .truncatesLastVisibleLine])
    }

    /// `color` as drawn now (this appearance), its opacity times `factor`.
    private static func scaled(_ color: NSColor, by factor: CGFloat) -> NSColor {
        let resolved = color.usingColorSpace(.sRGB) ?? color
        return resolved.withAlphaComponent(resolved.alphaComponent * factor)
    }

    /// Draws a symbol in exactly `color`, its alignment box centred in `rect`, as SwiftUI
    /// places an `Image(systemName:)`.
    private static func drawSymbol(_ name: String, font: NSFont, weight: NSFont.Weight, color: NSColor, centredIn rect: NSRect) {
        guard let symbol = NSImage(systemSymbolName: name, accessibilityDescription: nil)?
            .withSymbolConfiguration(NSImage.SymbolConfiguration(pointSize: font.pointSize, weight: weight)) else { return }
        let size = symbol.size
        let alignment = symbol.alignmentRect
        // On the device pixel grid, one pixel right and down of the plain centre: where SwiftUI
        // puts a centred `Image(systemName:)` (as measured by `MacMailRowNativePainterTests`).
        let pixel = 1 / drawingScale
        func snap(_ value: CGFloat) -> CGFloat { (value * drawingScale).rounded(.up) / drawingScale }
        let origin = NSPoint(x: snap(rect.midX - size.width / 2) + pixel,
                             y: snap(rect.midY - (size.height - alignment.maxY) - alignment.height / 2) + pixel)
        drawTinted(symbol, color: color, in: NSRect(origin: origin, size: size))
    }

    /// The symbol in `color`, its opacity applied once: a see-through colour (the secondary
    /// grey, a muted tint) filled over the black template, or set as a palette colour, came
    /// out darker or fainter than SwiftUI draws it.
    private static func drawTinted(_ symbol: NSImage, color: NSColor, in rect: NSRect) {
        // Resolved here, for the appearance being drawn.
        let resolved = color.usingColorSpace(.sRGB) ?? color
        let opaque = resolved.withAlphaComponent(1)
        let tinted = NSImage(size: symbol.size, flipped: false) { bounds in
            symbol.draw(in: bounds)
            opaque.set()
            bounds.fill(using: .sourceIn)
            return true
        }
        tinted.draw(in: rect, from: .zero, operation: .sourceOver, fraction: resolved.alphaComponent,
                    respectFlipped: true, hints: nil)
    }

    /// Draws a symbol whose trailing edge is at `x`; returns its width.
    private static func drawSymbol(_ name: String, font: NSFont, color: NSColor, trailingAt x: CGFloat, midY: CGFloat) -> CGFloat {
        let configuration = NSImage.SymbolConfiguration(pointSize: font.pointSize, weight: .regular)
        guard let image = NSImage(systemSymbolName: name, accessibilityDescription: nil)?
            .withSymbolConfiguration(configuration) else { return 0 }
        let size = image.size
        // Its alignment rect's trailing edge at `x`, as SwiftUI places it.
        let trailing = x - image.alignmentRect.maxX
        drawTinted(image, color: color, in: NSRect(x: trailing, y: midY - size.height / 2, width: size.width, height: size.height))
        return image.alignmentRect.width
    }
}
#endif
