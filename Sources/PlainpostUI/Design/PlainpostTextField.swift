import SwiftUI

/// What a field holds, which sets what the platform offers while it's typed: the iPhone's
/// keyboard, capitals and corrections, and the autofill content type; a secure field for the
/// passwords. The Mac keeps a plain field for all but the passwords. `signInEmail` is an address that is also the
/// account's user name (the hosted sign-in sheet's): the email keyboard with the user-name autofill type, the field
/// the system suggests passkeys on (AutoFill-assisted requests, #99).
public enum PlainpostFieldKind: Equatable, Sendable, CaseIterable {
    case text, name, email, signInEmail, url, host, username, password, newPassword, number, oneTimeCode

    /// A password: a secure field that never shows what's typed.
    public var isSecure: Bool { self == .password || self == .newPassword }

    /// An address, a host, a user name or a code: no capitals, no corrections.
    public var isVerbatim: Bool {
        switch self {
        case .text, .name: false
        case .email, .signInEmail, .url, .host, .username, .password, .newPassword, .number, .oneTimeCode: true
        }
    }
}

/// How a field is drawn:
/// - `boxed`: a field on its own (account setup, server settings, a sheet's code or address):
///   the panel fill and a hairline, the accent edge while it has the cursor, red when what it
///   holds is wrong. `Radius.control`.
/// - `plain`: no chrome, for a field inside a row that draws its own (the event form's title,
///   location and notes).
public enum PlainpostTextFieldStyle: Equatable, Sendable, CaseIterable {
    case boxed, plain
}

/// A boxed field's height: `regular` in a form (Mac 28, iPhone 44), `large` for the one field a
/// step is about (setup's address and password: 44 on both).
public enum PlainpostTextFieldSize: Equatable, Sendable, CaseIterable {
    case regular, large
}

/// A field's chrome for its style and state. Pure, so one test covers both apps.
public struct PlainpostTextFieldLook: Equatable {
    public let fill: Color?
    public let stroke: Color?
    public let strokeWidth: CGFloat
    public let radius: CGFloat

    public static func look(
        style: PlainpostTextFieldStyle, isFocused: Bool = false, isInvalid: Bool = false, isEnabled: Bool = true
    ) -> PlainpostTextFieldLook {
        let palette = PlainpostTokens.Palette.self
        let radius = PlainpostTokens.Radius.control
        switch style {
        case .boxed:
            let edge: Color = isInvalid ? palette.statusError : (isFocused && isEnabled ? palette.accent : palette.hairline)
            return .init(
                fill: isEnabled ? palette.cardFill : palette.disabledFill,
                stroke: edge,
                strokeWidth: (isFocused && isEnabled) || isInvalid ? 1.5 : 1,
                radius: radius)
        case .plain:
            return .init(fill: nil, stroke: nil, strokeWidth: 0, radius: radius)
        }
    }
}

/// The field metrics; the platform forks live here, never at a call site.
enum PlainpostTextFieldMetrics {
    static func boxedHeight(_ size: PlainpostTextFieldSize) -> CGFloat {
        switch size {
        case .large: 44
        case .regular: PlainpostTokens.Metrics.hitTarget
        }
    }
    static let boxedHorizontalPadding = PlainpostTokens.Spacing.m
    /// A multi-line boxed field's padding above and below its lines.
    static let boxedVerticalPadding = PlainpostTokens.Spacing.s
    /// The gap between a boxed field's title and its box.
    static let titleSpacing = PlainpostTokens.Spacing.xs
}

extension View {
    /// What the platform offers while a field of this kind is typed (keyboard, capitals,
    /// corrections, autofill). On the Mac only the autofill type and corrections apply.
    @ViewBuilder
    func plainpostFieldKind(_ kind: PlainpostFieldKind) -> some View {
        #if os(iOS)
        self
            .textInputAutocapitalization(kind == .name ? .words : (kind.isVerbatim ? .never : .sentences))
            .autocorrectionDisabled(kind.isVerbatim || kind == .name)
            .keyboardType(plainpostKeyboard(for: kind))
            .textContentType(plainpostContentType(for: kind))
        #else
        self
            .autocorrectionDisabled(kind.isVerbatim || kind == .name)
            .textContentType(plainpostContentType(for: kind))
        #endif
    }

    /// A field's chrome, for a field the caller builds itself (one whose focus is a value of the
    /// form's own `FocusState`): the same look `PlainpostTextField` draws.
    func plainpostTextField(
        _ style: PlainpostTextFieldStyle = .boxed, size: PlainpostTextFieldSize = .regular,
        isFocused: Bool = false, isInvalid: Bool = false, isMultiline: Bool = false
    ) -> some View {
        modifier(PlainpostTextFieldChrome(style: style, size: size, isFocused: isFocused, isInvalid: isInvalid, isMultiline: isMultiline))
    }
}

#if os(iOS)
private func plainpostKeyboard(for kind: PlainpostFieldKind) -> UIKeyboardType {
        switch kind {
        case .email, .signInEmail: .emailAddress
        case .url: .URL
        case .host, .username: .asciiCapable
        case .number: .numberPad
        case .oneTimeCode: .numberPad
        case .text, .name, .password, .newPassword: .default
        }
}
#endif

private func plainpostContentType(for kind: PlainpostFieldKind) -> PlainpostTextContentType? {
        switch kind {
        case .name: .name
        case .email: .emailAddress
        case .url: .URL
        case .username, .signInEmail: .username
        case .password: .password
        case .newPassword: .newPassword
        case .oneTimeCode: .oneTimeCode
        case .text, .host, .number: nil
        }
}

#if os(iOS)
typealias PlainpostTextContentType = UITextContentType
#else
typealias PlainpostTextContentType = NSTextContentType
#endif

private struct PlainpostTextFieldChrome: ViewModifier {
    let style: PlainpostTextFieldStyle
    let size: PlainpostTextFieldSize
    let isFocused: Bool
    let isInvalid: Bool
    let isMultiline: Bool
    @Environment(\.isEnabled) private var isEnabled

    func body(content: Content) -> some View {
        let look = PlainpostTextFieldLook.look(style: style, isFocused: isFocused, isInvalid: isInvalid, isEnabled: isEnabled)
        let shape = RoundedRectangle(cornerRadius: look.radius, style: .continuous)
        switch style {
        case .boxed:
            content
                .textFieldStyle(.plain)
                .font(PlainpostTokens.Typography.body)
                .padding(.horizontal, PlainpostTextFieldMetrics.boxedHorizontalPadding)
                .padding(.vertical, isMultiline ? PlainpostTextFieldMetrics.boxedVerticalPadding : 0)
                .frame(minHeight: PlainpostTextFieldMetrics.boxedHeight(size))
                .background(shape.fill(look.fill ?? .clear))
                .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth).allowsHitTesting(false))
                .animation(.easeOut(duration: 0.12), value: isFocused)
        case .plain:
            content.textFieldStyle(.plain)
        }
    }
}

/// The one labelled text or secure field outside forms (forms use `FormTextField`): account setup, server
/// forms, sync sheets, the event form. `kind` picks the keyboard and the secure field; `style`
/// the chrome (`PlainpostTextFieldLook`). The field's title is its accessibility label in every
/// style; a boxed field shows it above the box with `showsTitle`.
/// Focus is the field's own unless the caller hands it a `FocusState<Bool>` to share.
struct PlainpostTextField: View {
    let title: String
    @Binding var text: String
    var prompt: String?
    var kind: PlainpostFieldKind
    var style: PlainpostTextFieldStyle
    var size: PlainpostTextFieldSize
    var showsTitle: Bool
    var axis: Axis
    var lineLimit: ClosedRange<Int>?
    var isInvalid: Bool
    var focus: FocusState<Bool>.Binding?
    var identifier: String?
    var onSubmit: () -> Void
    /// A control after the field, inside the row (a suggestions menu); set with `trailing(_:)`.
    private var accessory: AnyView?
    @FocusState private var ownFocus: Bool

    init(
        _ title: String, text: Binding<String>, prompt: String? = nil, kind: PlainpostFieldKind = .text,
        style: PlainpostTextFieldStyle = .boxed, size: PlainpostTextFieldSize = .regular, showsTitle: Bool = false,
        axis: Axis = .horizontal, lineLimit: ClosedRange<Int>? = nil, isInvalid: Bool = false,
        focus: FocusState<Bool>.Binding? = nil, identifier: String? = nil, onSubmit: @escaping () -> Void = {}
    ) {
        self.title = title
        _text = text
        self.prompt = prompt
        self.kind = kind
        self.style = style
        self.size = size
        self.showsTitle = showsTitle
        self.axis = axis
        self.lineLimit = lineLimit
        self.isInvalid = isInvalid
        self.focus = focus
        self.identifier = identifier
        self.onSubmit = onSubmit
    }

    private var focusBinding: FocusState<Bool>.Binding { focus ?? $ownFocus }

    var body: some View {
        switch style {
        case .boxed:
            VStack(alignment: .leading, spacing: PlainpostTextFieldMetrics.titleSpacing) {
                if showsTitle {
                    Text(title)
                        .font(PlainpostTokens.Typography.callout.weight(.semibold))
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .accessibilityHidden(true)
                }
                withAccessory
            }
        case .plain:
            withAccessory
        }
    }

    /// The field with `accessory` after it.
    func trailing<Accessory: View>(_ accessory: Accessory) -> PlainpostTextField {
        var copy = self
        copy.accessory = AnyView(accessory)
        return copy
    }

    @ViewBuilder private var withAccessory: some View {
        if let accessory {
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                chromed
                accessory
            }
        } else {
            chromed
        }
    }

    private var chromed: some View {
        field.plainpostTextField(
            style, size: size, isFocused: focusBinding.wrappedValue, isInvalid: isInvalid, isMultiline: axis == .vertical)
    }

    @ViewBuilder private var field: some View {
        Group {
            if kind.isSecure {
                SecureField(title, text: $text, prompt: prompt.map { Text($0) })
            } else if let lineLimit {
                TextField(title, text: $text, prompt: prompt.map { Text($0) }, axis: axis).lineLimit(lineLimit)
            } else {
                TextField(title, text: $text, prompt: prompt.map { Text($0) }, axis: axis)
            }
        }
        .plainpostFieldKind(kind)
        .focused(focusBinding)
        .onSubmit(onSubmit)
        .accessibilityLabel(title)
        .accessibilityIdentifier(identifier ?? "")
    }
}
