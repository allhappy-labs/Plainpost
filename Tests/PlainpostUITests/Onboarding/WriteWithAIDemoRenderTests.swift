#if os(macOS)
import AppKit
#else
import UIKit
#endif
import PlainpostAI
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI

/// The onboarding AI step with its Write with AI demo as each app hosts it, rendered off screen to
/// PNG, light and dark: before a draft, after one in each tone, with an empty profile, and (iPhone)
/// at a large text size. The provider is a stand-in that answers per tone.
///
/// Runs only with `PLAINPOST_WRITE_WITH_AI_RENDER_DIR` set to where the PNGs go (on the simulator,
/// `TEST_RUNNER_PLAINPOST_WRITE_WITH_AI_RENDER_DIR` through xcodebuild).
@MainActor
final class WriteWithAIDemoRenderTests: XCTestCase {
    private var directory: URL!
    #if os(macOS)
    private static let platform = "mac"
    #else
    private static let platform = "ios"
    #endif

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_WRITE_WITH_AI_RENDER_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_WRITE_WITH_AI_RENDER_DIR to render the Write with AI demo.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    func testBeforeADraft() async throws {
        try await renderBoth("before") { _ in }
    }

    func testFriendlyDraft() async throws {
        try await renderBoth("friendly") { await $0.runDemo() }
    }

    func testFormalAndBriefDrafts() async throws {
        try await renderBoth("formal") { model in
            await model.selectDemoTone(.formal)
            await model.runDemo()
        }
        try await renderBoth("brief") { model in
            await model.runDemo()
            await model.selectDemoTone(.concise)
        }
    }

    func testEmptyProfileDraft() async throws {
        try await renderBoth("empty-profile", profile: WriterProfile(updatedAt: .now)) { await $0.runDemo() }
    }

    #if os(iOS)
    func testLargeTextDraft() async throws {
        for dark in [false, true] {
            let model = makeModel(profile: Self.profile)
            await model.runDemo()
            try await render(model, name: "large-text", dark: dark, typeSize: .accessibility2)
        }
    }
    #endif

    // MARK: Fixture

    static let profile = WriterProfile(
        name: "Maryna Vdovenko", jobTitle: "Creative Director", company: "Fern & Field",
        companyDescription: "We design brands for small food businesses.", updatedAt: .now
    )

    /// What a model might answer, per tone; the friendly one names the company.
    static func answer(_ tone: DraftTone, profile: WriterProfile) -> String {
        let company = profile.company.isEmpty ? "us" : profile.company
        switch tone {
        case .formal:
            return "Dear Dana,\n\nThank you for the details. We have availability in April and would be pleased to prepare a rough quote for the landing page, launch emails and social posts.\n\nI am available for a call on Thursday afternoon. Please let me know a time that suits you.\n\nKind regards,\n[Your Name]"
        case .concise:
            return "Hi Dana,\n\nApril works. I'll send a rough quote after we talk. Thursday at 2 pm?"
        case .friendly, .neutral:
            return "Hi Dana,\n\nThanks so much, and I'm glad Priya sent you to \(company)! April works well for us, and I'd be happy to put together a rough quote for the landing page, launch emails and social posts.\n\nThursday afternoon is perfect for a call. Would 2 pm suit you?"
        }
    }

    private func makeModel(profile: WriterProfile) -> OnboardingAIModel {
        let stores = Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map {
            ($0, InMemoryRemoteAIConfigurationStore() as any RemoteAIConfigurationStoring)
        })
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, aiGenerationAvailable: true, remoteStores: stores)
        return OnboardingAIModel(settings: settings, services: .init(
            foundationAvailability: { .available },
            loadProfile: { profile },
            saveProfile: { _ in },
            draftDemo: { _, profile, tone in Self.answer(tone, profile: profile) },
            defaultName: { "" },
            now: { Date(timeIntervalSince1970: 1_800_000_000) }
        ))
    }

    private func renderBoth(
        _ name: String, profile: WriterProfile = profile, prepare: (OnboardingAIModel) async -> Void
    ) async throws {
        for dark in [false, true] {
            let model = makeModel(profile: profile)
            await prepare(model)
            try await render(model, name: name, dark: dark)
        }
    }

    #if os(macOS)
    private func render(_ model: OnboardingAIModel, name: String, dark: Bool) async throws {
        let size = CGSize(width: 1_000, height: 780)
        let appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        let hosting = NSHostingView(rootView: OnboardingAIPage(model: model, onContinue: {})
            .frame(width: size.width, height: size.height)
            .background(Color(nsColor: .windowBackgroundColor))
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.appearance = appearance
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = appearance
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        for _ in 0..<40 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        try data.write(to: directory.appendingPathComponent("\(Self.platform)-\(name)-\(dark ? "dark" : "light").png"))
    }
    #else
    private func render(_ model: OnboardingAIModel, name: String, dark: Bool, typeSize: DynamicTypeSize = .large) async throws {
        let width: CGFloat = 393
        var height: CGFloat = 852
        let scene = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first
        let window = scene.map { UIWindow(windowScene: $0) } ?? UIWindow()
        window.overrideUserInterfaceStyle = dark ? .dark : .light
        window.frame = CGRect(x: 0, y: 0, width: width, height: height)
        let host = UIHostingController(rootView: OnboardingAIPage(model: model, onContinue: {})
            .background(PlainpostTokens.Palette.canvas)
            .environment(\.dynamicTypeSize, typeSize))
        window.rootViewController = host
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        try await settle(host.view)
        // Grow the window until the page's scroll view holds its whole content.
        for _ in 0..<4 {
            let overflow = Self.scrollViews(in: host.view).map { scroll in
                scroll.contentSize.height - (scroll.bounds.height - scroll.adjustedContentInset.top - scroll.adjustedContentInset.bottom)
            }.max() ?? 0
            guard overflow > 1, height < 8_000 else { break }
            height = min(8_000, height + overflow.rounded(.up))
            window.frame = CGRect(x: 0, y: 0, width: width, height: height)
            host.view.frame = window.bounds
            try await settle(host.view)
        }
        let bounds = host.view.bounds
        let format = UIGraphicsImageRendererFormat()
        format.scale = 2
        let png = UIGraphicsImageRenderer(bounds: bounds, format: format).pngData { context in
            if !host.view.drawHierarchy(in: bounds, afterScreenUpdates: true) {
                host.view.layer.render(in: context.cgContext)
            }
        }
        XCTAssertGreaterThan(png.count, 10_000, "an empty capture")
        try png.write(to: directory.appendingPathComponent("\(Self.platform)-\(name)-\(dark ? "dark" : "light").png"))
    }

    private func settle(_ view: UIView) async throws {
        for _ in 0..<20 {
            try await Task.sleep(for: .milliseconds(25))
            view.setNeedsLayout()
            view.layoutIfNeeded()
        }
    }

    private static func scrollViews(in view: UIView) -> [UIScrollView] {
        ((view as? UIScrollView).map { [$0] } ?? []) + view.subviews.flatMap { scrollViews(in: $0) }
    }
    #endif
}
