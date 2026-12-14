import SwiftUI

/// The composer's Send and Stop button: a fixed circle drawn here rather than by a system
/// button style, so its icon stays visible in light and dark mode. Send fills with the accent
/// (the host's `parleyComposerButtonFill`, else the environment's tint) and a white arrow; while
/// there is nothing to send it is a neutral grey circle with a tertiary arrow
/// (`ParleyStyle.restFill`, `restIcon`). Stop fills with the accent and a square in the
/// background's colour.
struct ParleyComposerButton: View {
    enum Kind { case send, stop }
    let kind: Kind
    let isEnabled: Bool
    let action: () -> Void
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.parleyComposerButtonFill) private var fill

    #if os(macOS)
    static let size: CGFloat = 28
    #else
    static let size: CGFloat = 34
    #endif

    init(kind: Kind, isEnabled: Bool, action: @escaping () -> Void) {
        self.kind = kind; self.isEnabled = isEnabled; self.action = action
    }

    private var isActive: Bool { kind == .stop || isEnabled }

    private var iconStyle: AnyShapeStyle {
        switch kind {
        case .send: AnyShapeStyle(isActive ? Color.white : ParleyStyle.restIcon)
        case .stop: AnyShapeStyle(colorScheme == .dark ? Color.black.opacity(0.88) : Color.white)
        }
    }

    var body: some View {
        Button(action: action) {
            ZStack {
                Group {
                    if !isActive {
                        Circle().fill(ParleyStyle.restFill)
                    } else if let fill {
                        Circle().fill(fill)
                    } else {
                        Circle().fill(.tint)
                    }
                }
                Group {
                    if kind == .send {
                        Image(systemName: "arrow.up").font(.system(size: 16, weight: .semibold))
                    } else {
                        RoundedRectangle(cornerRadius: 2.5, style: .continuous).frame(width: 12, height: 12)
                    }
                }
                .foregroundStyle(iconStyle)
            }
            .frame(width: Self.size, height: Self.size)
            .contentShape(Circle())
        }
        // Not `.plain`: it fades a disabled button on its own, over the grey rest look.
        .buttonStyle(UnfadedButtonStyle())
        .disabled(!isActive)
        .accessibilityLabel(Text(kind == .send ? "Send" : "Stop"))
    }
}

/// The circle as drawn, pressed a touch darker, never faded while disabled.
private struct UnfadedButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label.opacity(configuration.isPressed ? 0.85 : 1)
    }
}
