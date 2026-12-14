import SwiftUI

/// The app icon, drawn: the envelope of `Support/AppIcon.icon` (flap, pockets, seal and the dark
/// interior over the blue gradient), from the same 1024-unit paths, on the system's rounded
/// square. Welcome's brand mark, so the first screen shows the icon people tapped.
struct PlainpostAppIconMark: View {
    var size: CGFloat = 96

    var body: some View {
        // geometry: the system's app-icon corner, about 22.4% of the side
        let shape = RoundedRectangle(cornerRadius: size * 0.224, style: .continuous)
        ZStack {
            LinearGradient(colors: [Self.p3(0.12, 0.36, 0.92), Self.p3(0.02, 0.14, 0.46)], startPoint: .top, endPoint: .bottom)
            Canvas { context, canvas in
                let scale = canvas.width / 1024
                context.scaleBy(x: scale, y: scale)
                // Interior: the dark wedge.
                context.fill(
                    Self.path([(90, 572), (1064, 140), (1064, 430), (512, 842)]),
                    with: .radialGradient(
                        Gradient(stops: [
                            .init(color: Self.hex(0x03184A), location: 0), .init(color: Self.hex(0x062C78), location: 0.6),
                            .init(color: Self.hex(0x0B4FB8), location: 1),
                        ]),
                        center: CGPoint(x: 560, y: 520), startRadius: 0, endRadius: 520))
                // Seal.
                context.fill(
                    Path(ellipseIn: CGRect(x: 448, y: 473, width: 104, height: 104)),
                    with: .radialGradient(
                        Gradient(stops: [
                            .init(color: Self.hex(0xB8FBFF), location: 0), .init(color: Self.hex(0x3FDDF0), location: 0.55),
                            .init(color: Self.hex(0x14A9D8), location: 1),
                        ]),
                        center: CGPoint(x: 486, y: 508), startRadius: 0, endRadius: 64))
                // Left pocket.
                context.fill(
                    Self.path([(-40, 530), (110, 572), (522, 838), (262, 1064), (-40, 1064)]),
                    with: .linearGradient(
                        Gradient(colors: [Self.hex(0x1650E0), Self.hex(0x2FA4FF)]),
                        startPoint: CGPoint(x: 0, y: 640), endPoint: CGPoint(x: 420, y: 1000)))
                // Right pocket and the bottom.
                context.fill(
                    Self.path([(502, 842), (1064, 420), (1064, 1064), (836, 1064)]),
                    with: .linearGradient(
                        Gradient(colors: [Self.hex(0xCFE3FF), Self.hex(0x7FA8F5)]),
                        startPoint: CGPoint(x: 1024, y: 460), endPoint: CGPoint(x: 560, y: 1000)))
                context.fill(
                    Self.path([(512, 836), (846, 1064), (244, 1064)]),
                    with: .linearGradient(
                        Gradient(colors: [Self.hex(0xA9C8FF), Self.hex(0x78A2F2)]),
                        startPoint: CGPoint(x: 512, y: 850), endPoint: CGPoint(x: 512, y: 1024)))
                // Flap.
                var flap = Path()
                flap.move(to: CGPoint(x: -40, y: -40))
                flap.addLine(to: CGPoint(x: 1064, y: -40))
                flap.addLine(to: CGPoint(x: 1064, y: 132))
                flap.addLine(to: CGPoint(x: 190, y: 520))
                flap.addCurve(to: CGPoint(x: -40, y: 660), control1: CGPoint(x: 110, y: 556), control2: CGPoint(x: 50, y: 586))
                flap.closeSubpath()
                context.fill(
                    flap,
                    with: .linearGradient(
                        Gradient(stops: [
                            .init(color: Self.hex(0x2A5FE6), location: 0), .init(color: Self.hex(0x7FA9F8), location: 0.5),
                            .init(color: Self.hex(0xE2F0FF), location: 1),
                        ]),
                        startPoint: CGPoint(x: 0, y: 560), endPoint: CGPoint(x: 1024, y: 40)))
            }
        }
        .frame(width: size, height: size)
        .clipShape(shape)
        .overlay(shape.strokeBorder(.white.opacity(0.14), lineWidth: 1))
        // geometry: the icon's lift off the page
        .shadow(color: Self.hex(0x0A2A6E).opacity(0.28), radius: size * 0.12, y: size * 0.06)
        .accessibilityHidden(true)
    }

    private static func path(_ points: [(CGFloat, CGFloat)]) -> Path {
        var path = Path()
        path.addLines(points.map { CGPoint(x: $0.0, y: $0.1) })
        path.closeSubpath()
        return path
    }

    private static func hex(_ value: UInt32) -> Color {
        Color(
            red: Double((value >> 16) & 0xFF) / 255, green: Double((value >> 8) & 0xFF) / 255,
            blue: Double(value & 0xFF) / 255)
    }

    private static func p3(_ red: Double, _ green: Double, _ blue: Double) -> Color {
        Color(.displayP3, red: red, green: green, blue: blue)
    }
}
