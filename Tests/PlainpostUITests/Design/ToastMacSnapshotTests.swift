#if os(macOS)
import AppKit
import SwiftUI
import XCTest
import PlainpostCore
@_spi(DesignPreview) @testable import PlainpostUI

/// Design captures of every toast in the Mac's mail window (`PlainpostRootView` over the acceptance mailbox), light
/// and dark: each kind through its feature's own item (`MailSession.showSampleToast`). The window is captured from the
/// screen by a helper (`capture`), since an offscreen render drops the glass. Runs only with `PLAINPOST_TOAST_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class ToastMacSnapshotTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_TOAST_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_TOAST_SNAPSHOT_DIR to render the Mac toast snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    func testEveryToastInTheMailWindow() async throws {
        for dark in [false, true] {
            let session = MailSession.make(
                viewModel: AcceptanceMailbox.inbox(),
                viewModelProvider: { selected in await MainActor.run { AcceptanceMailbox.inbox(selectedMessageID: selected) } }
            )
            session.mailbox.setDestination(.allInboxes)
            let hosted = AcceptanceHost(PlainpostRootView(session: session, inputs: PlainpostRootView.Inputs()),
                                        size: NSSize(width: 1_200, height: 760))
            hosted.window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
            defer { hosted.close() }
            await hosted.settle(40)
            let suffix = dark ? "dark" : "light"

            for name in MailSession.sampleToastNames {
                session.showSampleToast(name)
                await hosted.settle(30)
                try await capture(hosted, name: "mac-\(name)-\(suffix)")
                session.toasts.dismiss()
                await hosted.settle(10)
            }
        }
    }

    /// Asks for the window to be captured from the screen: `<name>.request` holds its window number, and a helper
    /// with screen-recording access (`screencapture -l`) writes `<name>.png`. The test process itself may not
    /// record the screen.
    private func capture(_ hosted: AcceptanceHost, name: String) async throws {
        hosted.window.orderFrontRegardless()
        let png = directory.appendingPathComponent(name + ".png")
        try? FileManager.default.removeItem(at: png)
        try String(hosted.window.windowNumber).write(
            to: directory.appendingPathComponent(name + ".request"), atomically: true, encoding: .utf8)
        for _ in 0..<200 where !FileManager.default.fileExists(atPath: png.path) {
            try await Task.sleep(for: .milliseconds(100))
        }
        XCTAssertTrue(FileManager.default.fileExists(atPath: png.path), "no capture helper wrote \(name)")
    }
}
#endif
