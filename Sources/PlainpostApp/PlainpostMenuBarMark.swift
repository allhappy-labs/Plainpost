import SwiftUI

/// The menu bar mark: the app icon's envelope as lines in a rounded square (100-unit canvas). The flap's fold rises to
/// the right, the wedge's two lower edges meet at a V, the bottom pocket's folds run from the V into the bottom
/// corners, and the seal dot sits inside the wedge. Folds run past the square and are clipped to it.
struct PlainpostMenuBarMarkGeometry {
    static let canvasSize: CGFloat = 100
    /// 1 pt at the menu bar's 18 pt.
    static let strokeWidth: CGFloat = 5.6
    static let outerRect = CGRect(x: 5, y: 5, width: 90, height: 90)
    // geometry: the mark's own drawn corner on its 100-pt canvas, not a UI radius
    static let cornerRadius: CGFloat = 24
    static let sealCenter = CGPoint(x: 49, y: 49.5)
    // geometry: the seal dot's drawn radius on the same canvas
    static let sealRadius: CGFloat = 5.4

    /// Where the wedge's lower edges and the bottom pocket's folds meet.
    static let vertex = CGPoint(x: 50, y: 72)
    static let flapFold = [CGPoint(x: 3, y: 55), CGPoint(x: 97, y: 25)]
    static let wedgeEdges = [CGPoint(x: 12, y: 52), vertex, CGPoint(x: 97, y: 42)]
    static let pocketFolds = [CGPoint(x: 4, y: 99), vertex, CGPoint(x: 96, y: 99)]
    static let folds = [flapFold, wedgeEdges, pocketFolds]

    /// The height of `line` at `x` (a straight fold from its first to its last point).
    static func y(on line: [CGPoint], at x: CGFloat) -> CGFloat {
        let start = line[0], end = line[line.count - 1]
        return start.y + (end.y - start.y) * (x - start.x) / (end.x - start.x)
    }

    static func drawingSquare(in rect: CGRect) -> CGRect {
        let side = min(rect.width, rect.height)
        return CGRect(
            x: rect.midX - side / 2,
            y: rect.midY - side / 2,
            width: side,
            height: side
        )
    }

    static func scale(in rect: CGRect) -> CGFloat {
        drawingSquare(in: rect).width / canvasSize
    }

    static func point(_ point: CGPoint, in rect: CGRect) -> CGPoint {
        let square = drawingSquare(in: rect)
        let scale = scale(in: rect)
        return CGPoint(
            x: square.minX + point.x * scale,
            y: square.minY + point.y * scale
        )
    }

    static func scaledRect(_ normalizedRect: CGRect, in rect: CGRect) -> CGRect {
        let square = drawingSquare(in: rect)
        let scale = scale(in: rect)
        return CGRect(
            x: square.minX + normalizedRect.minX * scale,
            y: square.minY + normalizedRect.minY * scale,
            width: normalizedRect.width * scale,
            height: normalizedRect.height * scale
        )
    }
}

private struct PlainpostMenuBarMarkFrameShape: Shape {
    func path(in rect: CGRect) -> Path {
        let scale = PlainpostMenuBarMarkGeometry.scale(in: rect)
        return Path(
            roundedRect: PlainpostMenuBarMarkGeometry.scaledRect(PlainpostMenuBarMarkGeometry.outerRect, in: rect),
            cornerSize: CGSize(
                width: PlainpostMenuBarMarkGeometry.cornerRadius * scale,
                height: PlainpostMenuBarMarkGeometry.cornerRadius * scale
            )
        )
    }
}

private struct PlainpostMenuBarMarkFoldsShape: Shape {
    func path(in rect: CGRect) -> Path {
        var path = Path()
        for fold in PlainpostMenuBarMarkGeometry.folds {
            path.addLines(fold.map { PlainpostMenuBarMarkGeometry.point($0, in: rect) })
        }
        return path
    }
}

private struct PlainpostMenuBarSealShape: Shape {
    func path(in rect: CGRect) -> Path {
        let scale = PlainpostMenuBarMarkGeometry.scale(in: rect)
        let center = PlainpostMenuBarMarkGeometry.point(
            PlainpostMenuBarMarkGeometry.sealCenter,
            in: rect
        )
        let radius = PlainpostMenuBarMarkGeometry.sealRadius * scale
        return Path(
            ellipseIn: CGRect(
                x: center.x - radius,
                y: center.y - radius,
                width: radius * 2,
                height: radius * 2
            )
        )
    }
}

struct PlainpostMenuBarMark: View {
    var body: some View {
        GeometryReader { proxy in
            let side = min(proxy.size.width, proxy.size.height)
            let lineWidth = PlainpostMenuBarMarkGeometry.strokeWidth *
                side / PlainpostMenuBarMarkGeometry.canvasSize

            let style = StrokeStyle(lineWidth: lineWidth, lineCap: .butt, lineJoin: .miter)
            ZStack {
                // The folds run past the square: clipped to it, they end under its outline.
                PlainpostMenuBarMarkFoldsShape()
                    .stroke(ForegroundStyle(), style: style)
                    .clipShape(PlainpostMenuBarMarkFrameShape())
                PlainpostMenuBarMarkFrameShape()
                    .stroke(ForegroundStyle(), style: style)
                PlainpostMenuBarSealShape()
                    .fill(ForegroundStyle())
            }
            .frame(width: side, height: side)
            .position(x: proxy.size.width / 2, y: proxy.size.height / 2)
        }
        .aspectRatio(1, contentMode: .fit)
    }
}

@MainActor
enum PlainpostMenuBarMarkImage {
    static let template: NSImage = {
        let size = CGSize(width: 18, height: 18)
        let renderer = ImageRenderer(
            content: PlainpostMenuBarMark()
                .frame(width: size.width, height: size.height)
                .foregroundStyle(.black)
        )
        renderer.proposedSize = ProposedViewSize(size)
        renderer.scale = 2

        guard let image = renderer.nsImage else {
            preconditionFailure("Unable to render the Plainpost menu bar mark")
        }
        image.size = size
        image.isTemplate = true
        return image
    }()

    /// The mark with a small lock beside it: the vault is locked and nothing syncs.
    static let lockedTemplate: NSImage = {
        let markSide: CGFloat = 18
        let size = CGSize(width: 27, height: markSide)
        let renderer = ImageRenderer(
            content: HStack(alignment: .bottom, spacing: 1) {
                PlainpostMenuBarMark()
                    .frame(width: markSide, height: markSide)
                Image(systemName: "lock.fill")
                    .font(.system(size: 8, weight: .bold))
                    .padding(.bottom, 2)
            }
            .frame(width: size.width, height: size.height)
            .foregroundStyle(.black)
        )
        renderer.proposedSize = ProposedViewSize(size)
        renderer.scale = 2

        guard let image = renderer.nsImage else {
            preconditionFailure("Unable to render the locked Plainpost menu bar mark")
        }
        image.size = size
        image.isTemplate = true
        return image
    }()
}
