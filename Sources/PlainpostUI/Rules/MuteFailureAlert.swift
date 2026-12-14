import SwiftUI

/// Why a mute or unmute didn't happen, as an alert. A modifier of its own keeps the root
/// view's modifier chain short enough to type-check.
struct MuteFailureAlert: ViewModifier {
    @ObservedObject var mute: MuteController

    func body(content: Content) -> some View {
        content.alert("Mute", isPresented: Binding(
            get: { mute.failure != nil },
            set: { if !$0 { mute.failure = nil } }
        )) {
            Button("OK", role: .cancel) { mute.failure = nil }
        } message: {
            Text(mute.failure ?? "")
        }
    }
}
