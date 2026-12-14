import PlainpostCore
import SwiftUI
#if os(macOS)
import AppKit
#else
import UIKit
#endif

/// The body editor on both platforms, driven by `ComposeEditorController`. On the Mac it is the
/// `NSTextView` subclass with a placeholder, built on an explicit `NSLayoutManager` so it stays on
/// TextKit 1 and Writing Tools keeps working; on iPhone and iPad it is a `UITextView`. Its
/// accessibility identifier is `compose.body`.
#if os(macOS)
struct ComposeTextView: NSViewRepresentable {
    let composer: ComposerViewModel
    let controller: ComposeEditorController
    let placeholder: String
    var onCancel: () -> Void = {}
    /// Lets the host follow and move focus into the editor (Subject's Return and Tab, and
    /// whether compose has focus for its shortcuts).
    var isFocused: Binding<Bool>? = nil
    /// Room kept under the text for what the host lays over the editor's foot (the line after
    /// the body), so the last line can scroll clear of it.
    var bottomInset: CGFloat = 0
    /// Where the text's last line ends, from the editor's top, as it's typed and scrolled: the
    /// host puts the line after the body there.
    var textBottomChanged: ((CGFloat) -> Void)? = nil
    /// The text's own height, insets included, as it's typed: an inline reply grows to it.
    var contentHeightChanged: ((CGFloat) -> Void)? = nil

    /// The text's distance from the editor's edges.
    static let textInset = NSSize(width: 4, height: 8)

    /// The body's type: 13 pt, the size of compose's fields, with its placeholder at the same size.
    static var bodyFont: NSFont { .systemFont(ofSize: PlainpostTokens.Typography.composeBodySize) }

    /// The placeholder ("Tip: ⌘J for AI", "Write your reply"): 40% primary, quieter than the
    /// system's placeholder grey, which read close to body text in dark.
    /// Converted from the SwiftUI token, as the body's own text colour is, so it follows the
    /// appearance SwiftUI gives the editor.
    static var placeholderColor: NSColor { NSColor(PlainpostTokens.Palette.placeholderText) }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeNSView(context: Context) -> NSScrollView {
        let scrollView = NSScrollView()
        scrollView.hasVerticalScroller = true
        scrollView.borderType = .noBorder
        scrollView.drawsBackground = false
        scrollView.automaticallyAdjustsContentInsets = false

        let textStorage = NSTextStorage()
        let layoutManager = NSLayoutManager()
        let textContainer = NSTextContainer(
            containerSize: NSSize(width: scrollView.contentSize.width, height: .greatestFiniteMagnitude)
        )
        textStorage.addLayoutManager(layoutManager)
        layoutManager.addTextContainer(textContainer)
        textContainer.widthTracksTextView = true
        textContainer.lineFragmentPadding = 0

        let textView = PlaceholderMarkdownTextView(
            frame: NSRect(origin: .zero, size: scrollView.contentSize),
            textContainer: textContainer
        )
        textView.minSize = NSSize(width: 0, height: scrollView.contentSize.height)
        textView.maxSize = NSSize(width: CGFloat.greatestFiniteMagnitude, height: CGFloat.greatestFiniteMagnitude)
        textView.isVerticallyResizable = true
        textView.isHorizontallyResizable = false
        textView.autoresizingMask = [.width]
        textView.isRichText = false
        textView.allowsUndo = true
        textView.font = Self.bodyFont
        textView.textColor = NSColor(PlainpostTokens.Palette.primaryText)
        textView.drawsBackground = false
        textView.textContainerInset = Self.textInset
        textView.placeholder = placeholder
        textView.placeholderColor = Self.placeholderColor
        textView.setAccessibilityPlaceholderValue(placeholder)
        textView.setAccessibilityIdentifier("compose.body")
        Self.hideWritingToolsAffordance(textView)
        scrollView.documentView = textView
        controller.onCancel = onCancel
        controller.attach(textView, composer: composer)
        context.coordinator.track(textView, in: scrollView)
        return scrollView
    }

    static func dismantleNSView(_ scrollView: NSScrollView, coordinator: Coordinator) {
        coordinator.stop()
    }

    /// Follows where the text ends: after each layout pass and each scroll.
    @MainActor
    final class Coordinator: NSObject, @preconcurrency NSLayoutManagerDelegate {
        weak var textView: PlaceholderMarkdownTextView?
        var report: ((CGFloat) -> Void)?
        var reportContentHeight: ((CGFloat) -> Void)?
        private var last: CGFloat?
        private var lastContentHeight: CGFloat?
        private var observer: NSObjectProtocol?

        func track(_ textView: PlaceholderMarkdownTextView, in scrollView: NSScrollView) {
            self.textView = textView
            textView.layoutManager?.delegate = self
            scrollView.contentView.postsBoundsChangedNotifications = true
            observer = NotificationCenter.default.addObserver(
                forName: NSView.boundsDidChangeNotification, object: scrollView.contentView, queue: .main
            ) { [weak self] _ in
                MainActor.assumeIsolated { self?.measure() }
            }
        }

        func stop() {
            if let observer { NotificationCenter.default.removeObserver(observer) }
            observer = nil
        }

        func layoutManager(
            _ layoutManager: NSLayoutManager, didCompleteLayoutFor textContainer: NSTextContainer?, atEnd layoutFinishedFlag: Bool
        ) {
            measure()
        }

        func measure() {
            guard let textView else { return }
            if let reportContentHeight {
                let height = textView.textContentHeight
                if lastContentHeight.map({ abs($0 - height) >= 0.5 }) ?? true {
                    lastContentHeight = height
                    DispatchQueue.main.async { reportContentHeight(height) }
                }
            }
            guard let report else { return }
            let bottom = textView.textBottomInScrollView
            if let last, abs(last - bottom) < 0.5 { return }
            last = bottom
            // Reported after the pass: layout can run while SwiftUI is updating.
            DispatchQueue.main.async { report(bottom) }
        }
    }

    /// The system's floating Writing Tools button sits outside the text view's leading edge, so
    /// it hung over the reply card's border and past a compose window's edge. Compose offers
    /// Writing Tools from its footer instead (`ComposeEditorController.showWritingTools`); the
    /// right-click menu keeps it too. `allowsWritingToolsAffordance` is public on NSTextField
    /// only; NSTextView answers it too, so it is set through KVC when it does.
    static func hideWritingToolsAffordance(_ textView: NSTextView) {
        guard textView.responds(to: NSSelectorFromString("setAllowsWritingToolsAffordance:")) else { return }
        textView.setValue(false, forKey: "allowsWritingToolsAffordance")
    }

    func updateNSView(_ scrollView: NSScrollView, context: Context) {
        guard let textView = scrollView.documentView as? PlaceholderMarkdownTextView else { return }
        controller.onCancel = onCancel
        if controller.textView !== textView || controller.composer !== composer {
            controller.attach(textView, composer: composer)
        }
        if textView.placeholder != placeholder {
            textView.placeholder = placeholder
            textView.setAccessibilityPlaceholderValue(placeholder)
        }
        textView.placeholderColor = Self.placeholderColor
        textView.isEditable = context.environment.isEnabled
        textView.focusChanged = { [isFocused] focused in
            guard let isFocused, isFocused.wrappedValue != focused else { return }
            isFocused.wrappedValue = focused
        }
        textView.format = { [controller] command in controller.apply(command) }
        if scrollView.contentInsets.bottom != bottomInset {
            scrollView.contentInsets = NSEdgeInsets(top: 0, left: 0, bottom: bottomInset, right: 0)
        }
        context.coordinator.report = textBottomChanged
        context.coordinator.reportContentHeight = contentHeightChanged
        controller.sync()
        context.coordinator.measure()
        if let isFocused, isFocused.wrappedValue, let window = textView.window, window.firstResponder !== textView {
            DispatchQueue.main.async { window.makeFirstResponder(textView) }
        }
    }
}

final class PlaceholderMarkdownTextView: NSTextView, ComposeUndoSuspending {
    /// While set, Undo and Redo have nothing to act on (AI ghost text shows).
    var suspendsUndo = false

    override var undoManager: UndoManager? { suspendsUndo ? nil : super.undoManager }

    /// Called as the editor gains and loses keyboard focus.
    var focusChanged: (Bool) -> Void = { _ in }
    /// ⌘B, ⌘I and the list keys (`MarkdownEditorShortcut`), while the editor has the keyboard.
    var format: ((MarkdownEditorCommand) -> Void)?

    override func performKeyEquivalent(with event: NSEvent) -> Bool {
        if event.type == .keyDown, window?.firstResponder === self, let format {
            let flags = event.modifierFlags.intersection(.deviceIndependentFlagsMask)
            if let command = MarkdownEditorShortcut.command(
                key: event.characters(byApplyingModifiers: [.command]), command: flags.contains(.command),
                shift: flags.contains(.shift), option: flags.contains(.option), control: flags.contains(.control)
            ) {
                format(command)
                return true
            }
        }
        return super.performKeyEquivalent(with: event)
    }

    /// The text's height with the editor's insets above and below: what an editor sized to its
    /// text needs.
    var textContentHeight: CGFloat {
        guard let layoutManager, let textContainer else { return 0 }
        let used = layoutManager.usedRect(for: textContainer)
        let bottom = max(used.maxY, layoutManager.extraLineFragmentUsedRect.maxY)
        return textContainerOrigin.y + bottom + textContainerInset.height
    }

    /// Where the text's last line (an empty last line too) ends, from the top of the visible
    /// part of the editor.
    var textBottomInScrollView: CGFloat {
        guard let layoutManager, let textContainer else { return 0 }
        let used = layoutManager.usedRect(for: textContainer)
        let bottom = max(used.maxY, layoutManager.extraLineFragmentUsedRect.maxY)
        let scrolled = enclosingScrollView?.contentView.bounds.minY ?? 0
        return textContainerOrigin.y + bottom - scrolled
    }

    override func becomeFirstResponder() -> Bool {
        let became = super.becomeFirstResponder()
        if became { focusChanged(true) }
        return became
    }

    override func resignFirstResponder() -> Bool {
        let resigned = super.resignFirstResponder()
        if resigned { focusChanged(false) }
        return resigned
    }

    var placeholder = "" {
        didSet {
            setAccessibilityPlaceholderValue(placeholder)
            needsDisplay = true
        }
    }
    var placeholderColor: NSColor = .placeholderTextColor {
        didSet { needsDisplay = true }
    }

    var placeholderDrawingOrigin: NSPoint {
        if let textContainer, let layoutManager {
            layoutManager.ensureLayout(for: textContainer)
        }
        let extraOrigin = layoutManager?.extraLineFragmentUsedRect.origin ?? .zero
        return NSPoint(
            x: textContainerOrigin.x + (textContainer?.lineFragmentPadding ?? 0) + extraOrigin.x,
            y: textContainerOrigin.y + extraOrigin.y
        )
    }

    var isPlaceholderVisible: Bool {
        string.isEmpty && !placeholder.isEmpty
    }

    override func draw(_ dirtyRect: NSRect) {
        super.draw(dirtyRect)
        guard isPlaceholderVisible else { return }
        (placeholder as NSString).draw(
            at: placeholderDrawingOrigin,
            withAttributes: [
                .font: font ?? ComposeTextView.bodyFont,
                .foregroundColor: placeholderColor
            ]
        )
    }

    override func didChangeText() {
        super.didChangeText()
        needsDisplay = true
    }

    override func viewDidChangeEffectiveAppearance() {
        super.viewDidChangeEffectiveAppearance()
        needsDisplay = true
    }
}
#else
/// The iPhone and iPad body editor, with "Write your message" over it while the body is
/// empty. The placeholder is drawn here rather than inside the text view: a label added to a
/// TextKit 2 `UITextView(usingTextLayoutManager:)` never shows (that initializer skips this
/// class's own, and a label added later doesn't stay among its subviews).
struct ComposeTextView: View {
    let composer: ComposerViewModel
    let controller: ComposeEditorController
    let placeholder: String
    var onCancel: () -> Void = {}
    /// Lets the host move focus into the editor (Return from Subject on iPhone).
    var isFocused: Binding<Bool>? = nil
    /// The text's distance from the view's sides (see `ComposeUITextViewRepresentable`).
    var horizontalInset: CGFloat = 0
    /// Grows with its text between these heights, scrolling past the top one (the reply
    /// card); nil fills the space it's given.
    var growth: ClosedRange<CGFloat>? = nil
    /// The text, passed by a growing editor so each change measures it again.
    var measuredText: String? = nil

    var body: some View {
        ComposeUITextViewRepresentable(
            composer: composer, controller: controller, onCancel: onCancel, isFocused: isFocused,
            horizontalInset: horizontalInset, growth: growth, measuredText: measuredText
        )
        .overlay(alignment: .topLeading) {
            // Offset rather than padded: inside the iPhone sheet's scroll view, horizontal
            // padding around the text view is dropped (the reason for `horizontalInset`).
            ComposeBodyPlaceholder(composer: composer, text: placeholder)
                .offset(x: horizontalInset + ComposeUITextView.lineFragmentPadding, y: ComposeUITextView.topInset)
        }
    }
}

/// "Write your message" at 40% primary (`PlainpostTokens.Palette.placeholderText`, as on the Mac) while the body is empty and no AI text shows.
/// On its own, so only it redraws as the body goes from empty to not.
private struct ComposeBodyPlaceholder: View {
    let composer: ComposerViewModel
    let text: String

    var body: some View {
        if composer.bodyMarkdown.isEmpty, composer.body.ghost == nil, !text.isEmpty {
            Text(text)
                .font(PlainpostTokens.Typography.glyph(ComposeUITextView.bodyFontSize) /* matches the UITextView it stands in for */)
                .foregroundStyle(PlainpostTokens.Palette.placeholderText)
                .lineLimit(1)
                .allowsHitTesting(false)
                .accessibilityIdentifier("compose.body.placeholder")
        }
    }
}

struct ComposeUITextViewRepresentable: UIViewRepresentable {
    let composer: ComposerViewModel
    let controller: ComposeEditorController
    var onCancel: () -> Void = {}
    var isFocused: Binding<Bool>? = nil
    /// The text's distance from the view's sides. The iPhone sheet sets its page margin here:
    /// padding outside the text view doesn't hold there, so the view spans the sheet and its
    /// text keeps the margin.
    var horizontalInset: CGFloat = 0
    var growth: ClosedRange<CGFloat>? = nil
    var measuredText: String? = nil

    func makeUIView(context: Context) -> ComposeUITextView {
        let textView = ComposeUITextView(usingTextLayoutManager: true)
        textView.font = .systemFont(ofSize: ComposeUITextView.bodyFontSize)
        textView.textColor = .label
        textView.backgroundColor = .clear
        textView.textContainerInset = UIEdgeInsets(
            top: ComposeUITextView.topInset, left: horizontalInset, bottom: growth == nil ? 16 : 8, right: horizontalInset
        )
        textView.textContainer.lineFragmentPadding = ComposeUITextView.lineFragmentPadding
        textView.alwaysBounceVertical = growth == nil
        textView.keyboardDismissMode = .interactive
        textView.accessibilityIdentifier = "compose.body"
        textView.escape = { [weak controller] in controller?.escape() }
        textView.format = { [weak controller] in controller?.apply($0) }
        controller.onCancel = onCancel
        controller.attach(textView, composer: composer)
        return textView
    }

    /// Exactly the space offered: a text view holding a long line would otherwise ask for more
    /// width than it is given and spill past the page margins. A growing one is as tall as
    /// its text, within `growth`.
    func sizeThatFits(_ proposal: ProposedViewSize, uiView: ComposeUITextView, context: Context) -> CGSize? {
        if let growth, let width = proposal.width {
            let fitting = uiView.sizeThatFits(CGSize(width: width, height: .greatestFiniteMagnitude)).height
            return CGSize(width: width, height: min(max(fitting, growth.lowerBound), growth.upperBound))
        }
        guard let width = proposal.width, let height = proposal.height else { return nil }
        return CGSize(width: width, height: height)
    }

    func updateUIView(_ textView: ComposeUITextView, context: Context) {
        controller.onCancel = onCancel
        if controller.textView !== textView || controller.composer !== composer {
            controller.attach(textView, composer: composer)
        }
        // Not inside the update: turning editing off on the first responder resigns it, and
        // resigning asks SwiftUI's hosting view for the next responder while the graph is still
        // updating. That is a cycle AttributeGraph never leaves (compose hung on Send Separately,
        // which disables the editor while it works). Applied on the next turn, the latest wins.
        let enabled = context.environment.isEnabled
        context.coordinator.editable = enabled
        if textView.isEditable != enabled {
            let coordinator = context.coordinator
            DispatchQueue.main.async { [weak textView] in
                guard let textView, textView.isEditable != coordinator.editable else { return }
                textView.isEditable = coordinator.editable
            }
        }
        controller.focusChanged = { [isFocused] focused in
            guard let isFocused, isFocused.wrappedValue != focused else { return }
            isFocused.wrappedValue = focused
        }
        controller.sync()
        // Focus follows the binding when the binding changes; a stale value seen in passing
        // (an update while a tap is making the editor first responder) is left alone.
        if let isFocused {
            let wanted = isFocused.wrappedValue
            defer { context.coordinator.lastWanted = wanted }
            guard wanted != context.coordinator.lastWanted else { return }
            if wanted, !textView.isFirstResponder {
                DispatchQueue.main.async { textView.becomeFirstResponder() }
            } else if !wanted, textView.isFirstResponder {
                DispatchQueue.main.async { textView.resignFirstResponder() }
            }
        }
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    final class Coordinator {
        /// The focus the binding last asked for.
        var lastWanted: Bool?
        /// Whether the editor should be editable, as the last update saw `isEnabled`.
        var editable = true
    }
}

/// The iPhone and iPad body editor: a `UITextView`, with Escape (a hardware keyboard) for the
/// snippet picker.
final class ComposeUITextView: UITextView, ComposeUndoSuspending {
    /// The body's type: 17pt with comfortable line spacing.
    static let bodyFontSize: CGFloat = 17
    static let bodyLineSpacing: CGFloat = 5
    /// Where the text starts, for the placeholder drawn over it.
    static let topInset: CGFloat = 8
    static let lineFragmentPadding: CGFloat = 4

    /// While set, Undo and Redo (shake, the keyboard's buttons, ⌘Z) have nothing to act on.
    var suspendsUndo = false

    override var undoManager: UndoManager? { suspendsUndo ? nil : super.undoManager }

    var escape: () -> Void = {}
    /// ⌘B, ⌘I and the list keys on a hardware keyboard (`MarkdownEditorShortcut`).
    var format: ((MarkdownEditorCommand) -> Void)?

    override var keyCommands: [UIKeyCommand]? {
        let escape = UIKeyCommand(input: UIKeyCommand.inputEscape, modifierFlags: [], action: #selector(handleEscape))
        escape.wantsPriorityOverSystemBehavior = true
        let formatting: [UIKeyCommand] = format == nil ? [] : [
            ("b", UIKeyModifierFlags.command), ("i", .command),
            ("7", [.command, .shift]), ("8", [.command, .shift]), ("9", [.command, .shift])
        ].map { input, flags in
            let command = UIKeyCommand(input: input, modifierFlags: flags, action: #selector(handleFormat(_:)))
            command.wantsPriorityOverSystemBehavior = true
            return command
        }
        return (super.keyCommands ?? []) + [escape] + formatting
    }

    @objc private func handleEscape() { escape() }

    @objc private func handleFormat(_ sender: UIKeyCommand) {
        let flags = sender.modifierFlags
        guard let command = MarkdownEditorShortcut.command(
            key: sender.input, command: flags.contains(.command), shift: flags.contains(.shift)
        ) else { return }
        format?(command)
    }
}
#endif
