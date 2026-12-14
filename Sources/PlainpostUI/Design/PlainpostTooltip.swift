import SwiftUI
#if os(macOS)
import AppKit
#endif

/// Where a tooltip's arrow meets its control, so a control on an edge keeps its tip inside the
/// window: `center` under the control, `leading` and `trailing` lined up with its edge.
public enum PlainpostTooltipEdge: Equatable, Sendable {
    case center, leading, trailing
}

/// When a tooltip shows: half a second into a hover, then at once on the next control while
/// one was just showing (moving along a bar reads each one without waiting again).
public enum PlainpostTooltipTiming {
    public static let delay: Duration = .milliseconds(500)
    /// How long after one hides the next still shows at once.
    public static let warmWindow: TimeInterval = 0.8

    /// The wait before showing, given when the last tooltip hid (nil: none yet).
    public static func delay(lastHidden: Date?, now: Date = .now) -> Duration {
        guard let lastHidden, now.timeIntervalSince(lastHidden) < warmWindow else { return delay }
        return .zero
    }
}

/// The Mac's tooltip: the control's name and its key in a keycap, on the dark popover surface
/// with a small arrow up to the control, half a second into a hover (the system's `help` waits
/// several seconds). It hangs under the control over whatever is there; nothing moves. A click,
/// a key or leaving the control hides it. On the iPhone, with no pointer, it is VoiceOver's hint.
private struct PlainpostTooltip: ViewModifier {
    let title: String
    let keys: String?
    let edge: PlainpostTooltipEdge
    let isSuppressed: Bool

    #if os(macOS)
    @MainActor private static var lastHidden: Date?
    @State private var isShown = false
    @State private var showTask: Task<Void, Never>?
    @State private var dismissMonitor: Any?
    @State private var controlSize: CGSize = .zero
    #endif

    private var spoken: String { keys.map { "\(title) (\($0))" } ?? title }

    func body(content: Content) -> some View {
        #if os(macOS)
        content
            .accessibilityHint(spoken)
            .onGeometryChange(for: CGSize.self, of: \.size) { controlSize = $0 }
            .onHover { hovering in
                showTask?.cancel()
                if hovering {
                    let wait = PlainpostTooltipTiming.delay(lastHidden: Self.lastHidden)
                    showTask = Task { @MainActor in
                        if wait > .zero { try? await Task.sleep(for: wait) }
                        if !Task.isCancelled { show() }
                    }
                } else {
                    hide()
                }
            }
            .overlay(alignment: overlayAlignment) {
                if isShown, !isSuppressed {
                    PlainpostTooltipBubble(title: title, keys: keys, edge: edge, controlWidth: controlSize.width)
                        .offset(y: controlSize.height + PlainpostTooltipBubble.gap)
                        .transition(.opacity.combined(with: .offset(y: -3)))
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
            }
            .animation(.easeOut(duration: 0.12), value: isShown && !isSuppressed)
            .onDisappear {
                showTask?.cancel()
                hide()
            }
        #else
        content.accessibilityHint(spoken)
        #endif
    }

    #if os(macOS)
    private var overlayAlignment: Alignment {
        switch edge {
        case .center: .top
        case .leading: .topLeading
        case .trailing: .topTrailing
        }
    }

    private func show() {
        guard !isShown else { return }
        isShown = true
        // Pressing the control (or any key) puts the tooltip away, as the system's does.
        dismissMonitor = NSEvent.addLocalMonitorForEvents(
            matching: [.leftMouseDown, .rightMouseDown, .otherMouseDown, .keyDown, .scrollWheel]
        ) { event in
            MainActor.assumeIsolated { hide() }
            return event
        }
    }

    private func hide() {
        if isShown { Self.lastHidden = .now }
        isShown = false
        if let dismissMonitor { NSEvent.removeMonitor(dismissMonitor) }
        dismissMonitor = nil
    }
    #endif
}

/// The bubble: one line of the name in primary, its keycap after it, on the command popover's
/// dark surface in both appearances, with the arrow on its top edge.
struct PlainpostTooltipBubble: View {
    static let gap: CGFloat = 4
    static let arrowSize = CGSize(width: 12, height: 6)
    let title: String
    let keys: String?
    var edge: PlainpostTooltipEdge = .center
    var controlWidth: CGFloat = 0

    var body: some View {
        let shape = PlainpostTooltipShape(arrowX: arrowX, arrow: Self.arrowSize, cornerRadius: 7)
        HStack(spacing: 6) {
            Text(title)
                .font(PlainpostTokens.Typography.caption.weight(.medium))
                .foregroundStyle(PlainpostTokens.CommandPopover.primaryText)
                .lineLimit(1)
            if let keys {
                Keycap(keys, on: .popover)
            }
        }
        .padding(.leading, 9)
        .padding(.trailing, keys == nil ? 9 : 5)
        .padding(.vertical, 5)
        .padding(.top, Self.arrowSize.height)
        .background {
            shape.fill(PlainpostTokens.CommandPopover.surface)
            shape.stroke(PlainpostTokens.CommandPopover.stroke, lineWidth: 1)
        }
        .compositingGroup()
        .shadow(color: .black.opacity(0.22), radius: 8, y: 3)
        .fixedSize()
        .environment(\.colorScheme, .dark)
    }

    /// The arrow's tip from the bubble's leading edge, or from its trailing edge (negative),
    /// so it lands on the control's centre; nil centres it.
    private var arrowX: PlainpostTooltipShape.ArrowX {
        let fromEdge = max(controlWidth / 2, Self.arrowSize.width / 2 + 7)
        switch edge {
        case .center: return .center
        case .leading: return .fromLeading(fromEdge)
        case .trailing: return .fromTrailing(fromEdge)
        }
    }
}

/// A rounded rectangle under a small arrow on its top edge, as one outline.
struct PlainpostTooltipShape: Shape {
    enum ArrowX: Equatable {
        case center, fromLeading(CGFloat), fromTrailing(CGFloat)
    }

    let arrowX: ArrowX
    let arrow: CGSize
    let cornerRadius: CGFloat

    func path(in rect: CGRect) -> Path {
        let body = CGRect(x: rect.minX, y: rect.minY + arrow.height, width: rect.width, height: rect.height - arrow.height)
        let radius = min(cornerRadius, body.height / 2, body.width / 2)
        let tipX: CGFloat = switch arrowX {
        case .center: rect.midX
        case .fromLeading(let x): rect.minX + x
        case .fromTrailing(let x): rect.maxX - x
        }
        let halfBase = arrow.width / 2
        // Keep the arrow's base off the rounded corners.
        let tip = min(max(tipX, body.minX + radius + halfBase), body.maxX - radius - halfBase)

        var path = Path()
        path.move(to: CGPoint(x: body.minX + radius, y: body.minY))
        path.addLine(to: CGPoint(x: tip - halfBase, y: body.minY))
        path.addLine(to: CGPoint(x: tip, y: rect.minY))
        path.addLine(to: CGPoint(x: tip + halfBase, y: body.minY))
        path.addLine(to: CGPoint(x: body.maxX - radius, y: body.minY))
        path.addArc(tangent1End: CGPoint(x: body.maxX, y: body.minY),
                    tangent2End: CGPoint(x: body.maxX, y: body.minY + radius), radius: radius)
        path.addLine(to: CGPoint(x: body.maxX, y: body.maxY - radius))
        path.addArc(tangent1End: CGPoint(x: body.maxX, y: body.maxY),
                    tangent2End: CGPoint(x: body.maxX - radius, y: body.maxY), radius: radius)
        path.addLine(to: CGPoint(x: body.minX + radius, y: body.maxY))
        path.addArc(tangent1End: CGPoint(x: body.minX, y: body.maxY),
                    tangent2End: CGPoint(x: body.minX, y: body.maxY - radius), radius: radius)
        path.addLine(to: CGPoint(x: body.minX, y: body.minY + radius))
        path.addArc(tangent1End: CGPoint(x: body.minX, y: body.minY),
                    tangent2End: CGPoint(x: body.minX + radius, y: body.minY), radius: radius)
        path.closeSubpath()
        return path
    }
}

extension View {
    /// The Mac's quick tooltip (`PlainpostTooltip`): `title`, and `keys` in a keycap when the
    /// control has a key. `isSuppressed` keeps it away while something else explains the
    /// control (the keys ⌘ shows).
    func plainpostTooltip(
        _ title: String,
        keys: String? = nil,
        edge: PlainpostTooltipEdge = .center,
        isSuppressed: Bool = false
    ) -> some View {
        modifier(PlainpostTooltip(title: title, keys: keys, edge: edge, isSuppressed: isSuppressed))
    }
}
