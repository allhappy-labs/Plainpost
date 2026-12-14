import SwiftUI

/// One of a `FormSheet`'s two actions: Cancel, or the sheet's Save ("Update Password", "Add",
/// "Done"). `isWorking` shows a spinner in its place and holds it off until the work ends.
struct FormSheetAction {
    let title: String
    var role: FormButtonRole
    var isEnabled: Bool
    var isWorking: Bool
    var identifier: String?
    let action: () -> Void

    init(
        _ title: String, role: FormButtonRole = .primary, isEnabled: Bool = true, isWorking: Bool = false,
        identifier: String? = nil, action: @escaping () -> Void
    ) {
        self.title = title
        self.role = role
        self.isEnabled = isEnabled
        self.isWorking = isWorking
        self.identifier = identifier
        self.action = action
    }

    /// The sheet's Cancel: a secondary action, on Esc.
    static func cancel(_ title: String = "Cancel", isEnabled: Bool = true, identifier: String? = nil,
                       action: @escaping () -> Void) -> FormSheetAction {
        FormSheetAction(title, role: .secondary, isEnabled: isEnabled, identifier: identifier, action: action)
    }
}

/// A sheet built on the kit, one per platform (`FormSheetLook`):
/// - Mac: the sheet title (`SheetHeader`) over a `PlainpostForm(layout: .sheet)` that scrolls,
///   and under it a bar with the `accessory` leading and Cancel and the confirm action trailing
///   (the confirm last, on Return; Cancel on Esc), all on the settings canvas. The form scrolls,
///   so the sheet has the fixed size it's given (`macWidth`, `macHeight`).
/// - iPhone: a `NavigationStack` with the inline title, Cancel and the confirm action in the
///   navigation bar, and the `accessory` over the keyboard.
struct FormSheet<Content: View, Accessory: View>: View {
    let title: String
    var cancel: FormSheetAction?
    var confirm: FormSheetAction?
    var macWidth: CGFloat
    var macHeight: CGFloat
    var identifier: String?
    @ViewBuilder var accessory: Accessory
    @ViewBuilder var content: Content

    init(
        _ title: String, cancel: FormSheetAction?, confirm: FormSheetAction?, macWidth: CGFloat = FormSheetLook.macWidth,
        macHeight: CGFloat = FormSheetLook.macHeight, identifier: String? = nil,
        @ViewBuilder accessory: () -> Accessory, @ViewBuilder content: () -> Content
    ) {
        self.title = title
        self.cancel = cancel
        self.confirm = confirm
        self.macWidth = macWidth
        self.macHeight = macHeight
        self.identifier = identifier
        self.accessory = accessory()
        self.content = content()
    }

    private var hasAccessory: Bool { Accessory.self != EmptyView.self }

    var body: some View {
        #if os(macOS)
        VStack(spacing: 0) {
            SheetHeader(title: title, identifier: identifier)
                .padding(.horizontal, FormSheetLook.macMargin)
                .padding(.top, FormSheetLook.macMargin)
            PlainpostForm(layout: .sheet) { content }
                // The form scrolls under the title and over the bar, never through them.
                .clipped()
            HStack(spacing: FormMetrics.buttonSpacing) {
                accessory
                Spacer(minLength: 0)
                if let cancel {
                    FormButton(cancel.title, role: cancel.role, identifier: cancel.identifier, action: cancel.action)
                        .disabled(!cancel.isEnabled)
                        .keyboardShortcut(.cancelAction)
                }
                if let confirm {
                    FormButton(confirm.title, role: confirm.role, isWorking: confirm.isWorking,
                               identifier: confirm.identifier, action: confirm.action)
                        .disabled(!confirm.isEnabled)
                        .keyboardShortcut(.defaultAction)
                }
            }
            .padding(.horizontal, FormSheetLook.macMargin)
            .padding(.bottom, FormSheetLook.macMargin)
        }
        .frame(width: macWidth, height: macHeight)
        .background(PlainpostTokens.Palette.settingsCanvas)
        #else
        NavigationStack {
            PlainpostForm(layout: .sheet) { content }
                .navigationTitle(title)
                .navigationBarTitleDisplayMode(.inline)
                .toolbar {
                    if let cancel {
                        ToolbarItem(placement: .cancellationAction) {
                            Button(cancel.title, action: cancel.action)
                                .disabled(!cancel.isEnabled)
                                .accessibilityIdentifier(cancel.identifier ?? "")
                        }
                    }
                    if let confirm {
                        ToolbarItem(placement: .confirmationAction) {
                            if confirm.isWorking {
                                ProgressView()
                            } else {
                                Button(role: confirm.role == .destructive ? .destructive : nil, action: confirm.action) {
                                    // Destructive is red here too; the bar would draw it in the accent.
                                    Text(confirm.title)
                                        .fontWeight(.semibold)
                                        .foregroundStyle(FormButtonLook.look(role: confirm.role, isEnabled: confirm.isEnabled).label)
                                }
                                    .disabled(!confirm.isEnabled)
                                    .accessibilityIdentifier(confirm.identifier ?? "")
                            }
                        }
                    }
                    if hasAccessory {
                        ToolbarItemGroup(placement: .keyboard) {
                            accessory
                            Spacer()
                        }
                    }
                }
        }
        #endif
    }
}

extension FormSheet where Accessory == EmptyView {
    init(
        _ title: String, cancel: FormSheetAction?, confirm: FormSheetAction?, macWidth: CGFloat = FormSheetLook.macWidth,
        macHeight: CGFloat = FormSheetLook.macHeight, identifier: String? = nil, @ViewBuilder content: () -> Content
    ) {
        self.init(title, cancel: cancel, confirm: confirm, macWidth: macWidth, macHeight: macHeight,
                  identifier: identifier, accessory: { EmptyView() }, content: content)
    }
}

/// A `FormSheet`'s measures: the Mac sheet's default size and margins (the form's own sheet
/// margin, so the title, the cards and the buttons share one edge).
public enum FormSheetLook {
    public static let macWidth: CGFloat = 520
    public static let macHeight: CGFloat = 440
    public static let macMargin: CGFloat = 20
}
