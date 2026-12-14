#if os(macOS)
import AppKit
import PlainpostAI
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI

/// Design snapshots of Settings › AI with a bring-your-own-key vendor chosen, and of the
/// onboarding AI step's Your own API key card (at the top, scrolled with the demo pinned, and with
/// About your company holding the cursor), rendered off screen to PNG (no window comes forward),
/// light and dark. Runs only with `PLAINPOST_AI_SETTINGS_SNAPSHOT_DIR` set to where the
/// PNGs go.
@MainActor
final class AISettingsMacSnapshotTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_AI_SETTINGS_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_AI_SETTINGS_SNAPSHOT_DIR to render the Mac AI settings snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    private func settings(selecting vendor: RemoteAIVendor, apiKey: String = "") -> AIProviderSettingsViewModel {
        let stores = Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map {
            ($0, InMemoryRemoteAIConfigurationStore() as any RemoteAIConfigurationStoring)
        })
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, aiGenerationAvailable: true, remoteStores: stores)
        settings.selectProvider(vendor.providerID)
        settings.remote(vendor).apiKey = apiKey
        if !apiKey.isEmpty { settings.remote(vendor).save() }
        return settings
    }

    func testSettingsPageWithEachVendor() async throws {
        let translation = TranslationLanguageSettingsViewModel(options: [.init(id: "en", localizedName: "English")])
        for (vendor, key) in [(RemoteAIVendor.anthropic, ""), (.openAI, "sk-test"), (.openRouter, "")] {
            for dark in [false, true] {
                let view = SmartInboxSettingsPage(
                    settings: settings(selecting: vendor, apiKey: key), translation: translation, maintenance: .preview())
                try await render(view, size: CGSize(width: 720, height: 900),
                                 to: "ai-settings-mac-\(vendor.providerID)-\(dark ? "dark" : "light").png", dark: dark)
            }
        }
    }

    func testOnboardingOwnKeyCard() async throws {
        let model = OnboardingAIModel(settings: settings(selecting: .anthropic), services: .unavailable)
        model.select(.ownKey)
        for dark in [false, true] {
            try await render(OnboardingAIPage(model: model, onContinue: {}), size: CGSize(width: 1_000, height: 1_100),
                             to: "ai-onboarding-mac-anthropic-\(dark ? "dark" : "light").png", dark: dark)
        }
    }

    /// Scrolled to the profile in a short window: the demo stays at the top, beside the profile.
    func testOnboardingScrolledKeepsDemoPinned() async throws {
        let model = OnboardingAIModel(settings: settings(selecting: .anthropic), services: .unavailable)
        model.select(.ownKey)
        for dark in [false, true] {
            try await render(OnboardingAIPage(model: model, onContinue: {}), size: CGSize(width: 1_000, height: 640),
                             to: "ai-onboarding-mac-scrolled-\(dark ? "dark" : "light").png", dark: dark, scrollBy: 260)
        }
    }

    /// About your company with the cursor in it: the box keeps its two lines and its padding.
    func testOnboardingAboutFieldFocused() async throws {
        let model = OnboardingAIModel(settings: settings(selecting: .anthropic), services: .unavailable)
        model.select(.ownKey)
        for dark in [false, true] {
            try await render(OnboardingAIPage(model: model, onContinue: {}), size: CGSize(width: 1_000, height: 760),
                             to: "ai-onboarding-mac-about-focused-\(dark ? "dark" : "light").png", dark: dark,
                             focusing: OnboardingCopy.AI.aboutPrompt)
        }
    }

    private func render<V: View>(
        _ view: V, size: CGSize, to name: String, dark: Bool = false, focusing placeholder: String? = nil,
        scrollBy scroll: CGFloat = 0
    ) async throws {
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .background(Color(nsColor: .windowBackgroundColor))
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: placeholder == nil ? [.borderless] : [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        if placeholder != nil || scroll > 0 {
            for _ in 0..<20 {
                try await Task.sleep(for: .milliseconds(25))
                hosting.layoutSubtreeIfNeeded()
            }
        }
        if let placeholder {
            // A click, as the user gives it: the field editor comes in through the mouse.
            let field = try XCTUnwrap(Self.subview(of: NSTextField.self, in: hosting) {
                $0.placeholderString == placeholder || $0.placeholderAttributedString?.string == placeholder
            })
            window.makeKey()
            let center = field.convert(NSPoint(x: field.bounds.midX, y: field.bounds.midY), to: nil)
            for type in [NSEvent.EventType.leftMouseDown, .leftMouseUp] {
                window.sendEvent(try XCTUnwrap(NSEvent.mouseEvent(
                    with: type, location: center, modifierFlags: [], timestamp: ProcessInfo.processInfo.systemUptime,
                    windowNumber: window.windowNumber, context: nil, eventNumber: 0, clickCount: 1, pressure: 1)))
            }
            XCTAssertNotNil(field.currentEditor())
        }
        if scroll > 0 {
            let scrollView = try XCTUnwrap(Self.subview(of: NSScrollView.self, in: hosting) { _ in true })
            scrollView.contentView.scroll(to: NSPoint(x: 0, y: scroll))
            scrollView.reflectScrolledClipView(scrollView.contentView)
        }
        for _ in 0..<60 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        try data.write(to: directory.appendingPathComponent(name))
    }

    private static func subview<T: NSView>(of type: T.Type, in view: NSView, where matches: (T) -> Bool) -> T? {
        if let match = view as? T, matches(match) { return match }
        for child in view.subviews {
            if let found = subview(of: type, in: child, where: matches) { return found }
        }
        return nil
    }
}
#endif
