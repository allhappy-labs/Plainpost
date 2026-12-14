#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostUI

/// Design snapshots of the shared rows that stack on a phone (`ValueActionRow`, `ActionButtonRow`,
/// `PlainpostNotice`'s actions) as the Mac's columns show them: one line where it fits, in a
/// Settings-wide column and a narrow side panel. Rendered off screen to PNG; runs only with
/// `PLAINPOST_ADAPTIVE_ROWS_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class AdaptiveRowsMacSnapshotTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_ADAPTIVE_ROWS_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_ADAPTIVE_ROWS_SNAPSHOT_DIR to render the Mac adaptive-row snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    private var gallery: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            ValueActionRow {
                Text("oleg.olhapi.vdovenko@gmail.com").font(PlainpostTokens.Typography.headline).identifierWrapping()
            } action: {
                Button("Change") {}.buttonStyle(.plainpost(.link, size: .inline))
            }
            .padding(PlainpostTokens.Spacing.m)
            .plainpostSurface(.panel, radius: PlainpostTokens.Radius.control)
            MutedSendersSection(
                senders: [MutedSender(ruleID: "r1", address: "notifications@mail.northwind-example.com")], unmute: { _ in })
            ActionButtonRow(spreads: false) {
                EmptyView()
            } primary: {
                Button("Save Label") {}.buttonStyle(.plainpost(.primary))
                Button("Reclassify Existing") {}.buttonStyle(.plainpost(.secondary))
                Button("Delete", role: .destructive) {}.buttonStyle(.plainpost(.destructive))
            }
            ActionButtonRow {
                Button("Don't Allow") {}.buttonStyle(.plainpost(.secondary))
            } primary: {
                Button("Approve") {}.buttonStyle(.plainpost(.primary))
            }
            PlainpostNotice(.warning, message: "Sync is paused for this account.", style: .strip, actionsPlacement: .trailing) {
                Button("Resume") {}.buttonStyle(.plainpost(.secondary, size: .small))
            }
            PlainpostNotice(.info, title: "Your trial ends soon", message: "Choose a plan to keep Plainpost Sync on.",
                            style: .banner, actionsPlacement: .below) {
                Button("Renew") {}.buttonStyle(.plainpost(.secondary, size: .small))
                Button("Email Support") {}.buttonStyle(.plainpost(.secondary, size: .small))
                Button("Open Settings") {}.buttonStyle(.plainpost(.secondary, size: .small))
            }
            VerificationCodeBanner(code: "482913")
            // Compose's banners: the form kit's buttons in one row where they fit. Drawn flat, as
            // off-screen snapshots can't draw Liquid Glass.
            ComposeContextBanner(kind: .missingAttachment).environment(\.formGlassDrawsFlat, true)
            ComposeContextBanner(kind: .severalPeople(count: 4)).environment(\.formGlassDrawsFlat, true)
        }
        .padding(PlainpostTokens.Spacing.l)
    }

    func testRowsInASettingsColumnAndASidePanel() async throws {
        for width in [640.0, 300.0] {
            for dark in [false, true] {
                try await render(gallery, size: CGSize(width: width, height: 1100),
                                 to: "adaptive-rows-mac-\(Int(width))-\(dark ? "dark" : "light").png", dark: dark)
            }
        }
    }

    private func render<V: View>(_ view: V, size: CGSize, to name: String, dark: Bool = false) async throws {
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height, alignment: .top)
            .background(Color(nsColor: .windowBackgroundColor))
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
        for _ in 0..<40 {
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
#endif
