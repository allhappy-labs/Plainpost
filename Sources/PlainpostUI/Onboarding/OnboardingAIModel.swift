import Combine
import Foundation
import PlainpostAI
import PlainpostCore

/// The AI step's three choices. Your own API key covers every remote vendor; which one is
/// `OnboardingAIModel.ownKeyVendor`.
public enum OnboardingAIChoice: String, CaseIterable, Identifiable, Sendable {
    case foundation
    case ownKey
    case off

    public var id: String { rawValue }
}

/// The AI step: the provider choice (On this Mac, Your own API key with Anthropic, OpenAI or
/// OpenRouter, Off), the writer profile
/// and the live demo. The choice and profile are saved on Continue; Skip leaves them as they
/// were. One exception, accepted: a key typed under Your own API key goes to the Keychain when
/// it is submitted or the demo runs, since the demo needs it.
@MainActor
public final class OnboardingAIModel: ObservableObject {
    /// What the step needs from the runtime.
    public struct Services {
        public var foundationAvailability: () -> FoundationModelsAvailability
        public var loadProfile: () -> WriterProfile?
        public var saveProfile: (WriterProfile) throws -> Void
        /// Writes the demo reply with this provider id, for the profile as typed, in the tone.
        public var draftDemo: (_ providerID: String, _ profile: WriterProfile, _ tone: DraftTone) async throws -> String
        public var defaultName: () -> String
        public var now: () -> Date
        /// A pull brought another device's profile.
        public var remoteProfileChanges: AnyPublisher<Void, Never>

        public init(
            foundationAvailability: @escaping () -> FoundationModelsAvailability,
            loadProfile: @escaping () -> WriterProfile?,
            saveProfile: @escaping (WriterProfile) throws -> Void,
            draftDemo: @escaping (_ providerID: String, _ profile: WriterProfile, _ tone: DraftTone) async throws -> String,
            defaultName: @escaping () -> String = { DeviceOwnerName.current },
            now: @escaping () -> Date = Date.init,
            remoteProfileChanges: AnyPublisher<Void, Never> = Empty().eraseToAnyPublisher()
        ) {
            self.remoteProfileChanges = remoteProfileChanges
            self.foundationAvailability = foundationAvailability
            self.loadProfile = loadProfile
            self.saveProfile = saveProfile
            self.draftDemo = draftDemo
            self.defaultName = defaultName
            self.now = now
        }

        /// No runtime (previews): nothing to load or save, and no demo.
        public static var unavailable: Services { Services(
            foundationAvailability: { .unavailable("") },
            loadProfile: { nil },
            saveProfile: { _ in },
            draftDemo: { _, _, _ in throw AIUnavailableError.off }
        ) }
    }

    @Published public var choice: OnboardingAIChoice = .off
    /// The vendor Your own API key uses.
    @Published public private(set) var ownKeyVendor: RemoteAIVendor = .anthropic
    @Published public var name = "" { didSet { noteEdit(oldValue, name) } }
    @Published public var jobTitle = "" { didSet { noteEdit(oldValue, jobTitle) } }
    @Published public var company = "" { didSet { noteEdit(oldValue, company) } }
    @Published public var about = "" { didSet { noteEdit(oldValue, about) } }
    @Published public private(set) var saveError: String?
    /// Auto Drafts as chosen here; saved with the rest on Continue.
    @Published public var autoDraftsOn = false

    public let settings: AIProviderSettingsViewModel
    public let demo: WriteWithAIDemoModel
    private let services: Services
    private let availability: FoundationModelsAvailability
    /// The profile as last read from the store; Continue saves only a change to it.
    private var storedProfile: WriterProfile?
    private let defaultName: String
    /// The user typed in a profile field: reads from the store no longer replace the fields.
    private var edited = false
    /// Set while the fields are filled from the store, which isn't an edit.
    private var filling = false
    private var remoteChanges: AnyCancellable?

    public init(settings: AIProviderSettingsViewModel, services: Services) {
        self.settings = settings
        self.services = services
        self.availability = services.foundationAvailability()
        self.storedProfile = services.loadProfile()
        self.defaultName = services.defaultName().trimmingCharacters(in: .whitespacesAndNewlines)
        // The demo writes with whatever is chosen when it runs; the provider is read then.
        let current = Box()
        self.demo = WriteWithAIDemoModel(draft: { profile, tone in
            try await services.draftDemo(current.providerID, profile, tone)
        })
        choiceBox = current

        fill(from: storedProfile)
        autoDraftsOn = settings.autoDrafts?.isEnabled ?? false
        // The saved vendor, else one that already has a key, else the first.
        let savedVendor = AIProviderSelection.remoteVendor(settings.selectedProviderID)
        ownKeyVendor = savedVendor
            ?? settings.remoteProviders.first { !$0.configuration.apiKey.isEmpty }?.vendor
            ?? AIProviderSettingsViewModel.remoteVendorOrder[0]
        // On this Mac when it works; otherwise the saved own key, else Off.
        let saved: OnboardingAIChoice? = savedVendor != nil ? .ownKey : OnboardingAIChoice(rawValue: settings.selectedProviderID)
        if availability == .available {
            choice = saved ?? .foundation
        } else {
            choice = saved == .ownKey ? .ownKey : .off
        }
        choiceBox.providerID = providerID
        // The runtime delivers these on the main actor.
        remoteChanges = services.remoteProfileChanges
            .sink { [weak self] in self?.reloadStoredProfile() }
    }

    private final class Box: @unchecked Sendable {
        var providerID = AIProviderSelection.offProviderID
    }

    private let choiceBox: Box

    /// The provider the step's choice stands for.
    public var providerID: String {
        switch choice {
        case .foundation: "foundation"
        case .ownKey: ownKeyVendor.providerID
        case .off: AIProviderSelection.offProviderID
        }
    }

    /// The vendor's key and models, as Settings shows them.
    public var ownKey: RemoteAIProviderSettingsModel { settings.remote(ownKeyVendor) }

    /// Your own API key still needs a key (or, without a preset, a model) before Continue.
    public var needsKey: Bool { choice == .ownKey && !ownKey.hasRequiredFields }

    /// What Continue says while `needsKey`.
    public var keyMissingMessage: String { OnboardingCopy.AI.keyMissing(ownKeyVendor) }

    /// The card's privacy line, naming the chosen vendor.
    public func privacyLine(_ choice: OnboardingAIChoice) -> String {
        OnboardingCopy.AI.privacyLine(choice, vendor: ownKeyVendor)
    }

    /// The Auto Drafts note for the current choice.
    public func autoDraftsPrivacy(cap: Int) -> String {
        OnboardingCopy.AI.autoDraftsPrivacy(
            providerID: providerID, modelID: choice == .ownKey ? ownKey.effectiveModelID : "", cap: cap)
    }

    public func selectVendor(_ vendor: RemoteAIVendor) {
        guard vendor != ownKeyVendor else { return }
        ownKeyVendor = vendor
        choiceBox.providerID = providerID
        demo.reset()
    }

    /// Why On this Mac can't be chosen; nil when it can.
    public var appleIntelligenceUnavailableReason: String? {
        OnboardingCopy.AI.unavailableReason(availability)
    }

    public func isEnabled(_ choice: OnboardingAIChoice) -> Bool {
        choice != .foundation || availability == .available
    }

    public func select(_ choice: OnboardingAIChoice) {
        guard isEnabled(choice), choice != self.choice else { return }
        self.choice = choice
        choiceBox.providerID = providerID
        demo.reset()
    }

    /// Reads the stored profile again, until the user has typed in a field: the step appearing,
    /// or a pull bringing another device's profile.
    public func reloadStoredProfile() {
        guard !edited else { return }
        storedProfile = services.loadProfile()
        fill(from: storedProfile)
    }

    /// The stored profile, or the Mac user's name when there is none.
    private func fill(from stored: WriterProfile?) {
        filling = true
        defer { filling = false }
        name = stored?.name ?? defaultName
        jobTitle = stored?.jobTitle ?? ""
        company = stored?.company ?? ""
        about = stored?.companyDescription ?? ""
    }

    private func noteEdit(_ old: String, _ new: String) {
        if !filling, old != new { edited = true }
    }

    /// The demo column shows unless AI is off.
    public var showsDemo: Bool { choice != .off }

    /// The demo's sample thread, addressed to the profile as typed.
    public var demoThread: WriteWithAIDemo.Thread { WriteWithAIDemo.thread(profile: profile, now: demoNow) }
    /// The moment the sample thread's times are told from.
    public var demoNow: Date { services.now() }

    /// The profile as typed.
    public var profile: WriterProfile {
        WriterProfile(name: name, jobTitle: jobTitle, company: company, companyDescription: about, updatedAt: services.now())
    }

    /// Writes the sample reply with the chosen provider. A typed key is saved first, so the
    /// demo uses it.
    public func runDemo() async {
        guard showsDemo else { return }
        if choice == .ownKey { ownKey.save() }
        await demo.run(profile: profile)
    }

    /// Chooses the demo's tone; once a reply is on show, writes it again in that tone.
    public func selectDemoTone(_ tone: DraftTone) async {
        guard demo.select(tone: tone), demo.hasDrafted else { return }
        await runDemo()
    }

    /// Saves the choice and the profile, and renames the accounts added during this onboarding
    /// when Name differs from the default. False (with `saveError`) when the profile can't be
    /// saved; the step then stays.
    @discardableResult
    public func confirm(addedAccountIDs: [AccountID], renameAccount: (String, AccountID) -> Void) -> Bool {
        let typed: WriterProfile
        do {
            typed = try profile.validated()
        } catch {
            saveError = OnboardingCopy.AI.profileTooLong
            return false
        }
        // Your own API key goes on only with a complete key that was saved.
        if choice == .ownKey {
            guard ownKey.hasRequiredFields else {
                saveError = keyMissingMessage
                return false
            }
            guard ownKey.save() else {
                saveError = OnboardingCopy.AI.keyNotSaved
                return false
            }
        }
        if differs(typed, from: storedProfile) {
            do {
                try services.saveProfile(typed)
            } catch {
                saveError = OnboardingCopy.AI.profileSaveFailed
                return false
            }
        }
        saveError = nil
        settings.selectProvider(providerID)
        settings.autoDrafts?.setEnabled(autoDraftsOn && choice != .off)
        if !typed.name.isEmpty, typed.name != defaultName {
            for id in addedAccountIDs { renameAccount(typed.name, id) }
        }
        return true
    }

    /// A change worth saving: any field differs from what is stored. With nothing stored, an
    /// empty profile isn't saved, nor one that is only the prefilled Mac user's name: that would
    /// overwrite a profile still on its way from another device.
    private func differs(_ typed: WriterProfile, from stored: WriterProfile?) -> Bool {
        guard let stored else {
            let onlyDefaultName = typed.name == defaultName
                && typed.jobTitle.isEmpty && typed.company.isEmpty && typed.companyDescription.isEmpty
            return !typed.isEmpty && !onlyDefaultName
        }
        return (typed.name, typed.jobTitle, typed.company, typed.companyDescription)
            != (stored.name, stored.jobTitle, stored.company, stored.companyDescription)
    }
}
