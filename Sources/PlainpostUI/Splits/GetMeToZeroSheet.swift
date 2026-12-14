import SwiftUI

/// Get Me To Zero's sheet (spec §5.8): "Mark all email older than [age] as Done", "Keep unread" and
/// "Keep starred" (both on), the live count, and "Do this later" / "Get me to zero". The phone
/// has its own layout (`GetMeToZeroPhoneLayout`); the Mac's is a compact dialog.
struct GetMeToZeroSheet: View {
    @ObservedObject var model: GetMeToZeroModel
    let dismiss: () -> Void

    var body: some View {
        content
            // A container, so that its controls keep their own identifiers.
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("getMeToZero.sheet")
            .task { await model.refresh() }
    }

    #if os(iOS)
    private var content: some View {
        GetMeToZeroPhoneLayout(model: model, dismiss: dismiss)
    }
    #else
    private var content: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("Get Me To Zero")
                .font(PlainpostTokens.Typography.sheetTitle)
            // "Mark all email older than [1 week ▾] as Done"
            HStack(spacing: 6) {
                Text(GetMeToZeroAge.sentenceLead)
                ageMenu
                Text(GetMeToZeroAge.sentenceTrail)
            }
            VStack(alignment: .leading, spacing: 6) {
                Toggle("Keep unread", isOn: $model.options.keepUnread)
                    .toggleStyle(.checkbox)
                    .accessibilityIdentifier("getMeToZero.keepUnread")
                Toggle("Keep starred", isOn: $model.options.keepStarred)
                    .toggleStyle(.checkbox)
                    .accessibilityIdentifier("getMeToZero.keepStarred")
            }
            Text(model.summary)
                .foregroundStyle(.secondary)
                .monospacedDigit()
                .accessibilityIdentifier("getMeToZero.summary")
            HStack {
                Spacer()
                Button("Do this later", role: .cancel, action: dismiss)
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("getMeToZero.cancel")
                Button("Get me to zero") {
                    Task {
                        if await model.confirm() { dismiss() }
                    }
                }
                .keyboardShortcut(.defaultAction)
                .buttonStyle(.plainpost(.primary))
                .disabled(!model.canConfirm)
                .accessibilityIdentifier("getMeToZero.confirm")
            }
        }
        .padding(24)
        .frame(minWidth: 420)
    }

    private var ageMenu: some View {
        Menu(model.options.age.buttonTitle) {
            ForEach(GetMeToZeroAge.allCases) { age in
                Toggle(age.title, isOn: Binding(
                    get: { model.options.age == age },
                    set: { _ in model.options.age = age }
                ))
            }
        }
        .fixedSize()
        .accessibilityLabel(GetMeToZeroAge.sentenceLead)
        .accessibilityValue(model.options.age.title)
        .accessibilityIdentifier("getMeToZero.age")
    }
    #endif
}
