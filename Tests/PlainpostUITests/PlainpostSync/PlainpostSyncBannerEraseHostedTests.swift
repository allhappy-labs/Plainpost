#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostUI
import Combine
import PlainpostAccountProtocol

/// The banner's Erase goes through the real Settings section: the dialog is what a person sees,
/// and `.confirming` must not outlive it.
@MainActor
final class PlainpostSyncBannerEraseHostedTests: XCTestCase {
    private struct Shell: View {
        @ObservedObject var open: Opened
        let sync: PlainpostSyncModel

        var body: some View {
            if open.value {
                Form { PlainpostSyncSettingsPanel(sync: sync, nodeAccounts: [], nodeFeatures: nil) }
            } else {
                Text("Mail")
            }
        }
    }

    @MainActor
    private final class Opened: ObservableObject { @Published var value = false }

    private func spin(until done: () -> Bool, _ seconds: TimeInterval = 5) {
        let end = Date().addingTimeInterval(seconds)
        while !done(), Date() < end { RunLoop.main.run(until: Date().addingTimeInterval(0.02)) }
    }

    private func buttons(in view: NSView) -> [NSButton] {
        ((view as? NSButton).map { [$0] } ?? []) + view.subviews.flatMap(buttons(in:))
    }

    func testTheBannersEraseShowsTheDialogAndCancelLeavesNothingStuck() throws {
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, platform: .macos, turnOnOffered: true)
        let opened = Opened()
        sync.openSettings = { opened.value = true }
        let host = NSHostingView(rootView: Shell(open: opened, sync: sync).frame(width: 500, height: 600))
        host.frame = NSRect(x: 0, y: 0, width: 500, height: 600)
        let window = NSWindow(contentRect: host.frame, styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.makeKeyAndOrderFront(nil)
        defer { window.sheets.forEach { window.endSheet($0) }; window.orderOut(nil) }
        host.layoutSubtreeIfNeeded()

        sync.eraseFromBanner()
        XCTAssertEqual(sync.settingsModel().erase, .confirming)
        spin { window.attachedSheet != nil }
        let sheet = try XCTUnwrap(window.attachedSheet, "the dialog appears on arriving at Settings")

        let cancel = try XCTUnwrap(sheet.contentView.flatMap { buttons(in: $0).first { $0.title == "Cancel" } })
        cancel.performClick(nil)
        spin { window.attachedSheet == nil && sync.settingsModel().erase == .idle }
        XCTAssertNil(window.attachedSheet)
        XCTAssertEqual(sync.settingsModel().erase, .idle, "Cancel leaves nothing confirming")

        // And the banner's Erase works a second time, with Settings already showing.
        sync.eraseFromBanner()
        spin { window.attachedSheet != nil }
        XCTAssertNotNil(window.attachedSheet, "the dialog appears again")

        // Settings goes away unanswered: a later visit must not open an erase nobody asked for.
        opened.value = false
        spin { sync.settingsModel().erase == .idle }
        XCTAssertEqual(sync.settingsModel().erase, .idle, "leaving Settings leaves nothing confirming")
    }
}
#endif
