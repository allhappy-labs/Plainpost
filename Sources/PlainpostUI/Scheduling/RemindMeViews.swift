import PlainpostCore
import SwiftUI

/// What Remind Me's surfaces say, on both apps: the mode group's choices and the custom date's
/// copy. The rows' titles and times are the picker model's.
extension RemindMePickerModel {
    /// The mode group's two choices, in order, with their identifier suffixes.
    static let modeOptions: [ReminderMode] = [.ifNoReply, .regardless]

    static func modeTitle(_ mode: ReminderMode) -> String {
        switch mode {
        case .ifNoReply: "If no reply"
        case .regardless: "Regardless"
        case .standard: "Remind me"
        }
    }

    static let pickDateTitle = "Pick date & time"
    static let setReminderTitle = "Set Reminder"
    /// The typed time's field, on both apps; what it reads shows as the first row ("Fri, Oct 30 · 3:00 PM", or
    /// "Pick a date" when the core's parser doesn't understand it).
    static let fieldPrompt = "Remind me… e.g. fri 3pm"
}

/// Which surface a Remind Me part sits on: the Mac's always-dark command popover, or the
/// iPhone's system sheet.
enum RemindMeTone {
    case popover, system

    var primary: Color {
        self == .popover ? PlainpostTokens.CommandPopover.primaryText : PlainpostTokens.Palette.primaryText
    }
    var secondary: Color {
        self == .popover ? PlainpostTokens.CommandPopover.secondaryText : PlainpostTokens.Palette.secondaryText
    }
    /// Remove Reminder's red: the popover keeps its own readable red, the sheet the status colour.
    var destructive: Color {
        self == .popover ? PlainpostTokens.CommandPopover.destructiveText : PlainpostTokens.Palette.statusError
    }
}

/// One Remind Me row, the same on both apps: its title (red for Remove Reminder), the time it
/// comes back trailing, and on the Mac its ⌘ number.
struct RemindMeRowLabel: View {
    @ObservedObject var model: RemindMePickerModel
    let row: RemindMePickerModel.Row
    let tone: RemindMeTone

    var body: some View {
        Group {
            if tone == .popover {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    titleText.lineLimit(1)
                    Spacer(minLength: PlainpostTokens.Spacing.s)
                    if let trailing = model.trailing(for: row) {
                        trailingText(trailing).lineLimit(1)
                    }
                    if let number = model.shortcut(for: row) {
                        Keycap("⌘\(number)", on: .popover)
                    }
                }
            } else if let trailing = model.trailing(for: row) {
                // The sheet's title and time on one line where both fit whole; else the time
                // under the title (large text) rather than both squeezed.
                ValueActionRow(spacing: PlainpostTokens.Spacing.s) {
                    titleText
                } action: {
                    trailingText(trailing)
                }
            } else {
                titleText
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .contentShape(Rectangle())
    }

    private var titleText: some View {
        Text(model.title(for: row))
            .font(PlainpostTokens.Typography.body)
            .foregroundStyle(row == .removeReminder ? tone.destructive : tone.primary)
    }

    private func trailingText(_ trailing: String) -> some View {
        Text(trailing)
            .font(tone == .popover ? PlainpostTokens.Typography.footnote : PlainpostTokens.Typography.body)
            .foregroundStyle(tone.secondary)
    }
}

#if os(iOS)
/// Remind Me on iPhone: the typed time ("fri 3pm") over the picker's rows, as on the Mac's popover: what was typed
/// shows as the first row, the time it means or "Pick a date". Then the rows with their times, If no reply /
/// Regardless when the newest message is mine, and Pick date & time. A live reminder says when it comes back and
/// offers Remove Reminder. `footer` adds a surface's own rows (compose's Alert Me).
struct RemindMeSheet: View {
    @StateObject private var picker: RemindMePickerModel
    let close: () -> Void
    var footer: AnyView?
    @FocusState private var fieldFocused: Bool

    init(picker: @autoclosure @escaping () -> RemindMePickerModel, close: @escaping () -> Void, footer: AnyView? = nil) {
        _picker = StateObject(wrappedValue: picker())
        self.close = close
        self.footer = footer
    }

    var body: some View {
        PlainpostSheet("Remind Me", closeIdentifier: "remind.close", onClose: close) {
            List {
                if let header = picker.header {
                    Text(header)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .accessibilityIdentifier("remind.header")
                }
                if picker.isPickingDate {
                    datePicker
                } else {
                    Section {
                        field
                        ForEach(picker.rows) { row in
                            Button { pick(row) } label: {
                                RemindMeRowLabel(model: picker, row: row, tone: .system)
                            }
                            .accessibilityIdentifier("remind.row.\(row.id)")
                        }
                    }
                    if picker.showsModeGroup {
                        Section(RemindMePickerModel.modeGroupLabel) {
                            Picker(RemindMePickerModel.modeGroupLabel, selection: $picker.mode) {
                                ForEach(RemindMePickerModel.modeOptions, id: \.self) { mode in
                                    Text(RemindMePickerModel.modeTitle(mode)).tag(mode)
                                }
                            }
                            .pickerStyle(.segmented)
                            .labelsHidden()
                            .accessibilityIdentifier("remind.mode")
                        }
                    }
                    if let footer { footer }
                }
            }
            // Scrolling the rows lowers the keyboard, so the presets under it can be reached.
            .scrollDismissesKeyboard(.interactively)
        }
        // VoiceOver hears what the typed time means, as on the Mac.
        .onChange(of: picker.text) { MailAnnouncement.post(picker.announcement) }
    }

    /// The typed time. Return picks what it means; empty, it only lowers the keyboard.
    private var field: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            Image(systemName: "keyboard")
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .accessibilityHidden(true)
            TextField(RemindMePickerModel.fieldPrompt, text: $picker.text)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .submitLabel(.done)
                .focused($fieldFocused)
                .onSubmit {
                    guard !picker.text.trimmingCharacters(in: .whitespaces).isEmpty, let row = picker.highlightedRow else { return }
                    pick(row)
                }
                .accessibilityLabel("Remind me at")
                .accessibilityIdentifier("remind.field")
        }
    }

    private func pick(_ row: RemindMePickerModel.Row) {
        fieldFocused = false
        Task { await picker.pick(row) }
        if picker.endsPicker(row) { close() }
    }

    @ViewBuilder
    private var datePicker: some View {
        Section {
            DatePicker("Date and time", selection: $picker.customDate, in: picker.earliestCustomDate...)
                .accessibilityIdentifier("remind.datePicker")
            if let error = picker.errorMessage {
                StatusMessage(.error, error).accessibilityIdentifier("remind.error")
            }
            Button(RemindMePickerModel.setReminderTitle) {
                let date = picker.customDate
                Task { await picker.pickCustom(date) }
                if date >= picker.earliestCustomDate { close() }
            }
            .accessibilityIdentifier("remind.setCustom")
        }
    }
}
#endif
