import SwiftUI

/// "Remind Me needs Plainpost Sync", and its variants: an action prompt (title, body, then the
/// buttons stacked, the first on Return).
struct NeedsPlainpostSyncSheet: View {
    @ObservedObject var model: NeedsPlainpostSyncModel
    /// Kept while the sheet animates away, when the model has already let go of the route.
    let copy: NeedsPlainpostSyncCopy
    let buttons: [NeedsPlainpostSyncModel.Button]

    var body: some View {
        ActionPrompt(
            title: copy.title,
            message: copy.body,
            layout: .sheet,
            actions: buttons.map { button in
                PlainpostPromptAction(button.title, identifier: button.identifier) { model.perform(button) }
            }
        )
        .padding(PlainpostTokens.Spacing.xxl)
        #if os(macOS)
        .frame(width: 420)
        #else
        .presentationDetents([.medium, .large])
        #endif
        // Esc on every variant, whichever button is primary.
        .background {
            Button("", action: model.notNow)
                .keyboardShortcut(.cancelAction)
                .opacity(0)
                .accessibilityHidden(true)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("needsSync.sheet")
    }
}

/// The one sheet on the window: the mail window's, or (`host`) the compose window that asked.
struct NeedsPlainpostSyncPresenting: ViewModifier {
    @ObservedObject var model: NeedsPlainpostSyncModel
    var host: UUID?
    /// False leaves it to another host: on iPhone only the topmost sheet can present one.
    var isActive = true

    private var isPresented: Binding<Bool> {
        Binding(get: { isActive && model.isPresenting(in: host) }, set: { if !$0 { model.dismissedBySystem() } })
    }

    func body(content: Content) -> some View {
        content.sheet(isPresented: isPresented) {
            if let route = model.presented, let copy = NeedsPlainpostSyncCopy(route: route) {
                NeedsPlainpostSyncSheet(model: model, copy: copy, buttons: model.buttons)
            }
        }
    }
}

