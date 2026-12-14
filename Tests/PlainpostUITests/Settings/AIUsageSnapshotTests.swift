import PlainpostAI
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI
#if os(macOS)
import AppKit
#endif

/// Renders Settings › AI › Usage with seeded records to PNG, light and dark, on the Mac.
/// Runs only with `PLAINPOST_AI_USAGE_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class AIUsageSnapshotTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_AI_USAGE_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_AI_USAGE_SNAPSHOT_DIR to render the AI usage snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    private func seededModel() async -> AIUsageSettingsModel {
        let now = Date()
        let store = InMemoryModelUsageStore()
        func add(_ feature: ModelFeature, _ provider: String, _ model: String, _ tokens: ModelTokenUsage?, outcome: ModelCallOutcome = .completed) async {
            await store.append(ModelUsage(at: now.addingTimeInterval(-3_600), feature: feature, dataClass: .mailContent, priority: .interactive,
                                          provider: provider, model: model, tokens: tokens, durationMilliseconds: 900, actor: .person,
                                          runID: nil, accountID: nil, billing: .byok, outcome: outcome))
        }
        for _ in 0..<14 { await add(.askMail, "anthropic", "claude-sonnet-5-5", ModelTokenUsage(inputTokens: 4_200, outputTokens: 380, cacheReadTokens: 9_000)) }
        for _ in 0..<31 { await add(.summary, "anthropic", "claude-haiku-5-5", ModelTokenUsage(inputTokens: 1_100, outputTokens: 140)) }
        for _ in 0..<6 { await add(.autoDraft, "openai", "gpt-5.5-mini", ModelTokenUsage(inputTokens: 2_000, outputTokens: 300)) }
        for _ in 0..<9 { await add(.translate, "foundation", "apple-foundation-system", nil) }
        await add(.draftReply, "openai", "gpt-5.5-mini", nil, outcome: .failed)
        let model = AIUsageSettingsModel(store: store, now: { now })
        await model.refresh()
        return model
    }

    func testUsagePage() async throws {
        let model = await seededModel()
        let empty = AIUsageSettingsModel(store: InMemoryModelUsageStore())
        await empty.refresh()
        for dark in [false, true] {
            for (name, page) in [("usage", model), ("usage-empty", empty)] {
                try await render(NavigationStack { AIUsageSettingsPage(model: page) }, name: "ai-\(name)-\(platform)-\(dark ? "dark" : "light")", dark: dark)
            }
        }
    }

    private var platform: String {
        #if os(macOS)
        "mac"
        #else
        "iphone"
        #endif
    }

    private func render<V: View>(_ view: V, name: String, dark: Bool) async throws {
        #if os(macOS)
        let size = CGSize(width: 720, height: 900)
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .background(Color(nsColor: .windowBackgroundColor))
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        for _ in 0..<60 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        try data.write(to: directory.appendingPathComponent("\(name).png"))
        #else
        // The package's test host has no window scene, so a UIWindow draws nothing: the iPhone is checked by
        // AIUsageSettingsTests (the shared presenter) and a seeded app run instead.
        throw XCTSkip("No window scene in the SwiftPM test host to render the iPhone page.")
        #endif
    }
}
