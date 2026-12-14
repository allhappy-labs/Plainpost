#if os(macOS)
import AppKit
import PlainpostCore
import SwiftUI
@testable import PlainpostUI
import XCTest

/// Settings › General on the Mac (spec §6.2): Appearance, Show shortcut hints, After marking
/// Done, Open at Login, the default mail app and Replay the tour.
@MainActor
final class GeneralSettingsPageTests: XCTestCase {
    func testGeneralHasAppearanceHintsAfterDoneLoginDefaultMailReplay() async throws {
        let suite = "GeneralSettingsPageTests-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let loginItem = PlainpostLoginItemModel(
            registrar: PlainpostLoginItemRegistrar(
                appBundleURL: FileManager.default.temporaryDirectory.appendingPathComponent("NoSuch.app"),
                register: {}, unregister: {}, status: { .disabled }
            ),
            defaults: defaults,
            openLoginItemsSettings: {}
        )
        let host = AcceptanceHost(
            GeneralSettingsPage()
                .environment(\.plainpostLoginItemModel, loginItem)
                .environment(\.replayTour, {}),
            size: NSSize(width: 720, height: 900)
        )
        defer { host.close() }
        let ids = ["settings.general.appearance", "settings.general.hints", "settings.general.afterDone",
                   "settings.general.openAtLogin", "settings.general.replayTour"]
        let found = await host.waitFor { elements in
            ids.allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        let texts = host.allTexts()
        XCTAssertTrue(texts.contains(OnboardingCopy.Devices.defaultMailTitle), texts.description)
        // Top to bottom: Appearance, hints, After marking Done, Open at Login, Replay the tour.
        // Accessibility frames are in screen coordinates, so y grows upwards.
        let tops = try ids.map { try host.frame(identifier: $0).minY }
        XCTAssertEqual(tops, tops.sorted(by: >), "General's rows are out of order: \(zip(ids, tops).map { "\($0) \($1)" })")
    }

    func testAppearanceApplies() {
        XCTAssertEqual(AppearancePreference.storageKey, "Plainpost.appearance")
        XCTAssertEqual(AppearancePreference.allCases, [.system, .light, .dark])
        XCTAssertEqual(AppearancePreference.allCases.map(\.title), ["System", "Light", "Dark"])
        XCTAssertNil(AppearancePreference.system.appearance)
        XCTAssertEqual(AppearancePreference.light.appearance?.name, .aqua)
        XCTAssertEqual(AppearancePreference.dark.appearance?.name, .darkAqua)

        let application = NSApplication.shared
        let before = application.appearance
        defer { application.appearance = before }
        AppearancePreference.dark.apply(to: application)
        XCTAssertEqual(application.appearance?.name, .darkAqua)
        AppearancePreference.system.apply(to: application)
        XCTAssertNil(application.appearance)
        // An unknown stored value reads as System.
        XCTAssertEqual(AppearancePreference(storedValue: "sepia"), .system)
        XCTAssertEqual(AppearancePreference(storedValue: "dark"), .dark)
    }
}

#endif
