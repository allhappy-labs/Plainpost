#if os(macOS)
import AppKit
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI
import PlainpostDB

/// The Mac inline reply's ↩ ▾, the iPhone card's `ReplyModeMenu`: it opens on Reply, Reply All
/// and Forward (the current mode shown, not offered), and choosing Reply All switches the reply.
@MainActor
final class ReplyModeMenuMacTests: XCTestCase {
    func testTheInlineReplysMenuOffersTheModesAndSwitchesToReplyAll() async throws {
        let composer = ComposerViewModel.preview()
        let recorder = ModeRecorder()
        let host = AcceptanceHost(
            InlineReplyHost(composer: composer, recorder: recorder),
            size: NSSize(width: 760, height: 520)
        )
        defer { host.close() }
        let found = await host.waitFor(seconds: 8) { elements in
            elements.contains { HostedAX.identifier($0) == "compose.card.mode" }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))

        let first = await openMenu(in: host, choosing: "Reply All")
        XCTAssertEqual(first.titles, ["Reply", "Reply All", "Forward"], "\(first.titles)")
        XCTAssertEqual(first.enabled, [false, true, true], "the mode it's in isn't offered")
        XCTAssertTrue(first.chosen)
        _ = await host.waitFor(seconds: 4) { _ in recorder.chosen == [.replyAll] }
        XCTAssertEqual(recorder.chosen, [.replyAll])

        // SwiftUI's menu button exposes its identifier but not its label: the mode it shows is
        // read from what it no longer offers.
        let second = await openMenu(in: host, choosing: nil)
        XCTAssertEqual(second.enabled, [true, false, true], "now Reply All is the one shown, not offered")
    }

    private func menuButton(in host: AcceptanceHost) -> NSObject? {
        host.elements(in: host.window).first { HostedAX.identifier($0) == "compose.card.mode" }
    }

    /// Opens ↩ ▾ and, while its menu tracks (SwiftUI builds it only then), records its items and
    /// performs `title`'s, then ends tracking.
    private func openMenu(in host: AcceptanceHost, choosing title: String?) async -> (titles: [String], enabled: [Bool], chosen: Bool) {
        final class Tracking: @unchecked Sendable { var titles: [String] = []; var enabled: [Bool] = []; var chosen = false }
        let tracking = Tracking()
        let observer = NotificationCenter.default.addObserver(forName: NSMenu.didBeginTrackingNotification, object: nil, queue: nil) { note in
            guard let menu = note.object as? NSMenu else { return }
            CFRunLoopPerformBlock(CFRunLoopGetMain(), CFRunLoopMode.commonModes.rawValue) {
                let items = menu.items.filter { !$0.isSeparatorItem }
                tracking.titles = items.map(\.title)
                tracking.enabled = items.map(\.isEnabled)
                menu.cancelTrackingWithoutAnimation()
                if let title, let index = menu.items.firstIndex(where: { $0.title == title }) {
                    menu.performActionForItem(at: index)
                    tracking.chosen = true
                }
            }
            CFRunLoopWakeUp(CFRunLoopGetMain())
        }
        defer { NotificationCenter.default.removeObserver(observer) }
        if let popup = host.views(in: host.hostingView).compactMap({ $0 as? NSPopUpButton })
            .first(where: { $0.accessibilityIdentifier() == "compose.card.mode" }) {
            popup.performClick(nil)
        } else if let button = menuButton(in: host) {
            _ = HostedAX.press(button)
        }
        for _ in 0..<100 where tracking.titles.isEmpty { await host.settle(1) }
        await host.settle(10)
        return (tracking.titles, tracking.enabled, tracking.chosen)
    }
}

@MainActor
private final class ModeRecorder {
    var chosen: [ComposeCoordinator.ReplyMode] = []
}

/// An inline reply whose ↩ ▾ switches a mode held here, as `ComposeCoordinator.switchCard` does.
private struct InlineReplyHost: View {
    let composer: ComposerViewModel
    let recorder: ModeRecorder
    @State private var mode: ComposeCoordinator.ReplyMode = .reply

    var body: some View {
        ComposeSurface(
            composer: composer, aiMenu: nil,
            suggestions: RecipientSuggestionProvider(contacts: nil, history: { .empty }),
            style: .inline, close: {}, popOut: {},
            replyModes: ReplyModeControls(
                mode: mode, modes: ComposeCoordinator.ReplyMode.offered(offersReplyAll: true),
                switchMode: { next in
                    recorder.chosen.append(next)
                    mode = next
                }
            )
        )
        .frame(width: 760, height: 520)
    }
}
#endif
