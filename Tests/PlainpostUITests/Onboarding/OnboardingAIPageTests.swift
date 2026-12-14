import Combine
import Foundation
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// The AI step: On this Mac / Your own API key / Off, the writer profile, the account names
/// it updates, and the live demo.
@MainActor
final class OnboardingAIPageTests: XCTestCase {
    private var suiteName = ""
    private var defaults: UserDefaults!
    private var preferences: UserDefaultsAIProviderPreferenceStore!
    private var savedProfiles: [WriterProfile] = []
    private var storedProfile: WriterProfile?
    private var demoCalls: [(String, WriterProfile, DraftTone)] = []
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    override func setUp() {
        super.setUp()
        suiteName = "onboarding-ai-\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suiteName)
        preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        savedProfiles = []
        storedProfile = nil
        demoCalls = []
        remoteStores = Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map { ($0, InMemoryRemoteAIConfigurationStore()) })
    }

    override func tearDown() {
        defaults.removePersistentDomain(forName: suiteName)
        super.tearDown()
    }

    private var remoteStores: [RemoteAIVendor: InMemoryRemoteAIConfigurationStore] = [:]

    private func makeModel(
        availability: FoundationModelsAvailability = .available,
        demo: @escaping (String, WriterProfile) async throws -> String = { _, _ in "Thanks Dana, Thursday at 3 works." },
        remoteProfileChanges: AnyPublisher<Void, Never> = Empty().eraseToAnyPublisher()
    ) -> OnboardingAIModel {
        let settings = AIProviderSettingsViewModel.production(preferenceStore: preferences, remoteStores: remoteStores)
        return OnboardingAIModel(settings: settings, services: .init(
            foundationAvailability: { availability },
            loadProfile: { [unowned self] in self.storedProfile },
            saveProfile: { [unowned self] in self.savedProfiles.append($0) },
            draftDemo: { [unowned self] id, profile, tone in
                self.demoCalls.append((id, profile, tone))
                return try await demo(id, profile)
            },
            defaultName: { "Maryna Vdovenko" },
            now: { [now] in now },
            remoteProfileChanges: remoteProfileChanges
        ))
    }

    func testAppleIntelligenceUnavailableDisablesChoice() {
        let available = makeModel()
        XCTAssertTrue(available.isEnabled(.foundation))
        XCTAssertNil(available.appleIntelligenceUnavailableReason)
        XCTAssertEqual(available.choice, .foundation, "On this Mac is preselected when it works")

        let turnedOff = makeModel(availability: .appleIntelligenceDisabled)
        XCTAssertFalse(turnedOff.isEnabled(.foundation))
        #if os(macOS)
        XCTAssertEqual(turnedOff.appleIntelligenceUnavailableReason, "Turn on Apple Intelligence in System Settings")
        #else
        XCTAssertEqual(turnedOff.appleIntelligenceUnavailableReason, "Turn on Apple Intelligence in Settings")
        #endif
        XCTAssertNotEqual(turnedOff.choice, .foundation)
        turnedOff.select(.foundation)
        XCTAssertNotEqual(turnedOff.choice, .foundation, "an unavailable choice can't be picked")

        for availability in [FoundationModelsAvailability.deviceNotEligible, .requiresNewerOS, .unavailable("x")] {
            let model = makeModel(availability: availability)
            XCTAssertFalse(model.isEnabled(.foundation))
            #if os(macOS)
            XCTAssertEqual(model.appleIntelligenceUnavailableReason, "This Mac doesn't support Apple Intelligence")
            #else
            XCTAssertEqual(model.appleIntelligenceUnavailableReason, "This iPhone doesn't support Apple Intelligence")
            #endif
        }
        XCTAssertTrue(turnedOff.isEnabled(.ownKey))
        XCTAssertTrue(turnedOff.isEnabled(.off))
    }

    func testContinueSavesChoiceAndProfile() {
        let model = makeModel()
        XCTAssertEqual(model.name, "Maryna Vdovenko", "Name starts as the Mac user's name")
        model.select(.off)
        XCTAssertNotEqual(preferences.selectedProviderID(), "off", "nothing is saved before Continue")
        XCTAssertTrue(savedProfiles.isEmpty)
        model.jobTitle = "Founder"
        model.company = "Plainpost"
        model.about = "A private mail app"

        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in XCTFail("the name wasn't changed") }))
        XCTAssertEqual(preferences.selectedProviderID(), "off")
        XCTAssertEqual(model.settings.selectedProviderID, "off")
        XCTAssertEqual(savedProfiles, [WriterProfile(
            name: "Maryna Vdovenko", jobTitle: "Founder", company: "Plainpost", companyDescription: "A private mail app", updatedAt: now
        )], "the default name is saved with the fields typed next to it")

        // A profile that can't be saved keeps the step.
        let tooLong = makeModel()
        tooLong.company = String(repeating: "a", count: 81)
        XCTAssertFalse(tooLong.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertNotNil(tooLong.saveError)
    }

    func testStoredProfileIsShownAndAnUnchangedOneIsNotSavedAgain() {
        storedProfile = WriterProfile(name: "Sam", jobTitle: "CEO", company: "Acme", companyDescription: "", updatedAt: now)
        let model = makeModel()
        XCTAssertEqual([model.name, model.jobTitle, model.company, model.about], ["Sam", "CEO", "Acme", ""])
        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertTrue(savedProfiles.isEmpty, "an unchanged profile isn't queued again")
    }

    func testNameUpdatesAccountsAddedInOnboardingOnly() {
        let model = makeModel()
        var renamed: [(String, AccountID)] = []
        model.name = "Maryna V."
        XCTAssertTrue(model.confirm(addedAccountIDs: [AccountID("acc_new")], renameAccount: { renamed.append(($0, $1)) }))
        XCTAssertEqual(renamed.map(\.0), ["Maryna V."])
        XCTAssertEqual(renamed.map(\.1), [AccountID("acc_new")], "only accounts added in this onboarding")

        renamed = []
        let unchanged = makeModel()
        XCTAssertTrue(unchanged.confirm(addedAccountIDs: [AccountID("acc_new")], renameAccount: { renamed.append(($0, $1)) }))
        XCTAssertTrue(renamed.isEmpty, "the default name is what setup already used")

        let cleared = makeModel()
        cleared.name = "  "
        XCTAssertTrue(cleared.confirm(addedAccountIDs: [AccountID("acc_new")], renameAccount: { renamed.append(($0, $1)) }))
        XCTAssertTrue(renamed.isEmpty, "an empty name never renames an account")
    }

    func testDemoHiddenWhenOff() {
        let model = makeModel()
        XCTAssertTrue(model.showsDemo)
        model.select(.ownKey)
        XCTAssertTrue(model.showsDemo)
        model.select(.off)
        XCTAssertFalse(model.showsDemo)
    }

    func testDemoShowsDraft() async throws {
        let model = makeModel()
        model.jobTitle = "Founder"
        model.company = "Acme"
        XCTAssertNil(model.demo.output)
        await model.runDemo()
        XCTAssertEqual(model.demo.output, "Thanks Dana, Thursday at 3 works.\n\nAll the best,\nMaryna Vdovenko\nFounder, Acme",
                       "the model's reply, signed from the profile")
        let reply = try XCTUnwrap(model.demo.reply)
        XCTAssertEqual(reply.spans.filter { $0.field != nil }.map(\.text), ["Maryna Vdovenko", "Founder", "Acme"])
        XCTAssertTrue(reply.showsProfile)
        XCTAssertFalse(model.demo.isRunning)
        XCTAssertNil(model.demo.error)
        XCTAssertEqual(demoCalls.map(\.0), ["foundation"], "the chosen provider writes it")
        XCTAssertEqual(demoCalls.first?.1.company, "Acme", "with the profile as typed")
        XCTAssertEqual(demoCalls.first?.2, .friendly, "in the default tone")

        let failing = makeModel(demo: { _, _ in throw AIUnavailableError.off })
        await failing.runDemo()
        XCTAssertNil(failing.demo.output)
        XCTAssertNotNil(failing.demo.error)
    }

    /// The sample thread greets the user by first name and names their company; without them it
    /// still reads naturally.
    func testDemoThreadFollowsTheProfile() {
        let model = makeModel()
        model.company = "Acme"
        let thread = model.demoThread
        XCTAssertEqual(thread.messages.count, 3)
        XCTAssertTrue(thread.messages[0].body.hasPrefix("Hi Maryna,"), thread.messages[0].body)
        XCTAssertTrue(thread.messages[0].body.contains("recommended Acme"), thread.messages[0].body)
        XCTAssertTrue(thread.latest.body.hasPrefix("Thanks, Maryna!"), thread.latest.body)
        model.name = ""
        model.company = ""
        XCTAssertTrue(model.demoThread.messages[0].body.hasPrefix("Hi there,"))
        XCTAssertTrue(model.demoThread.messages[0].body.contains("recommended you"))
    }

    /// A tone chip only chooses until there is a reply; then each new tone writes it again.
    func testToneChipsChooseThenRedraft() async {
        let model = makeModel()
        XCTAssertEqual(model.demo.tone, .friendly)
        await model.selectDemoTone(.formal)
        XCTAssertEqual(model.demo.tone, .formal)
        XCTAssertTrue(demoCalls.isEmpty, "no draft before Draft a reply")
        await model.runDemo()
        XCTAssertEqual(demoCalls.map(\.2), [.formal])
        XCTAssertTrue(model.demo.output?.contains("Kind regards,") == true, model.demo.output ?? "")
        await model.selectDemoTone(.concise)
        XCTAssertEqual(demoCalls.map(\.2), [.formal, .concise], "a new tone after a draft writes it again")
        XCTAssertTrue(model.demo.output?.contains("Best,") == true, model.demo.output ?? "")
        await model.selectDemoTone(.concise)
        XCTAssertEqual(demoCalls.count, 2, "the same tone again does nothing")
        model.select(.ownKey)
        XCTAssertNil(model.demo.reply, "another provider clears the reply")
        await model.selectDemoTone(.friendly)
        XCTAssertEqual(demoCalls.count, 2, "and a tone then only chooses again")
    }

    /// A tone chosen while a draft is still being written wins: the older answer is dropped.
    func testLaterDraftWins() async throws {
        let gate = DemoGate()
        let model = makeModel(demo: { _, _ in await gate.answer() })
        let first = Task { await model.runDemo() }
        try await gate.waitForCalls(1)
        let second = Task { await model.selectDemoTone(.formal) }
        try await gate.waitForCalls(2)
        await gate.release(call: 2, with: "Second.")
        await second.value
        XCTAssertTrue(model.demo.output?.hasPrefix("Second.") == true)
        await gate.release(call: 1, with: "First.")
        await first.value
        XCTAssertTrue(model.demo.output?.hasPrefix("Second.") == true, "the older run's late answer is dropped")
        XCTAssertFalse(model.demo.isRunning)
    }
    /// A second device joined on Add your email: the Node's profile arrives by a pull after the
    /// step loaded. Continue must not queue a name-only profile over it.
    func testPullArrivingAfterTheStepLoadedIsShownAndNotOverwritten() {
        let pulls = PassthroughSubject<Void, Never>()
        let model = makeModel(remoteProfileChanges: pulls.eraseToAnyPublisher())
        XCTAssertEqual(model.name, "Maryna Vdovenko")
        storedProfile = WriterProfile(name: "Maryna V.", jobTitle: "Founder", company: "Plainpost", companyDescription: "", updatedAt: now)
        pulls.send()
        XCTAssertEqual([model.name, model.jobTitle, model.company], ["Maryna V.", "Founder", "Plainpost"])
        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertTrue(savedProfiles.isEmpty, "the pulled profile isn't queued back over itself")
    }

    func testAppearingReloadsUntilTheUserTypes() {
        let model = makeModel()
        storedProfile = WriterProfile(name: "Sam", updatedAt: now)
        model.reloadStoredProfile()
        XCTAssertEqual(model.name, "Sam")
        model.company = "Acme"
        storedProfile = WriterProfile(name: "Other", updatedAt: now)
        model.reloadStoredProfile()
        XCTAssertEqual([model.name, model.company], ["Sam", "Acme"], "typing stops reloads")
    }

    func testUntouchedDefaultNameAloneIsNeverSaved() {
        let model = makeModel()
        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertTrue(savedProfiles.isEmpty, "only the prefilled name: nothing to sync")
        let typed = makeModel()
        typed.name = "Maryna V."
        XCTAssertTrue(typed.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertEqual(savedProfiles.map(\.name), ["Maryna V."], "a typed name is the user's")
    }

    func testOwnKeyNeedsASavedCompleteKeyToContinue() {
        let model = makeModel()
        model.select(.ownKey)
        XCTAssertFalse(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertEqual(model.ownKeyVendor, .anthropic, "the first vendor when none has a key")
        XCTAssertTrue(model.needsKey)
        XCTAssertEqual(model.saveError, "Enter your Anthropic API key, or choose another option.")
        XCTAssertNotEqual(preferences.selectedProviderID(), "anthropic", "the choice isn't saved")
        XCTAssertTrue(savedProfiles.isEmpty)
    }

    /// Anthropic and OpenAI need only a key (their preset model fills in); OpenRouter needs a
    /// model too. Continue saves the key to that vendor's store and selects it.
    func testEachVendorContinuesWithItsKey() {
        for vendor in RemoteAIVendor.allCases {
            remoteStores = Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map { ($0, InMemoryRemoteAIConfigurationStore()) })
            preferences.saveSelectedProviderID("foundation")
            let model = makeModel()
            model.select(.ownKey)
            model.selectVendor(vendor)
            XCTAssertEqual(model.providerID, vendor.providerID)
            XCTAssertEqual(model.privacyLine(.ownKey), OnboardingCopy.AI.privacyLine(.ownKey, vendor: vendor))
            model.ownKey.apiKey = "key-\(vendor.providerID)"
            if vendor.defaultModelID == nil {
                XCTAssertTrue(model.needsKey)
                XCTAssertFalse(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
                XCTAssertEqual(model.saveError, "Enter your OpenRouter API key and model, or choose another option.")
                model.ownKey.modelID = "x/y"
            }
            XCTAssertFalse(model.needsKey)
            XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
            XCTAssertEqual(preferences.selectedProviderID(), vendor.providerID)
            XCTAssertEqual(remoteStores[vendor]?.load()?.apiKey, "key-\(vendor.providerID)")
            let modelID = vendor.defaultModelID ?? "x/y"
            XCTAssertEqual(model.autoDraftsPrivacy(cap: 30),
                           "Each conversation that gets a draft is sent to \(vendor.displayName) (\(modelID)), at most 30 a day.")
        }
    }

    /// A saved vendor comes back as Your own API key with that vendor; the demo uses it.
    func testSavedVendorIsPreselectedAndWritesTheDemo() async {
        preferences.saveSelectedProviderID("openai")
        let model = makeModel(availability: .appleIntelligenceDisabled)
        XCTAssertEqual(model.choice, .ownKey)
        XCTAssertEqual(model.ownKeyVendor, .openAI)
        model.ownKey.apiKey = "k"
        await model.runDemo()
        XCTAssertEqual(demoCalls.map(\.0), ["openai"])
        XCTAssertEqual(remoteStores[.openAI]?.load()?.apiKey, "k", "the demo saves the typed key first")
        model.selectVendor(.anthropic)
        await model.runDemo()
        XCTAssertEqual(demoCalls.map(\.0), ["openai", "anthropic"])
    }

    /// The AI step's model and the added accounts belong to the app's onboarding: a page moved
    /// to another window continues with them.
    func testAnotherWindowContinuesWithTypedFieldsAndAddedAccounts() {
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { true })
        onboarding.accountAdded(AccountID("acc_new"))
        onboarding.accountAdded(AccountID("acc_new"))
        let first = onboarding.aiModel { makeModel() }
        first.company = "Acme"
        let second = onboarding.aiModel { makeModel() }
        XCTAssertTrue(first === second)
        XCTAssertEqual(second.company, "Acme")
        XCTAssertEqual(onboarding.addedAccountIDs, [AccountID("acc_new")])
    }

    /// The Mac's demo follows the scroll to stay at the top, stops at the bottom of the left
    /// column, and never moves up in the bounce above the page.
    func testPinnedDemoOffsetFollowsScrollWithinTheColumn() {
        XCTAssertEqual(OnboardingAIPage.pinnedDemoOffset(scrolled: 0, columnHeight: 900, demoHeight: 360), 0)
        XCTAssertEqual(OnboardingAIPage.pinnedDemoOffset(scrolled: -40, columnHeight: 900, demoHeight: 360), 0)
        XCTAssertEqual(OnboardingAIPage.pinnedDemoOffset(scrolled: 200, columnHeight: 900, demoHeight: 360), 200)
        XCTAssertEqual(OnboardingAIPage.pinnedDemoOffset(scrolled: 800, columnHeight: 900, demoHeight: 360), 540)
        // A demo taller than the column (a long reply beside Off's short page) never moves.
        XCTAssertEqual(OnboardingAIPage.pinnedDemoOffset(scrolled: 300, columnHeight: 300, demoHeight: 500), 0)
    }
}

/// Holds each demo draft until the test releases it.
private actor DemoGate {
    private var waiting: [Int: CheckedContinuation<String, Never>] = [:]
    private var calls = 0

    func answer() async -> String {
        calls += 1
        let call = calls
        return await withCheckedContinuation { waiting[call] = $0 }
    }

    func release(call: Int, with text: String) {
        waiting.removeValue(forKey: call)?.resume(returning: text)
    }

    func waitForCalls(_ count: Int) async throws {
        for _ in 0..<400 where waiting.count < count || calls < count {
            try await Task.sleep(for: .milliseconds(5))
        }
    }
}
