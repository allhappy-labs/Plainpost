import SwiftUI

/// A filled primary (Send in the reply, the compose window and the iPhone sheet; Ask's send
/// circle) in its two states. Once it can act it is the full, saturated `accentFill` with its
/// white label (bright blue in dark, not navy); while it can't it is neutral: a grey fill (black
/// 6% light, white 10% dark) with a tertiary label. Decided by all three r6 reviewers on
/// measured contrast: the 40% accent with white text read ~1.9:1 (broken) in light and as an
/// enabled navy in dark. The quiet text actions beside it (Send later, Remind me) stay readable
/// secondary text, never this disabled grey.
public struct PrimaryActionLook: Equatable, Sendable {
    /// Whether the primary can act: the accent fill, else the neutral one.
    public let canAct: Bool
    /// The lit look's soft accent shadow (the iPhone's circle); none while it can't act.
    public let castsShadow: Bool

    public static let enabled = PrimaryActionLook(canAct: true, castsShadow: true)
    public static let disabled = PrimaryActionLook(canAct: false, castsShadow: false)

    public static func look(canAct: Bool) -> PrimaryActionLook { canAct ? .enabled : .disabled }

    public var fill: Color { canAct ? PlainpostTokens.Palette.accentFill : PlainpostTokens.Palette.disabledFill }
    public var label: Color { canAct ? PlainpostTokens.Palette.onAccent : PlainpostTokens.Palette.disabledLabel }
}
