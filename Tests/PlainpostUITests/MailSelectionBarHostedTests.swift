#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

/// The selection bar in a hosted window: "Clear Esc" keeps its full width, and a narrow strip
/// drops the action titles before it truncates anything.
@MainActor
final class MailSelectionBarHostedTests: XCTestCase {
    typealias AX = HostedAX

    private func clearButtonWidth(barWidth: CGFloat) async throws -> CGFloat {
        // SwiftUI publishes its hosted AX tree only for assistive clients.
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"),
            with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let bar = MailSelectionBar(
            model: MailSelectionBarModel(count: 12, allStarred: false),
            perform: { _ in }, clear: {}
        )
        let height = PlainpostTokens.Shell.hintStripHeight
        let host = NSHostingView(rootView: bar.frame(width: barWidth, height: height))
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: barWidth, height: height),
                              styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.orderFront(nil)
        host.layoutSubtreeIfNeeded()
        defer { window.close() }
        for _ in 0..<10 { try await Task.sleep(for: .milliseconds(20)) }

        let elements = AX.elements(window)
        let clear = try XCTUnwrap(
            elements.first { AX.identifier($0) == MailSelectionAction.cancelIdentifier },
            "\(elements.compactMap(AX.identifier))"
        )
        return try XCTUnwrap(Self.frame(clear)).width
    }

    private static func frame(_ object: NSObject) -> NSRect? {
        if let element = object as? any NSAccessibilityProtocol { return element.accessibilityFrame() }
        let selector = NSSelectorFromString("accessibilityFrame")
        guard object.responds(to: selector) else { return nil }
        typealias Getter = @convention(c) (NSObject, Selector) -> NSRect
        return unsafeBitCast(object.method(for: selector), to: Getter.self)(object, selector)
    }

    /// The width "Clear Esc" needs on its own.
    private var clearIdealWidth: CGFloat {
        NSHostingView(rootView: MailSelectionBar.clearLabel.font(.system(size: 11))).fittingSize.width
    }

    func testClearIsNotTruncatedAt1000Points() async throws {
        let width = try await clearButtonWidth(barWidth: 1_000)
        XCTAssertGreaterThanOrEqual(width, clearIdealWidth - 1, "Clear Esc keeps its full width")
    }

    func testANarrowStripKeepsClearWhole() async throws {
        let width = try await clearButtonWidth(barWidth: 420)
        XCTAssertGreaterThanOrEqual(width, clearIdealWidth - 1, "the titles go first, not Clear")
    }
}
#endif
