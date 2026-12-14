import Foundation
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class AutoDraftsSettingsSectionTests: XCTestCase {
    private var suite = ""
    private var defaults: UserDefaults!

    override func setUp() {
        super.setUp()
        suite = "auto-draft-section-\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suite)
    }

    override func tearDown() {
        defaults.removePersistentDomain(forName: suite)
        super.tearDown()
    }

    func testSettingsPrivacyLineNamesProvider() {
        XCTAssertEqual(AutoDraftsCopy.privacyLine(providerID: "foundation", modelID: "", cap: 30, device: "Mac"),
                       "Drafts are written on this Mac. Your mail doesn't leave it.")
        XCTAssertEqual(AutoDraftsCopy.privacyLine(providerID: "openrouter", modelID: "vendor/model", cap: 12),
                       "Each conversation that gets a draft is sent to OpenRouter (vendor/model), at most 12 a day.")
        XCTAssertEqual(AutoDraftsCopy.privacyLine(providerID: "anthropic", modelID: "claude-opus-5-5", cap: 30),
                       "Each conversation that gets a draft is sent to Anthropic (claude-opus-5-5), at most 30 a day.")
        XCTAssertEqual(AutoDraftsCopy.privacyLine(providerID: "openai", modelID: "", cap: 5),
                       "Each conversation that gets a draft is sent to OpenAI, at most 5 a day.")
    }

    /// The iPhone writes its own drafts, and says so.
    func testPrivacyLineNamesTheDevice() {
        XCTAssertEqual(AutoDraftsCopy.privacyLine(providerID: "foundation", modelID: "", cap: 30, device: "iPhone"),
                       "Drafts are written on this iPhone. Your mail doesn't leave it.")
    }

    func testCapRowOnlyForPaid() {
        XCTAssertTrue(AIProviderSelection.isPaid("openrouter"))
        XCTAssertFalse(AIProviderSelection.isPaid("foundation"))
        let model = AutoDraftSettingsModel(defaults: defaults, usedToday: { 12 }, didChange: {})
        XCTAssertEqual(model.usageLine, "12 of 30 used today")
        model.setDailyCap(500)
        XCTAssertEqual(model.dailyCap, 200)
        XCTAssertEqual(AutoDraftSettings.load(from: defaults).dailyCap, 200)
    }

    func testDisabledWhenAIOff() {
        XCTAssertEqual(AutoDraftsCopy.turnOnAI, "Turn on AI to use Auto Drafts")
        var changes = 0
        let model = AutoDraftSettingsModel(defaults: defaults, usedToday: { 0 }, didChange: { changes += 1 })
        XCTAssertFalse(model.isEnabled, "off by default")
        model.setEnabled(true)
        model.setEnabled(true)
        XCTAssertEqual(changes, 1)
        XCTAssertTrue(AutoDraftSettings.load(from: defaults).isEnabled)
    }

    func testOnboardingToggleSavesSetting() {
        let settings = AIProviderSettingsViewModel.production(
            preferenceStore: UserDefaultsAIProviderPreferenceStore(defaults: defaults), remoteStores: [:]
        )
        settings.autoDrafts = AutoDraftSettingsModel(defaults: defaults, usedToday: { 0 }, didChange: {})
        let model = OnboardingAIModel(settings: settings, services: .init(
            foundationAvailability: { .available }, loadProfile: { nil }, saveProfile: { _ in },
            draftDemo: { _, _, _ in "" }, defaultName: { "Me" }
        ))
        model.autoDraftsOn = true
        XCTAssertFalse(AutoDraftSettings.load(from: defaults).isEnabled, "saved on Continue")
        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertTrue(AutoDraftSettings.load(from: defaults).isEnabled)

        model.select(.off)
        XCTAssertTrue(model.confirm(addedAccountIDs: [], renameAccount: { _, _ in }))
        XCTAssertFalse(AutoDraftSettings.load(from: defaults).isEnabled, "not with AI off")
    }

    func testSettingsFooterSaysWhyItsOffOrWhoReadsAndTodaysCount() {
        XCTAssertEqual(AutoDraftsCopy.settingsFooter(isAIOff: true, privacyLine: "x", usageLine: "1 of 30 used today"),
                       "Turn on AI to use Auto Drafts.")
        XCTAssertEqual(AutoDraftsCopy.settingsFooter(isAIOff: false, privacyLine: "Sent to OpenAI, at most 30 a day.",
                                                     usageLine: "3 of 30 used today"),
                       "Sent to OpenAI, at most 30 a day. 3 of 30 used today.")
        XCTAssertEqual(AutoDraftsCopy.settingsFooter(isAIOff: false, privacyLine: "Written on this Mac.", usageLine: nil),
                       "Written on this Mac.")
    }
}
