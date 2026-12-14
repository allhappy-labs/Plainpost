import Combine
import Parley
import SwiftUI

extension View {
    /// Dictation in a Parley chat's composer, as in compose: the mic beside Send, the voice bar
    /// in the field's place while it runs, and what was said added after what's typed in `text`.
    /// Words whose chat view left mid-recording go in too, since `text` outlives the view.
    func chatVoiceInput(_ text: Binding<String>, id: String) -> some View {
        modifier(ChatVoiceInput(text: text, id: id))
    }
}

private struct ChatVoiceInput: ViewModifier {
    @Binding var text: String
    let id: String
    /// Held, not observed (@State, not @StateObject): the waveform's levels redraw the bar,
    /// not the whole chat.
    @State private var voice = VoiceDraftModel(makeTranscriber: ComposeVoice.makeTranscriber)
    @State private var isActive = false

    func body(content: Content) -> some View {
        content
            .parleyComposerVoice(ParleyComposerVoice(
                isActive: isActive,
                button: VoiceInputButton(model: voice, id: id, size: 34, tint: PlainpostTokens.Palette.secondaryIcon),
                bar: VoiceInputBar(model: voice, id: id, stopDiameter: 34)
            ))
            .onReceive(voice.$state.map { $0 != .idle }.removeDuplicates()) { isActive = $0 }
            #if os(macOS)
            // ↩ stops and Esc cancels, as in compose and as the bar's tooltips say.
            .voiceInputKeys(voice)
            #endif
            .onAppear {
                let text = $text
                let add: (String) -> Void = { text.wrappedValue = VoiceDraftModel.appending($0, to: text.wrappedValue) }
                voice.insertRaw = add
                voice.keepOrphan = add
            }
            .onDisappear { voice.composerWentAway() }
    }
}
