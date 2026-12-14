#if os(macOS)
import AppKit
import PlainpostCore
import SwiftUI

/// The Remind Me popover over the window, for the conversations the model asks about, beside
/// the control that asked.
struct RemindMePopoverHost: View {
    let anchors: [RemindMeAnchor]
    let registry: RemindMeAnchors
    let close: () -> Void
    @StateObject private var picker: RemindMePickerModel
    @State private var anchorFrame: CGRect?
    @State private var popoverSize: CGSize?

    init(picker: @autoclosure @escaping () -> RemindMePickerModel, anchors: [RemindMeAnchor], registry: RemindMeAnchors, close: @escaping () -> Void) {
        self.anchors = anchors
        self.registry = registry
        self.close = close
        _picker = StateObject(wrappedValue: picker())
    }

    var body: some View {
        ZStack(alignment: .topLeading) {
            // A click anywhere else closes it; no scrim, the mail stays readable.
            Color.black.opacity(0.001)
                .ignoresSafeArea()
                .onTapGesture(perform: close)
            GeometryReader { container in
                let size = popoverSize ?? .zero
                let origin = RemindMePopoverPlacement.origin(anchor: anchorFrame, popover: size, container: container.size)
                RemindMePopover(model: picker, close: close)
                    .fixedSize()
                    .onGeometryChange(for: CGSize.self, of: \.size) { popoverSize = $0 }
                    .offset(x: origin.x, y: origin.y)
                    // Measured first, so it never shows at the corner.
                    .opacity(popoverSize == nil ? 0 : 1)
            }
            .background(RemindMeAnchorReader(anchors: anchors, registry: registry) { anchorFrame = $0 })
        }
    }
}

/// Field on top, then the rows, then the mode group. ↑/↓ move, ↩ picks, ⌘1–⌘6 pick the presets,
/// Tab toggles the mode, Esc closes; every other key is the field's.
struct RemindMePopover: View {
    @ObservedObject var model: RemindMePickerModel
    let close: () -> Void
    var keyWindow: () -> NSWindow? = { NSApp.keyWindow }
    /// More under the rows, where one surface has more to say (compose's Alert me).
    var footer: AnyView? = nil
    @FocusState private var fieldFocused: Bool
    /// Where the pointer rested when the popover opened.
    @State private var openedAt = NSEvent.mouseLocation
    /// The field's and a row's heights: the command popover's (the Move palette's too).
    static let fieldHeight: CGFloat = 42
    static let rowHeight: CGFloat = 32

    var body: some View {
        PlainpostCommandPopover {
            Group {
                if model.isPickingDate {
                    datePicker
                } else {
                    VStack(spacing: 0) {
                        list
                        footer
                    }
                }
            }
            .background(RemindMeKeyCatcher(keyWindow: keyWindow, handle: handle))
        }
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityIdentifier("remindMe.popover")
        .onChange(of: model.text) { MailAnnouncement.post(model.announcement) }
        .onChange(of: model.highlighted) { MailAnnouncement.post(model.announcement) }
    }

    // MARK: List

    private var list: some View {
        VStack(spacing: 0) {
            if let header = model.header {
                Text(header)
                    .font(PlainpostTokens.Typography.footnote.weight(.medium))
                    .foregroundStyle(PlainpostTokens.CommandPopover.secondaryText)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.horizontal, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
                    .padding(.top, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
                    .accessibilityIdentifier("remindMe.header")
            }
            field
            divider
            VStack(spacing: 0) {
                let highlighted = model.highlightedRow?.id
                ForEach(model.rows) { row in
                    rowView(row, isHighlighted: row.id == highlighted)
                }
            }
            .padding(PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            if model.showsModeGroup {
                divider
                modeGroup
            }
        }
    }

    private var field: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            Image(systemName: "clock")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .medium))
                .foregroundStyle(PlainpostTokens.CommandPopover.secondaryText)
                .accessibilityHidden(true)
            TextField(RemindMePickerModel.fieldPrompt, text: $model.text)
                .textFieldStyle(.plain)
                .font(PlainpostTokens.Typography.body)
                .foregroundStyle(PlainpostTokens.CommandPopover.primaryText)
                .focused($fieldFocused)
                .accessibilityIdentifier("remindMe.field")
        }
        .padding(.horizontal, PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .frame(height: Self.fieldHeight)
        .onAppear { fieldFocused = true }
        // Back from the date picker the list has the keyboard, though the state may still say the
        // field does: ask again once it has settled, from a false the change below answers.
        .task {
            try? await Task.sleep(for: .milliseconds(80))
            guard !Task.isCancelled else { return }
            fieldFocused = false
            await Task.yield()
            fieldFocused = true
        }
        // The list under the popover takes the keyboard back as it settles after a J or an H;
        // while the field shows, typing is always its.
        .onChange(of: fieldFocused) { _, focused in
            // Not as its window closes: focusing then throws in the next layout.
            if !focused, !model.isPickingDate, keyWindow()?.isVisible == true { fieldFocused = true }
        }
    }

    private var divider: some View {
        Rectangle().fill(PlainpostTokens.CommandPopover.divider).frame(height: 1)
    }

    private func rowView(_ row: RemindMePickerModel.Row, isHighlighted: Bool) -> some View {
        Button { pick(row) } label: {
            RemindMeRowLabel(model: model, row: row, tone: .popover)
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                .frame(height: Self.rowHeight)
                .contentShape(Rectangle())
            .background(isHighlighted ? PlainpostTokens.CommandPopover.highlight : .clear, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous))
        }
        .buttonStyle(.plain)
        .onHover { if $0 { model.hover(over: row, pointerMoved: NSEvent.mouseLocation != openedAt) } }
        .accessibilityIdentifier(row == .removeReminder ? "remindMe.remove" : "remindMe.row.\(row.id)")
        .accessibilityAddTraits(isHighlighted ? .isSelected : [])
    }

    private var modeGroup: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            HStack(spacing: PlainpostTokens.Spacing.xxs) {
                ForEach(RemindMePickerModel.modeOptions, id: \.self) { mode in
                    modeSegment(RemindMePickerModel.modeTitle(mode), mode, identifier: "remindMe.mode.\(mode == .ifNoReply ? "ifNoReply" : "regardless")")
                }
            }
            .padding(PlainpostTokens.Spacing.xxs)
            .background(PlainpostTokens.CommandPopover.keycapFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous))
            .accessibilityElement(children: .contain)
            .accessibilityLabel(RemindMePickerModel.modeGroupLabel)
            Keycap("Tab", on: .popover)
        }
        .padding(PlainpostTokens.Spacing.s)
    }

    private func modeSegment(_ title: String, _ mode: ReminderMode, identifier: String) -> some View {
        Button { model.mode = mode } label: {
            Text(title)
                .font(PlainpostTokens.Typography.footnote.weight(.medium))
                .foregroundStyle(model.mode == mode ? PlainpostTokens.CommandPopover.primaryText : PlainpostTokens.CommandPopover.secondaryText)
                .frame(maxWidth: .infinity)
                .frame(height: PlainpostTokens.Spacing.xxl)
                .contentShape(Rectangle())
                .background(model.mode == mode ? PlainpostTokens.CommandPopover.highlight : .clear, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous))
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier(identifier)
        .accessibilityAddTraits(model.mode == mode ? .isSelected : [])
    }

    // MARK: Date & time

    private var datePicker: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                Button { model.isPickingDate = false } label: {
                    Image(systemName: "chevron.left").font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Back")
                Text(RemindMePickerModel.pickDateTitle).font(PlainpostTokens.Typography.headline)
            }
            .foregroundStyle(PlainpostTokens.CommandPopover.primaryText)
            DatePicker("Date", selection: $model.customDate, in: model.earliestCustomDate..., displayedComponents: .date)
                .datePickerStyle(.graphical)
                .labelsHidden()
                .frame(maxWidth: .infinity)
            HStack {
                Text("Time").font(PlainpostTokens.Typography.body).foregroundStyle(PlainpostTokens.CommandPopover.secondaryText)
                Spacer()
                DatePicker("Time", selection: $model.customDate, displayedComponents: .hourAndMinute)
                    .datePickerStyle(.stepperField)
                    .labelsHidden()
            }
            if let error = model.errorMessage {
                // The always-dark command popover keeps its own readable red, not the status colour.
                Text(error).font(PlainpostTokens.Typography.footnote).foregroundStyle(PlainpostTokens.CommandPopover.destructiveText)
            }
            Button(action: setCustom) {
                Text(RemindMePickerModel.setReminderTitle).frame(maxWidth: .infinity)
            }
            .buttonStyle(.plainpost(.primary, size: .large))
            .accessibilityIdentifier("remindMe.setReminder")
        }
        .padding(PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
    }

    // MARK: Actions

    private var keys: RemindMePopoverKeys { RemindMePopoverKeys(model: model, close: close) }

    private func handle(_ event: MailKeyEvent) -> Bool { keys.handle(event) }

    private func pick(_ row: RemindMePickerModel.Row) { keys.pick(row) }

    private func setCustom() { keys.setCustom() }
}

/// What the popover does with a key and a pick. True when the key was its own.
@MainActor
struct RemindMePopoverKeys {
    let model: RemindMePickerModel
    let close: () -> Void

    /// ⌘A, ⌘C, ⌘V, ⌘X, ⌘Z (and ⇧⌘Z) edit the text; they are all the field needs.
    private static let textEditingKeys: Set<String> = ["a", "c", "v", "x", "z"]
    private static let systemKeys: Set<String> = ["q", "h", "m"]

    func handle(_ event: MailKeyEvent) -> Bool {
        // Nothing reaches the menus or the mail underneath: ⌘K would open the Command Center
        // below this, and the ↩ meant for it would set a reminder.
        let isShortcut = event.modifiers.contains(.command) || event.modifiers.contains(.control)
        if isShortcut {
            // ⌘Q, ⌘H and ⌘M are the app's and the system's whatever is open, and ⌘W closes what's
            // on top: this, not the window under it.
            if event.modifiers == [.command], Self.systemKeys.contains(event.characters.lowercased()) { return false }
            if event.modifiers == [.command], event.characters.lowercased() == "w" {
                close()
                return true
            }
            if !event.modifiers.contains(.control), !event.modifiers.contains(.option),
               Self.textEditingKeys.contains(event.characters.lowercased()) { return false }
            if !model.isPickingDate, event.modifiers == [.command], let number = Int(event.characters), let row = model.row(forShortcut: number) {
                pick(row)
            }
            return true
        }
        if model.isPickingDate {
            switch event.specialKey {
            case .escape:
                model.isPickingDate = false
                return true
            case .return:
                setCustom()
                return true
            default:
                return false
            }
        }
        switch event.specialKey {
        case .escape:
            close()
        case .return:
            if let row = model.highlightedRow { pick(row) }
        case .upArrow:
            model.moveHighlight(by: -1)
        case .downArrow:
            model.moveHighlight(by: 1)
        case .tab:
            // Nowhere else for Tab to go: the field is the only stop.
            model.toggleMode()
        case .delete, nil:
            // ⌫ edits the field; it never trashes from here.
            return false
        }
        return true
    }

    func pick(_ row: RemindMePickerModel.Row) {
        Task { await model.pick(row) }
        if model.endsPicker(row) { close() }
    }

    /// A time that has passed stays open with the reason.
    func setCustom() {
        let date = model.customDate
        Task { await model.pickCustom(date) }
        if date >= model.earliestCustomDate { close() }
    }
}

/// A system popover (compose's) keeps its parent window key while its field has the typing.
enum RemindMeKeyWindow {
    static func takesKeys(_ window: NSWindow, keyWindow: NSWindow?) -> Bool {
        guard let keyWindow else { return false }
        return window === keyWindow || window.parent === keyWindow
    }
}

/// Takes the popover's keys ahead of the focused field, while its window is key. The field keeps
/// a composition in progress (marked text).
private struct RemindMeKeyCatcher: NSViewRepresentable {
    let keyWindow: () -> NSWindow?
    let handle: (MailKeyEvent) -> Bool

    func makeNSView(context: Context) -> CatcherView {
        let view = CatcherView()
        view.update(keyWindow: keyWindow, handle: handle)
        return view
    }

    func updateNSView(_ view: CatcherView, context: Context) {
        view.update(keyWindow: keyWindow, handle: handle)
    }

    final class CatcherView: NSView {
        private var keyWindow: () -> NSWindow? = { nil }
        private var handle: (MailKeyEvent) -> Bool = { _ in false }
        private var monitor: Any?

        func update(keyWindow: @escaping () -> NSWindow?, handle: @escaping (MailKeyEvent) -> Bool) {
            self.keyWindow = keyWindow
            self.handle = handle
        }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            if let monitor {
                NSEvent.removeMonitor(monitor)
                self.monitor = nil
            }
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
                let keyEvent = MailKeyMonitor.keyEvent(from: event)
                let swallowed = MainActor.assumeIsolated { () -> Bool in
                    guard let self, let window = self.window, RemindMeKeyWindow.takesKeys(window, keyWindow: self.keyWindow()) else { return false }
                    if (window.firstResponder as? NSTextView)?.hasMarkedText() == true { return false }
                    return self.handle(keyEvent)
                }
                return swallowed ? nil : event
            }
        }

        override var isFlipped: Bool { true }
    }
}
#endif
