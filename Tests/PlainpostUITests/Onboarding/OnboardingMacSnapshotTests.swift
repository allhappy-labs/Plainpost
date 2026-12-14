#if os(macOS)
import AppKit
import PlainpostAccounts
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI

/// Design snapshots of the Mac's onboarding, rendered off screen to PNG (no window comes forward,
/// no screen recording), light and dark: Welcome, every Add your email state on the scripted
/// setup (`OnboardingSetupPreview`), and the pages after it. Runs only with
/// `PLAINPOST_ONBOARDING_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class OnboardingMacSnapshotTests: XCTestCase {
    private var directory: URL!
    private static let size = CGSize(width: 1_000, height: 760)

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_ONBOARDING_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_ONBOARDING_SNAPSHOT_DIR to render the Mac onboarding snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    func testSetupStates() async throws {
        for dark in [false, true] {
            for scenario in OnboardingSetupPreviewScenario.allCases {
                try await render(OnboardingSetupPreview(scenario: scenario), settle: 2.0,
                                 to: "mac-\(dark ? "dark" : "light")-setup-\(scenario.rawValue).png", dark: dark)
            }
        }
    }

    func testPages() async throws {
        for dark in [false, true] {
            for step in [OnboardingStep.welcome, .ai, .splits, .sync, .devices] {
                let suite = "onboarding-snapshot-\(UUID().uuidString)"
                let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
                defer { defaults.removePersistentDomain(forName: suite) }
                if step != .welcome { defaults.set(step.rawValue, forKey: OnboardingModel.stepKey) }
                let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { step != .welcome })
                onboarding.start()
                let view = OnboardingView(
                    model: onboarding,
                    accountSetup: AccountSetupViewModel(setup: SnapshotSetup()),
                    nodeAccountPage: nil,
                    aiSettings: .preview(),
                    aiServices: nil,
                    splits: InboxSplitsModel(),
                    notificationPermission: NotificationPermissionModel(center: SnapshotNotificationCenter(), defaults: defaults),
                    detector: SnapshotDetector()
                )
                try await render(view, settle: 1.5, to: "mac-\(dark ? "dark" : "light")-page-\(step.rawValue).png", dark: dark)
            }
        }
    }

    private func render<V: View>(_ view: V, settle: Double, to name: String, dark: Bool) async throws {
        let size = Self.size
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .background(PlainpostTokens.Palette.windowBackground)
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        let steps = Int(settle * 1000 / 25)
        for _ in 0..<steps {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        try data.write(to: directory.appendingPathComponent(name))
    }
}

private struct SnapshotSetup: AccountSetupHandling {
    func addAccount(
        _ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult { throw AccountSetupHandlingError.unsupported }

    func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult { IMAPSyncResult(syncedMessageCount: 0) }
}

private struct SnapshotDetector: ProviderDetecting {
    func route(for email: EmailAddress) async -> MailSetupRoute { .serverSettings(prefill: .guess(domain: "example.com"), note: nil) }
}

private struct SnapshotNotificationCenter: SystemNotificationCenterAdapting {
    func authorizationStatus() async -> LocalNotificationAuthorization { .notDetermined }
    func requestAuthorization() async throws -> LocalNotificationAuthorization { .notDetermined }
    func add(_ notification: PlainpostNotification) async throws {}
    func remove(identifiers: [String]) async {}
}
#endif
