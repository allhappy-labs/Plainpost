#if os(iOS)
import SwiftUI

extension MailTriageAction {
    var swipeTint: Color {
        switch self {
        case .done: .green
        case .remindMe: .indigo
        case .trash: .red
        case .spam: .orange
        case .star: .yellow
        case .markUnread: .blue
        case .move, .label, .mute: .gray
        }
    }
}

/// Settings › Inbox › Customize Actions: the conversation's bar and each side's swipes, in order,
/// kept on this iPhone. The Mac edits its bar in Settings › Inbox with the same section.
struct MobileCustomizeActionsScreen: View {
    @ObservedObject private var store = MailActionLayoutStore.shared

    var body: some View {
        List {
            ActionLayoutSection(
                title: CustomizeActionsCopy.barTitle, id: "bar", list: $store.layout.bar, limit: MailActionLayout.maxBar,
                footer: CustomizeActionsCopy.barFooter
            )
            ActionLayoutSection(
                title: "Swipe right", id: "swipeRight", list: $store.layout.swipeRight, limit: MailActionLayout.maxSwipe,
                firstNote: "Full swipe", footer: "Up to \(MailActionLayout.maxSwipe). With none, swiping right does nothing."
            )
            ActionLayoutSection(
                title: "Swipe left", id: "swipeLeft", list: $store.layout.swipeLeft, limit: MailActionLayout.maxSwipe,
                firstNote: "Full swipe", footer: "Up to \(MailActionLayout.maxSwipe). With none, swiping left does nothing."
            )
            // Reset puts back all three lists, so it ends the page.
            FormSection {
                FormButton(CustomizeActionsCopy.reset, identifier: "customize.reset") { store.reset() }
                    .disabled(store.layout == MailActionLayout.default)
            }
        }
        .environment(\.editMode, .constant(.active))
        .navigationTitle(CustomizeActionsCopy.title)
        .navigationBarTitleDisplayMode(.inline)
    }
}
#endif
