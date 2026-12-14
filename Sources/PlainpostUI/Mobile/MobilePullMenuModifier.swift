#if os(iOS)
import SwiftUI
import UIKit

/// One screen's pull: what it offers and what running an action does.
struct MobilePullHandler {
    let menu: MobilePullMenu
    /// False while something else owns the drag (Select, the reply card).
    var isEnabled = true
    let perform: @MainActor (MobilePullAction) -> Void
}

/// Pull past the top of the scroll view it's applied to: the menu's icons show in the gap the
/// pull opens, the one the finger has picked lit, and letting go past the arm distance runs it.
/// The pull is read from the scroll view's own offset; a pan beside its own gives the release
/// and the finger's sideways travel.
struct MobilePullMenuModifier: ViewModifier {
    let handler: MobilePullHandler?
    @State private var pull: CGFloat = 0
    @State private var sideways: CGFloat = 0
    @State private var isDragging = false

    private var isActive: Bool { handler?.isEnabled == true }

    private var feedback: PullFeedback {
        PullFeedback(
            isArmed: isDragging && MobilePullMenu.isArmed(pull: pull),
            index: handler?.menu.selectedIndex(sideways: sideways) ?? 0
        )
    }

    func body(content: Content) -> some View {
        if let handler {
            content
                .onScrollGeometryChange(for: CGFloat.self) { geometry in
                    max(0, -(geometry.contentOffset.y + geometry.contentInsets.top))
                } action: { _, new in
                    pull = new
                }
                .gesture(PullPanRecognizer(changed: panChanged))
                .overlay(alignment: .top) {
                    if isActive, isDragging, pull > 2 {
                        MobilePullMenuHeader(menu: handler.menu, pull: pull, selected: handler.menu.selectedIndex(sideways: sideways))
                            .frame(height: pull)
                            .allowsHitTesting(false)
                    }
                }
                // A tap as the pull arms, a tick as the finger moves to another action.
                .sensoryFeedback(trigger: feedback) { old, new in
                    guard new.isArmed else { return nil }
                    if !old.isArmed { return .impact(weight: .medium) }
                    return old.index != new.index ? .selection : nil
                }
        } else {
            content
        }
    }

    private func panChanged(_ state: UIGestureRecognizer.State, _ translationX: CGFloat) {
        switch state {
        case .began:
            isDragging = true
            sideways = translationX
        case .changed:
            sideways = translationX
        case .ended:
            if let handler, isActive, isDragging, MobilePullMenu.isArmed(pull: pull),
               let action = handler.menu.selected(sideways: sideways) {
                handler.perform(action)
            }
            reset()
        default:
            reset()
        }
    }

    private func reset() {
        isDragging = false
        sideways = 0
    }
}

private struct PullFeedback: Equatable {
    let isArmed: Bool
    let index: Int
}

/// A pan that recognizes beside the scroll view's own and never takes its touches.
private struct PullPanRecognizer: UIGestureRecognizerRepresentable {
    let changed: @MainActor (UIGestureRecognizer.State, CGFloat) -> Void

    func makeUIGestureRecognizer(context: Context) -> UIPanGestureRecognizer {
        let pan = UIPanGestureRecognizer()
        pan.cancelsTouchesInView = false
        pan.delaysTouchesBegan = false
        pan.delaysTouchesEnded = false
        pan.delegate = context.coordinator
        return pan
    }

    func handleUIGestureRecognizerAction(_ recognizer: UIPanGestureRecognizer, context: Context) {
        changed(recognizer.state, recognizer.translation(in: recognizer.view).x)
    }

    func makeCoordinator(converter: CoordinateSpaceConverter) -> Coordinator { Coordinator() }

    final class Coordinator: NSObject, UIGestureRecognizerDelegate {
        func gestureRecognizer(
            _ gestureRecognizer: UIGestureRecognizer, shouldRecognizeSimultaneouslyWith other: UIGestureRecognizer
        ) -> Bool { true }
    }
}

/// The icons in the pulled-open gap: they fade in with the pull; once armed, the chosen one sits
/// in a lit circle with its name under it.
struct MobilePullMenuHeader: View {
    let menu: MobilePullMenu
    let pull: CGFloat
    let selected: Int

    var body: some View {
        let progress = MobilePullMenu.progress(pull: pull)
        let armed = MobilePullMenu.isArmed(pull: pull)
        HStack(spacing: 0) {
            ForEach(Array(menu.actions.enumerated()), id: \.element) { index, action in
                item(action, isLit: armed && index == selected)
                    .frame(maxWidth: .infinity)
            }
        }
        .padding(.horizontal, 24)
        .opacity(progress)
        .scaleEffect(0.7 + 0.3 * progress)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .clipped()
        .animation(.snappy(duration: 0.18), value: selected)
        .animation(.snappy(duration: 0.18), value: armed)
        .accessibilityHidden(true)
    }

    private func item(_ action: MobilePullAction, isLit: Bool) -> some View {
        VStack(spacing: 8) {
            Image(systemName: action.systemImage)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                .foregroundStyle(isLit ? AnyShapeStyle(.primary) : AnyShapeStyle(.secondary))
                .frame(width: 52, height: 52)
                .background {
                    if isLit {
                        Circle()
                            .fill(Color(uiColor: .tertiarySystemFill))
                            .shadow(color: .primary.opacity(0.12), radius: 14)
                    }
                }
            Text(action.title)
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .opacity(isLit ? 1 : 0)
        }
    }
}
#endif
