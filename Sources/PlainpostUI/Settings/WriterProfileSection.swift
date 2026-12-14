import Combine
import PlainpostCore
import SwiftUI

/// The writer profile as Settings edits it: loaded when the page opens, saved when a field
/// is submitted or loses focus.
@MainActor
final class WriterProfileEditorModel: ObservableObject {
    @Published var name = ""
    @Published var jobTitle = ""
    @Published var company = ""
    @Published var about = ""
    @Published private(set) var error: String?

    private let load: () -> WriterProfile?
    private let save: (WriterProfile) throws -> Void
    private let now: () -> Date
    private var stored: WriterProfile?

    init(load: @escaping () -> WriterProfile?, save: @escaping (WriterProfile) throws -> Void, now: @escaping () -> Date = Date.init) {
        self.load = load
        self.save = save
        self.now = now
    }

    func reload() {
        stored = load()
        name = stored?.name ?? ""
        jobTitle = stored?.jobTitle ?? ""
        company = stored?.company ?? ""
        about = stored?.companyDescription ?? ""
        error = nil
    }

    /// Saves only a change; nothing stored and every field empty saves nothing.
    func commit() {
        let typed = WriterProfile(name: name, jobTitle: jobTitle, company: company, companyDescription: about, updatedAt: now())
        let validated: WriterProfile
        do {
            validated = try typed.validated()
        } catch {
            self.error = OnboardingCopy.AI.profileTooLong
            return
        }
        let unchanged = stored.map {
            ($0.name, $0.jobTitle, $0.company, $0.companyDescription)
                == (validated.name, validated.jobTitle, validated.company, validated.companyDescription)
        } ?? validated.isEmpty
        guard !unchanged else { error = nil; return }
        do {
            try save(validated)
            stored = validated
            error = nil
        } catch {
            self.error = OnboardingCopy.AI.profileSaveFailed
        }
    }
}

/// "So drafts sound like you": the four profile fields every AI draft prompt carries, saved
/// on Return and when a field loses the cursor.
struct WriterProfileSection: View {
    @ObservedObject var model: WriterProfileEditorModel

    var body: some View {
        FormSection(OnboardingCopy.AI.profileTitle, footer: WriterProfileSection.footer) {
            FormTextField(OnboardingCopy.AI.name, text: $model.name, kind: .name,
                          identifier: "settings.ai.profile.name", onSubmit: model.commit, onEndEditing: model.commit)
            FormTextField(OnboardingCopy.AI.jobTitle, text: $model.jobTitle,
                          identifier: "settings.ai.profile.jobTitle", onSubmit: model.commit, onEndEditing: model.commit)
            FormTextField(OnboardingCopy.AI.company, text: $model.company,
                          identifier: "settings.ai.profile.company", onSubmit: model.commit, onEndEditing: model.commit)
            FormTextField(OnboardingCopy.AI.about, text: $model.about, prompt: OnboardingCopy.AI.aboutPrompt, lines: 2...4,
                          identifier: "settings.ai.profile.about", onSubmit: model.commit, onEndEditing: model.commit)
            if let error = model.error {
                FormStatus(.error, error)
                    .accessibilityIdentifier("settings.ai.profile.error")
            }
        }
        .onAppear(perform: model.reload)
        .onDisappear(perform: model.commit)
    }

    static let footer = "AI drafts and rewrites are written as you, at your company."
}
