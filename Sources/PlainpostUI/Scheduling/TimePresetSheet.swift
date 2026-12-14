import PlainpostCore
import SwiftUI

/// The shared time picker for Send Later, reminders and snooze: the same rows on iPhone (a
/// sheet) and Mac (a popover). `alertMe` adds the reminder's Alert Me toggle.
struct TimePresetSheet: View {
    let title: String
    let alertMe: Binding<Bool>?
    let onPick: (Date) -> Void
    let onClose: () -> Void
    @StateObject private var model: TimePresetSheetModel

    init(
        title: String,
        purpose: TimePresetPurpose,
        alertMe: Binding<Bool>?,
        onPick: @escaping (Date) -> Void,
        onClose: @escaping () -> Void
    ) {
        self.title = title
        self.alertMe = alertMe
        self.onPick = onPick
        self.onClose = onClose
        _model = StateObject(wrappedValue: TimePresetSheetModel(purpose: purpose))
    }

    var body: some View {
        #if os(iOS)
        NavigationStack {
            rows
                .listStyle(.insetGrouped)
                .navigationTitle(title)
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button(action: onClose) { Label("Close", systemImage: "xmark") }
                            .accessibilityIdentifier("timePreset.close")
                    }
                }
        }
        .presentationDetents([.medium, .large])
        .onAppear { model.refresh() }
        #else
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            HStack {
                Text(title).font(.headline)
                Spacer()
                Button(action: onClose) { Image(systemName: "xmark") }
                    .buttonStyle(.borderless)
                    .accessibilityLabel("Close")
                    .accessibilityIdentifier("timePreset.close")
            }
            rows
                .listStyle(.inset)
                .frame(minHeight: model.isPickingDate ? 460 : 260)
        }
        .padding(PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .frame(width: 340)
        .onAppear { model.refresh() }
        #endif
    }

    private var rows: some View {
        List {
            Section {
                ForEach(model.presets, id: \.id) { preset in
                    Button { pick(preset.date) } label: {
                        // The preset and its time on one line where both fit whole; else the
                        // time under the preset (large text).
                        ValueActionRow(spacing: PlainpostTokens.Spacing.s) {
                            Label(preset.title, systemImage: "clock")
                        } action: {
                            Text(preset.trailingText).foregroundStyle(.secondary)
                        }
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("timePreset.\(preset.id.rawValue)")
                }
                Button { model.isPickingDate.toggle() } label: {
                    HStack {
                        Label("Pick Date", systemImage: "calendar")
                        Spacer()
                        Image(systemName: model.isPickingDate ? "chevron.up" : "chevron.down")
                            .foregroundStyle(.secondary)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("timePreset.pickDate")
                if model.isPickingDate {
                    DatePicker(
                        "Date", selection: $model.customDate, in: model.earliestCustomDate...,
                        displayedComponents: [.date, .hourAndMinute]
                    )
                    .datePickerStyle(.graphical)
                    .labelsHidden()
                    Button("Set") { pick(model.customDate) }
                        .accessibilityIdentifier("timePreset.setDate")
                }
            }
            if let alertMe {
                Section {
                    Toggle(isOn: alertMe) { Label("Alert Me", systemImage: "bell") }
                        .accessibilityIdentifier("timePreset.alertMe")
                }
            }
            if let error = model.errorMessage {
                Section { StatusMessage(.error, error) }
            }
        }
    }

    private func pick(_ date: Date) {
        guard let confirmed = model.confirm(date) else { return }
        onPick(confirmed)
    }
}

extension View {
    /// Presents `TimePresetSheet`: a sheet on iPhone, a popover on the Mac. `onPick` runs once
    /// the picker has closed.
    func timePresetPicker(
        isPresented: Binding<Bool>,
        title: String,
        purpose: TimePresetPurpose,
        alertMe: Binding<Bool>? = nil,
        onPick: @escaping (Date) -> Void
    ) -> some View {
        modifier(TimePresetPickerModifier(
            isPresented: isPresented, title: title, purpose: purpose, alertMe: alertMe, onPick: onPick
        ))
    }
}

private struct TimePresetPickerModifier: ViewModifier {
    @Binding var isPresented: Bool
    let title: String
    let purpose: TimePresetPurpose
    let alertMe: Binding<Bool>?
    let onPick: (Date) -> Void

    func body(content: Content) -> some View {
        #if os(iOS)
        content.sheet(isPresented: $isPresented) { sheet }
        #else
        // Esc closes this and stops here, not whatever the popover sits on.
        content.popover(isPresented: $isPresented, arrowEdge: .bottom) { sheet.onExitCommand { isPresented = false } }
        #endif
    }

    private var sheet: some View {
        TimePresetSheet(
            title: title, purpose: purpose, alertMe: alertMe,
            onPick: { date in
                isPresented = false
                onPick(date)
            },
            onClose: { isPresented = false }
        )
    }
}

#Preview("Send Later") {
    TimePresetSheet(title: "Send Later", purpose: .sendLater, alertMe: nil, onPick: { _ in }, onClose: {})
}

#Preview("Remind Me") {
    TimePresetSheet(title: "Remind Me", purpose: .reminder, alertMe: .constant(true), onPick: { _ in }, onClose: {})
}
