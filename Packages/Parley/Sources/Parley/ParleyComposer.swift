import SwiftUI

public enum ParleyReturnKey: Equatable, Sendable {
    case send, newline, ignore

    public static func action(text: String, isResponding: Bool, shift: Bool, platformSendsOnReturn: Bool) -> ParleyReturnKey {
        guard platformSendsOnReturn, !shift else { return .newline }
        guard !isResponding, !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return .ignore }
        return .send
    }

    #if os(macOS)
    static let platformSendsOnReturn = true
    #else
    static let platformSendsOnReturn = false
    #endif
}

public struct ParleyComposer: View {
    @Binding var text: String
    let placeholder: String
    let scope: ParleyScope?
    let scopeMenu: [ParleyScope]
    let isResponding: Bool
    let isEnabled: Bool
    let onSend: (String) -> Void
    let onStop: () -> Void
    let onSelectScope: (ParleyScope?) -> Void
    /// Changes when the host wants the cursor in the field.
    let focusRequest: Int
    @FocusState private var isFieldFocused: Bool
    @Environment(\.parleyComposerVoice) private var voice
    @Environment(\.parleyComposerSurface) private var surface

    public init(text: Binding<String>, placeholder: String, scope: ParleyScope?, scopeMenu: [ParleyScope],
                isResponding: Bool, isEnabled: Bool, onSend: @escaping (String) -> Void,
                onStop: @escaping () -> Void, onSelectScope: @escaping (ParleyScope?) -> Void, focusRequest: Int = 0) {
        self.focusRequest = focusRequest
        _text = text; self.placeholder = placeholder; self.scope = scope; self.scopeMenu = scopeMenu
        self.isResponding = isResponding; self.isEnabled = isEnabled
        self.onSend = onSend; self.onStop = onStop; self.onSelectScope = onSelectScope
    }

    private var canSend: Bool {
        isEnabled && !isResponding && !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    /// The field's height on one line; the capsule's ends are half of it. 40 pt on the Mac,
    /// where a 50 pt field was the tallest control in the window; a touch target on the iPhone.
    #if os(macOS)
    static let minHeight: CGFloat = 40
    #else
    static let minHeight: CGFloat = 50
    #endif

    /// Above and below the text, so one line of `lineHeight` fills the capsule's one-line height.
    static func verticalPadding(lineHeight: CGFloat) -> CGFloat { max(0, (minHeight - lineHeight) / 2) }

    /// One line of the field's text, as measured.
    @State private var lineHeight: CGFloat = 22

    public var body: some View {
        VStack(alignment: .leading, spacing: ParleyStyle.composerSpacing) {
            // The scope sits above the field, as a quiet chip it can be removed from.
            scopeControl
            field
        }
    }

    /// One rounded field, fully round on one line: the text, with the Send button in its
    /// bottom-trailing corner. The button is pinned there rather than laid out beside the text,
    /// so it stays in the middle of one line whatever the text's height.
    private var field: some View {
        let shape = RoundedRectangle(cornerRadius: Self.minHeight / 2, style: .continuous)
        return ZStack {
            if let voice, voice.isActive {
                // Dictating: the host's bar holds the capsule, Stop in Send's place.
                voice.bar
                    .padding(.horizontal, Self.buttonInset)
                    .frame(maxWidth: .infinity, minHeight: Self.minHeight, alignment: .leading)
                    .transition(.blurReplace)
            } else {
                textField
                    .transition(.blurReplace)
            }
        }
        .animation(.spring(duration: 0.38, bounce: 0.12), value: voice?.isActive == true)
        .background {
            // The surface on the shape only, so its shadow never falls on what's inside.
            shape.fill(surface?.fill ?? ParleyStyle.fieldFill)
                .overlay(shape.strokeBorder(surface?.edge ?? ParleyStyle.fieldEdge, lineWidth: surface?.edgeWidth ?? 0.5))
                .shadow(color: surface?.shadow ?? .black.opacity(0.08), radius: surface?.shadowRadius ?? 10,
                        y: surface?.shadowY ?? 2)
        }
        // Disabled reads as disabled: the whole capsule faded, placeholder included (a disabled
        // field kept its placeholder at full strength).
        .opacity(isEnabled ? 1 : 0.5)
        .onChange(of: focusRequest) { if isEnabled { isFieldFocused = true } }
    }

    /// Between the capsule's edge and a button in its corner.
    static let buttonInset = (minHeight - ParleyComposerButton.size) / 2

    /// The text, with Send (and the host's voice button before it) pinned in the bottom-trailing
    /// corner.
    private var textField: some View {
        let inset = Self.buttonInset
        let trailing = inset + ParleyComposerButton.size + 8 + (voice == nil ? 0 : ParleyComposerButton.size + 4)
        return TextField(placeholder, text: $text, axis: .vertical)
                .textFieldStyle(.plain)
                .lineLimit(1...6)
                .focused($isFieldFocused)
                .disabled(!isEnabled)
                .accessibilityIdentifier("parley.composer.field")
                .onKeyPress(.return, phases: .down) { press in
                    switch ParleyReturnKey.action(
                        text: text, isResponding: isResponding,
                        shift: press.modifiers.contains(.shift),
                        platformSendsOnReturn: ParleyReturnKey.platformSendsOnReturn
                    ) {
                    case .send: send(); return .handled
                    case .ignore: return .handled
                    case .newline: return .ignored
                    }
                }
                // A line sits in the middle of the capsule's one-line height, whatever the font's
                // line height on this platform; the Send button lines up with the last line.
                .padding(.vertical, Self.verticalPadding(lineHeight: lineHeight))
                .background(alignment: .topLeading) {
                    Text(" ").lineLimit(1).hidden()
                        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { lineHeight = $0 }
                }
                .padding(.leading, 18)
                .padding(.trailing, trailing)
                .frame(maxWidth: .infinity, minHeight: Self.minHeight, alignment: .leading)
                // The field is one line tall until there is text: a tap anywhere on the capsule puts
                // the cursor in it. It sits under the buttons' overlay, so tapping Send or the mic
                // does only that and doesn't bring up the keyboard. Simultaneous, so the field
                // still gets its own taps.
                .contentShape(Rectangle())
                .simultaneousGesture(TapGesture().onEnded { if isEnabled { isFieldFocused = true } })
        .overlay(alignment: .bottomTrailing) {
            HStack(spacing: 4) {
                if let voice {
                    voice.button
                        .frame(width: ParleyComposerButton.size, height: ParleyComposerButton.size)
                        .disabled(!isEnabled)
                }
                if isResponding {
                    ParleyComposerButton(kind: .stop, isEnabled: true, action: onStop)
                } else {
                    ParleyComposerButton(kind: .send, isEnabled: canSend, action: sendFromButton)
                }
            }
            .padding(inset)
        }
    }

    @ViewBuilder private var scopeControl: some View {
        if scopeMenu.isEmpty, let scope {
            Button { onSelectScope(nil) } label: {
                ParleyScopeChipLabel(title: scope.title, systemImage: scope.systemImage, trailingSystemImage: "xmark")
            }
            .buttonStyle(.plain)
            .accessibilityLabel(Text(scope.title))
            .accessibilityHint(Text("Removes this scope"))
            .accessibilityIdentifier("parley.composer.scope")
        } else if !scopeMenu.isEmpty {
            Menu {
                ForEach(scopeMenu, id: \.id) { option in
                    Button { onSelectScope(option) } label: { Label(option.title, systemImage: option.systemImage) }
                }
            } label: {
                ParleyScopeChipLabel(title: scope?.title ?? scopeMenu[0].title,
                                     systemImage: scope?.systemImage ?? scopeMenu[0].systemImage,
                                     trailingSystemImage: "chevron.down")
            }
            .menuStyle(.button).buttonStyle(.plain)
            .menuIndicator(.hidden)
            .fixedSize()
        }
    }

    /// Send from the button: text the keyboard is still composing (marked text) is committed
    /// first, so it is sent with the rest and can't come back into the emptied field.
    private func sendFromButton() {
        ParleyTextInput.commitMarkedText()
        send()
    }

    private func send() {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard canSend else { return }
        onSend(trimmed)
        Self.clear($text, sent: trimmed)
    }

    /// Empties the field after a send: now, and once more on the next main-actor tick. On
    /// iPhone the keyboard can finish its own edit (autocorrection, marked text) after the tap
    /// is handled and write the sent text back, which left it in the field during the reply.
    @MainActor static func clear(_ text: Binding<String>, sent: String = "") {
        text.wrappedValue = ""
        Task { @MainActor in
            text.wrappedValue = ""
            ParleyTextInput.clearFocusedField(showing: sent)
        }
    }
}

/// The scope above the composer: a small neutral capsule with its icon, its title on one line,
/// and what tapping does (remove, or choose another).
struct ParleyScopeChipLabel: View {
    let title: String
    let systemImage: String
    let trailingSystemImage: String

    var body: some View {
        HStack(spacing: 6) {
            Image(systemName: systemImage).font(.caption.weight(.medium)).accessibilityHidden(true)
            // One line: a long title (a conversation's subject) ends in "…" instead of wrapping.
            Text(title).font(.footnote.weight(.medium)).lineLimit(1).truncationMode(.tail)
            Image(systemName: trailingSystemImage).font(.caption2.weight(.semibold)).accessibilityHidden(true)
        }
        .foregroundStyle(.secondary)
        .padding(.horizontal, 10)
        .frame(height: 28)
        .background(ParleyStyle.quietFill, in: Capsule())
        .contentShape(Capsule())
    }
}

/// Voice input in the composer, drawn by the host: its button sits in the capsule before Send,
/// and while it's active its bar takes the capsule's place of the text and Send (so the bar
/// brings its own Stop). Set with `parleyComposerVoice(_:)`; nil (the default) has no voice input.
public struct ParleyComposerVoice {
    public var isActive: Bool
    public var button: AnyView
    public var bar: AnyView

    public init(isActive: Bool, button: some View, bar: some View) {
        self.isActive = isActive
        self.button = AnyView(button)
        self.bar = AnyView(bar)
    }
}

struct ParleyComposerVoiceKey: EnvironmentKey {
    static var defaultValue: ParleyComposerVoice? { nil }
}

extension EnvironmentValues {
    var parleyComposerVoice: ParleyComposerVoice? {
        get { self[ParleyComposerVoiceKey.self] }
        set { self[ParleyComposerVoiceKey.self] = newValue }
    }
}

extension EnvironmentValues {
    /// The fill of an active Send or Stop circle; nil (the default) uses the tint.
    @Entry var parleyComposerButtonFill: Color?
    /// The composer field's face; nil (the default) uses Parley's own.
    @Entry var parleyComposerSurface: ParleyComposerSurface?
}

/// The composer field's face, from the host's design system: its fill, edge and shadow.
public struct ParleyComposerSurface: Equatable {
    public var fill: Color
    public var edge: Color
    public var edgeWidth: CGFloat
    public var shadow: Color
    public var shadowRadius: CGFloat
    public var shadowY: CGFloat

    public init(fill: Color, edge: Color, edgeWidth: CGFloat, shadow: Color, shadowRadius: CGFloat, shadowY: CGFloat) {
        self.fill = fill; self.edge = edge; self.edgeWidth = edgeWidth
        self.shadow = shadow; self.shadowRadius = shadowRadius; self.shadowY = shadowY
    }
}

public extension View {
    /// Fills an active Send or Stop circle with `fill` (a deeper shade that carries white well)
    /// instead of the tint, which links and other accents keep.
    func parleyComposerButtonFill(_ fill: Color?) -> some View {
        environment(\.parleyComposerButtonFill, fill)
    }

    /// Gives the chat composer voice input: `voice.button` beside Send, `voice.bar` in the
    /// capsule while `voice.isActive`.
    func parleyComposerVoice(_ voice: ParleyComposerVoice?) -> some View {
        environment(\.parleyComposerVoice, voice)
    }

    /// Draws the composer field on the host's face instead of Parley's.
    func parleyComposerSurface(_ surface: ParleyComposerSurface?) -> some View {
        environment(\.parleyComposerSurface, surface)
    }
}
