import Combine
import Foundation
import PlainpostAI
import PlainpostCore

/// The AI step's live demo: a reply to the canned sample thread in the chosen tone, written
/// with the profile as typed. `draft` is the runtime's closure; it runs the chosen provider on
/// the sample only. Both apps show it through the one `OnboardingAIDemo` view.
@MainActor
public final class WriteWithAIDemoModel: ObservableObject {
    /// The reply as shown, with the parts that came from the profile marked.
    @Published public private(set) var reply: WriteWithAIDemo.Reply?
    @Published public private(set) var isRunning = false
    @Published public private(set) var error: String?
    /// The tone the next draft uses.
    @Published public private(set) var tone: DraftTone = WriteWithAIDemo.defaultTone

    private let draft: (WriterProfile, DraftTone) async throws -> String
    /// Each run's number; a run that a later one replaced drops its answer.
    private var generation = 0

    public init(draft: @escaping (WriterProfile, DraftTone) async throws -> String) {
        self.draft = draft
    }

    /// The model's text as it answered, with the demo's sign-off.
    public var output: String? { reply?.text }

    /// A reply (or an attempt at one) is on show, so a new tone writes it again.
    var hasDrafted: Bool { reply != nil || error != nil || isRunning }

    /// Writes the reply in the current tone. The previous reply stays (dimmed) until the new one
    /// arrives; a run started after this one wins.
    public func run(profile: WriterProfile) async {
        generation += 1
        let mine = generation
        let tone = tone
        isRunning = true
        error = nil
        do {
            let text = try await draft(profile, tone)
            guard mine == generation else { return }
            reply = WriteWithAIDemo.reply(modelText: text, profile: profile, tone: tone)
        } catch {
            guard mine == generation else { return }
            reply = nil
            self.error = OnboardingCopy.AI.demoFailure(error)
        }
        isRunning = false
    }

    /// Chooses the tone; true when it changed.
    @discardableResult
    func select(tone: DraftTone) -> Bool {
        guard tone != self.tone else { return false }
        self.tone = tone
        return true
    }

    /// The choice changed: an answer from another provider would mislead.
    func reset() {
        generation += 1
        reply = nil
        error = nil
        isRunning = false
    }
}
