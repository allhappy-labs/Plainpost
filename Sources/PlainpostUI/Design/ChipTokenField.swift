#if os(macOS)
import AppKit
#endif
import SwiftUI

/// One committed entry in a `ChipTokenField`: what the chip says (a name, or the address
/// itself), what it stands for, and whether that can be used.
public struct ChipToken: Identifiable, Equatable, Sendable {
    public let id: String
    /// The chip's face: a short name or the value.
    public let title: String
    /// What the chip stands for (the address), for VoiceOver and the pointer's help.
    public let value: String
    public let isValid: Bool
    /// Picked in a field whose tap selects (compose's recipients): it shows its ✕.
    public let isSelected: Bool

    public init(id: String, title: String, value: String, isValid: Bool = true, isSelected: Bool = false) {
        self.id = id
        self.title = title
        self.value = value
        self.isValid = isValid
        self.isSelected = isSelected
    }
}

/// A token chip's colours: the soft keycap fill, its text primary, red when what it stands for
/// can't be used; the selection fill once picked. Pure, so one test covers both apps.
public struct ChipTokenLook: Equatable {
    public let fill: Color
    public let label: Color
    public let glyph: Color
    public let radius: CGFloat

    public static func look(isValid: Bool, isSelected: Bool = false) -> ChipTokenLook {
        let palette = PlainpostTokens.Palette.self
        return .init(
            fill: isSelected ? palette.selectionFill : palette.keycapFill,
            label: isValid ? palette.primaryText : palette.statusError,
            glyph: palette.secondaryText,
            // Every chip takes the tag's corners (U2's shape decision): no capsule tokens.
            radius: PlainpostTokens.Radius.chip)
    }
}

/// The token metrics; the platform forks live here.
enum ChipTokenMetrics {
    static let spacing = PlainpostTokens.Spacing.xs
    static let lineSpacing = PlainpostTokens.Spacing.xs
    /// The gap between the chips and the suggestions under them.
    static let suggestionsSpacing = PlainpostTokens.Spacing.s
    static let chipLeading = PlainpostTokens.Spacing.s
    static let chipInnerSpacing: CGFloat = {
#if os(macOS)
        3
#else
        PlainpostTokens.Spacing.xs
#endif
    }()
    /// The Mac's ✕ sits inside the chip's padding; the iPhone's is its own 24 × 28 target.
    static let chipTrailing: CGFloat = {
#if os(macOS)
        PlainpostTokens.Spacing.s
#else
        PlainpostTokens.Spacing.xxs
#endif
    }()
    static let chipVerticalPadding: CGFloat = {
#if os(macOS)
        PlainpostTokens.Spacing.xxs
#else
        0
#endif
    }()
    /// A chip's height: the entry's line (`entryMinHeight`) with its padding, so chips, the
    /// typed text and a label beside the field line up.
    static let chipMinHeight: CGFloat = entryMinHeight - 2 * chipVerticalPadding
    static let removeTargetWidth: CGFloat = 24
    static let removeTargetHeight: CGFloat = 28
    /// The entry beside the chips: room to type while it has the keys (or nothing is chosen),
    /// a sliver otherwise, so there is no empty row.
    static let entryMinWidth: CGFloat = {
#if os(macOS)
        100
#else
        120
#endif
    }()
    static let entryIdleWidth: CGFloat = 8
    static let entryMinHeight: CGFloat = {
#if os(macOS)
        20
#else
        32
#endif
    }()
}

/// What a chip's tap does, and where its ✕ is: `edit` (a guest: the tap puts it back in the
/// field; every chip has its ✕) or `select` (a recipient: the tap picks it, and only the picked
/// one shows ✕; ⌫ removes it). Either way the tap reaches `events.edit`.
enum ChipTokenTap: Equatable {
    case edit, select
}

/// What VoiceOver and the UI tests read on a chip; nil keeps the field's own.
struct ChipTokenAccessibility {
    var identifier: (ChipToken) -> String? = { _ in nil }
    var removeIdentifier: (ChipToken) -> String? = { _ in nil }
    var label: ((ChipToken) -> String)? = nil
    var value: ((ChipToken) -> String)? = nil
    var hint: ((ChipToken) -> String)? = nil
}

/// The host's own entry (compose's To, Cc and Bcc share one `FocusState` with Subject and the
/// body): whether it has the keys, and how to give them to it. The host builds the field
/// (`ChipTokenSentinel` + `.chipTokenEntry`) and the token field lays it out after the chips.
struct ChipTokenHostFocus {
    let isFocused: Bool
    /// Puts the keys in the entry (a tap beside the chips).
    let focus: () -> Void
}

/// A host entry's text behind a sentinel, so ⌫ with nothing typed still edits something: the
/// sentinel deleted is ⌫ on an empty field (`deleteBackward`). The host reads `text` live, from
/// its own state, so a chip's committed text leaves the field at once.
@MainActor
enum ChipTokenSentinel {
    static var character: String { "\u{200B}" }

    static func binding(
        text: @escaping () -> String, lastBackspace: Binding<Date?>, events: ChipTokenFieldEvents
    ) -> Binding<String> {
        Binding(get: { character + text() }, set: { typed in
            let current = text()
            let stripped = typed.replacingOccurrences(of: character, with: "")
            // The field handing back what it already shows (as it can on gaining focus) is no
            // edit, and mustn't drop the chip a tap just selected.
            if stripped == current, typed.hasPrefix(character) { return }
            if stripped.isEmpty, !typed.hasPrefix(character), current.isEmpty {
                // The field can report the same empty text again before it shows the sentinel
                // put back: one press removes one chip.
                let now = Date()
                if let last = lastBackspace.wrappedValue, now.timeIntervalSince(last) < 0.25 { return }
                lastBackspace.wrappedValue = now
                events.deleteBackward()
                return
            }
            events.changed(stripped)
            #if os(macOS)
            // A comma or a paste made chips of what was typed: the field must drop it now. The Mac's
            // field editor can miss the binding's change made during its own edit and keep showing
            // the committed text, so it is set straight from what is left.
            let left = character + text()
            if left != typed {
                Task { @MainActor in syncFieldEditor(showing: typed, to: left) }
            }
            #endif
        })
    }

    #if os(macOS)
    /// Focus given to the field selects all it holds: on an empty field just the invisible
    /// sentinel, so a new message's To had the keyboard but showed no caret until a key was
    /// typed. A selection there becomes the caret at the end; a click's caret is left alone.
    static func placeCaretAtEnd(in editor: NSTextView? = NSApp?.keyWindow?.firstResponder as? NSTextView) {
        guard let editor, editor.isFieldEditor,
              !editor.hasMarkedText(), editor.selectedRange().length > 0,
              editor.string.hasPrefix(character) else { return }
        editor.setSelectedRange(NSRange(location: (editor.string as NSString).length, length: 0))
    }

    private static func syncFieldEditor(showing stale: String, to left: String) {
        guard let editor = NSApp?.keyWindow?.firstResponder as? NSTextView, !editor.hasMarkedText() else { return }
        let shown = editor.string
        // Only the field that reported the edit, still showing it (and any key typed since).
        guard shown.hasPrefix(stale), shown != left else { return }
        let fixed = left + String(shown.dropFirst(stale.count))
        editor.string = fixed
        editor.setSelectedRange(NSRange(location: (fixed as NSString).length, length: 0))
        editor.didChangeText()
    }
    #endif
}

extension View {
    /// A host entry's look and keys in a `ChipTokenField`: the plain body-size field, ↩ to
    /// commit, and on the iPhone the keyboard for `kind`.
    func chipTokenEntry(
        kind: PlainpostFieldKind, accessibilityLabel: String, submit: @escaping () -> Void,
        move: @escaping (Int) -> Bool = { _ in false }, accept: @escaping () -> Bool = { false }
    ) -> some View {
        self
            .textFieldStyle(.plain)
            #if os(iOS)
            .plainpostFieldKind(kind)
            .submitLabel(.next)
            #else
            .autocorrectionDisabled()
            #endif
            .font(PlainpostTokens.Typography.body)
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .onSubmit(submit)
            #if os(macOS)
            // ↑ ↓ walk the suggestions and Tab takes one; else the keys do what they always do.
            .onKeyPress(.downArrow) { move(1) ? .handled : .ignored }
            .onKeyPress(.upArrow) { move(-1) ? .handled : .ignored }
            .onKeyPress(.tab) { accept() ? .handled : .ignored }
            #endif
            .accessibilityLabel(accessibilityLabel)
    }
}

/// What a `ChipTokenField` reports. The host owns the entries and what is typed; the field only
/// draws them and passes the keys on.
struct ChipTokenFieldEvents {
    /// What is typed changed (a paste arrives whole).
    var changed: (String) -> Void
    /// ↩: commit what is typed (or the suggestion the keys are on).
    var submit: () -> Void
    /// Tab on a suggestion; false lets Tab move on (Mac).
    var accept: () -> Bool = { false }
    /// ↑ or ↓ in the suggestions; false lets the field have it (Mac).
    var move: (Int) -> Bool = { _ in false }
    /// ⌫ with nothing typed.
    var deleteBackward: () -> Void = {}
    /// A chip tapped: back into the field, to fix it. The field takes the keys after.
    var edit: (ChipToken) -> Void
    var remove: (ChipToken) -> Void
    var focusChanged: (Bool) -> Void = { _ in }
}

/// Entries as chips with a field after them, on both apps: a calendar event's guests now, and
/// built to carry compose's recipients. Each chip edits on a tap and has its ✕; what the host
/// suggests for the typed text shows under the chips (`suggestions`). The Mac's field is
/// AppKit's, which sees ⌫ with nothing typed and the arrow keys for the suggestions.
struct ChipTokenField<Suggestions: View, HostEntry: View>: View {
    let tokens: [ChipToken]
    let text: String
    var placeholder: String
    /// The field's VoiceOver label ("Guests").
    var accessibilityLabel: String
    /// Said after an invalid entry's value.
    var invalidNote: String = "not a valid address"
    var editHint: String = "Edits this address"
    var kind: PlainpostFieldKind = .email
    var identifier: String? = nil
    var tap: ChipTokenTap = .edit
    var chipAccessibility = ChipTokenAccessibility()
    /// A chip's context menu (a long-press on the iPhone).
    var chipMenu: ((ChipToken) -> AnyView)? = nil
    /// The host's focus and entry; nil keeps the field's own.
    var hostFocus: ChipTokenHostFocus? = nil
    @ViewBuilder var hostEntry: () -> HostEntry
    /// Shown in the chips' place while the host's entry doesn't have the keys (compose's "Maria
    /// Chen, Tom Ito & 2 others").
    var summary: AnyView? = nil
    let events: ChipTokenFieldEvents
    @ViewBuilder var suggestions: () -> Suggestions

    #if os(macOS)
    @State private var ownFocus = false
    @State private var handle = ChipTokenFieldHandle()
    #else
    @FocusState private var ownFocus: Bool
    #endif
    private var isFocused: Bool { hostFocus?.isFocused ?? ownFocus }
    private var showsSummary: Bool { summary != nil && !isFocused }

    var body: some View {
        VStack(alignment: .leading, spacing: ChipTokenMetrics.suggestionsSpacing) {
            FlowLayout(spacing: showsSummary ? 0 : ChipTokenMetrics.spacing, lineSpacing: ChipTokenMetrics.lineSpacing) {
                if showsSummary, let summary {
                    summary
                } else {
                    ForEach(tokens) { chip($0) }
                }
                entry
                    .frame(
                        minWidth: isFocused || tokens.isEmpty ? ChipTokenMetrics.entryMinWidth : ChipTokenMetrics.entryIdleWidth,
                        maxWidth: .infinity, minHeight: ChipTokenMetrics.entryMinHeight)
            }
            .overlay(alignment: .leading) {
                // The host's entry holds the sentinel, so its own placeholder never shows.
                if hostFocus != nil, tokens.isEmpty, text.isEmpty, !placeholder.isEmpty {
                    Text(placeholder)
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(PlainpostTokens.Palette.placeholderText)
                        .lineLimit(1)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
            }
            #if os(macOS)
            .modifier(MacTapToFocus(isActive: hostFocus == nil, focus: takeKeys))
            #endif
            suggestions()
        }
        #if os(iOS)
        .onChange(of: ownFocus) { _, focused in if hostFocus == nil { events.focusChanged(focused) } }
        #else
        .modifier(MacFieldIdentity(isActive: hostFocus == nil, identifier: identifier))
        #endif
    }

    private func takeKeys() {
        if let hostFocus {
            hostFocus.focus()
            return
        }
        #if os(macOS)
        handle.focus()
        #else
        ownFocus = true
        #endif
    }

    @ViewBuilder private var entry: some View {
        if hostFocus != nil {
            hostEntry()
        } else {
            ownEntry
        }
    }

    @ViewBuilder private var ownEntry: some View {
        #if os(macOS)
        ChipTokenTextField(
            text: text,
            placeholder: tokens.isEmpty ? placeholder : "",
            accessibilityLabel: accessibilityLabel,
            handle: handle,
            events: events,
            focusChanged: { focused in
                ownFocus = focused
                events.focusChanged(focused)
            }
        )
        #else
        TextField(tokens.isEmpty ? placeholder : "", text: Binding(get: { text }, set: { events.changed($0) }))
            .plainpostFieldKind(kind)
            .submitLabel(.next)
            .focused($ownFocus)
            .onSubmit {
                events.submit()
                ownFocus = true
            }
            .accessibilityLabel(accessibilityLabel)
            .accessibilityIdentifier(identifier ?? "")
        #endif
    }

    private func chip(_ token: ChipToken) -> some View {
        let look = ChipTokenLook.look(isValid: token.isValid, isSelected: token.isSelected)
        let showsRemove = tap == .edit || token.isSelected
        return HStack(spacing: ChipTokenMetrics.chipInnerSpacing) {
            Button {
                events.edit(token)
                if tap == .edit { takeKeys() }
            } label: {
                Text(token.title)
                    .lineLimit(1)
                    .foregroundStyle(look.label)
                    .frame(minHeight: ChipTokenMetrics.chipMinHeight)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .modifier(ChipTitleAccessibility(token: token, accessibility: chipAccessibility, editHint: editHint))
            .modifier(ChipMenu(token: token, menu: chipMenu))
            if showsRemove {
                Button { events.remove(token) } label: {
                    Image(systemName: "xmark")
                        .font(PlainpostTokens.Typography.badge)
                        .foregroundStyle(look.glyph)
                        #if os(iOS)
                        .frame(minWidth: ChipTokenMetrics.removeTargetWidth, minHeight: ChipTokenMetrics.removeTargetHeight)
                        #endif
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Remove \(token.value)")
                .accessibilityIdentifier(chipAccessibility.removeIdentifier(token) ?? "")
            }
        }
        .font(PlainpostTokens.Typography.callout)
        .padding(.leading, ChipTokenMetrics.chipLeading)
        .padding(.trailing, showsRemove ? ChipTokenMetrics.chipTrailing : ChipTokenMetrics.chipLeading)
        .padding(.vertical, ChipTokenMetrics.chipVerticalPadding)
        .background(look.fill, in: RoundedRectangle(cornerRadius: look.radius, style: .continuous))
        .help(token.value)
        .accessibilityElement(children: .contain)
        .accessibilityValue(chipAccessibility.label == nil ? (token.isValid ? token.value : "\(token.value), \(invalidNote)") : "")
    }
}

#if os(macOS)
/// A click beside the chips puts the keys in the field's own (AppKit) entry. Not around a host's
/// SwiftUI entry: a tap gesture over it left its field editor showing text its binding had
/// already dropped (what a comma made a chip).
private struct MacTapToFocus: ViewModifier {
    let isActive: Bool
    let focus: () -> Void

    func body(content: Content) -> some View {
        if isActive {
            content.contentShape(Rectangle()).onTapGesture(perform: focus)
        } else {
            content
        }
    }
}

/// AppKit's field doesn't carry a SwiftUI identifier: the field as a whole does, its chips and
/// suggestions inside it. A host's SwiftUI entry carries its own.
private struct MacFieldIdentity: ViewModifier {
    let isActive: Bool
    let identifier: String?

    func body(content: Content) -> some View {
        if isActive {
            content.accessibilityElement(children: .contain).accessibilityIdentifier(identifier ?? "")
        } else {
            content
        }
    }
}
#endif

/// A chip's context menu, only where the host gives one.
private struct ChipMenu: ViewModifier {
    let token: ChipToken
    let menu: ((ChipToken) -> AnyView)?

    func body(content: Content) -> some View {
        if let menu {
            content.contextMenu { menu(token) }
        } else {
            content
        }
    }
}

/// A chip's title as VoiceOver and the UI tests read it: the host's words when it gives them.
private struct ChipTitleAccessibility: ViewModifier {
    let token: ChipToken
    let accessibility: ChipTokenAccessibility
    let editHint: String

    func body(content: Content) -> some View {
        content
            .accessibilityLabel(accessibility.label.map { $0(token) } ?? token.title)
            .accessibilityValue(accessibility.value.map { $0(token) } ?? "")
            .accessibilityHint(accessibility.hint.map { $0(token) } ?? editHint)
            .accessibilityAddTraits(token.isSelected ? .isSelected : [])
            .accessibilityIdentifier(accessibility.identifier(token) ?? "")
    }
}

extension ChipTokenField where HostEntry == EmptyView {
    /// A field with its own entry (a calendar event's guests).
    init(
        tokens: [ChipToken], text: String, placeholder: String, accessibilityLabel: String,
        identifier: String? = nil, events: ChipTokenFieldEvents,
        @ViewBuilder suggestions: @escaping () -> Suggestions
    ) {
        self.init(
            tokens: tokens, text: text, placeholder: placeholder, accessibilityLabel: accessibilityLabel,
            identifier: identifier, hostEntry: { EmptyView() }, events: events, suggestions: suggestions)
    }
}

extension ChipTokenField where Suggestions == EmptyView, HostEntry == EmptyView {
    init(
        tokens: [ChipToken], text: String, placeholder: String, accessibilityLabel: String,
        identifier: String? = nil, events: ChipTokenFieldEvents
    ) {
        self.init(
            tokens: tokens, text: text, placeholder: placeholder, accessibilityLabel: accessibilityLabel,
            identifier: identifier, events: events, suggestions: { EmptyView() })
    }
}

#if os(macOS)
/// Lets a tap on the chips' row put the keys in the field.
final class ChipTokenFieldHandle {
    weak var field: NSTextField?
    func focus() { field?.window?.makeFirstResponder(field) }
}

/// The Mac's entry: AppKit's field, which clears the moment a chip is made and sees ⌫ with
/// nothing typed, ↩, Tab and the arrows before the text does.
private struct ChipTokenTextField: NSViewRepresentable {
    let text: String
    let placeholder: String
    let accessibilityLabel: String
    let handle: ChipTokenFieldHandle
    let events: ChipTokenFieldEvents
    let focusChanged: (Bool) -> Void

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeNSView(context: Context) -> NSTextField {
        let field = NSTextField()
        field.isBordered = false
        field.drawsBackground = false
        field.focusRingType = .none
        field.font = .preferredFont(forTextStyle: .body)
        field.delegate = context.coordinator
        field.cell?.isScrollable = true
        field.cell?.wraps = false
        field.setAccessibilityLabel(accessibilityLabel)
        handle.field = field
        field.setContentHuggingPriority(.defaultLow, for: .horizontal)
        field.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        return field
    }

    func updateNSView(_ field: NSTextField, context: Context) {
        context.coordinator.parent = self
        field.placeholderString = placeholder
        if field.stringValue != text { field.stringValue = text }
    }

    final class Coordinator: NSObject, NSTextFieldDelegate {
        var parent: ChipTokenTextField?

        func controlTextDidChange(_ notification: Notification) {
            guard let field = notification.object as? NSTextField else { return }
            parent?.events.changed(field.stringValue)
        }
        func controlTextDidBeginEditing(_ notification: Notification) { parent?.focusChanged(true) }
        func controlTextDidEndEditing(_ notification: Notification) { parent?.focusChanged(false) }

        func control(_ control: NSControl, textView: NSTextView, doCommandBy selector: Selector) -> Bool {
            switch selector {
            case #selector(NSResponder.insertNewline(_:)):
                parent?.events.submit()
                return true
            case #selector(NSResponder.insertTab(_:)):
                return parent?.events.accept() ?? false
            case #selector(NSResponder.moveDown(_:)):
                return parent?.events.move(1) ?? false
            case #selector(NSResponder.moveUp(_:)):
                return parent?.events.move(-1) ?? false
            case #selector(NSResponder.deleteBackward(_:)) where textView.string.isEmpty:
                parent?.events.deleteBackward()
                return true
            default:
                return false
            }
        }
    }
}
#endif
