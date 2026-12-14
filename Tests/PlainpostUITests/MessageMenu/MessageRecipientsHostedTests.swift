#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostUI
import PlainpostCore

/// The Mac reader's header: the sender's name opens their card in the Contact pane, and "to Me"
/// under it opens the People popover (everyone on the message, the user's own address under
/// "Me"), whose rows open that person's card. Nothing folds and no rows open in the header.
@MainActor
final class MessageRecipientsHostedTests: XCTestCase {
    private typealias AX = HostedAX

    private static let message = ThreadMessageModel(
        id: "m1", sender: "Three.js Journey <contact@threejs-journey.com>", dateLabel: "Oct 23",
        body: .plainText("Black Friday"),
        to: ["oleg.olhapi@gmail.com", "Maria Chen <maria@x.example>"], cc: ["tom@x.example"]
    )

    func testNameOpensTheSendersCardAndToMeOpensThePeoplePopover() async throws {
        var opened: [ContactPaneSender] = []
        let thread = ThreadDetailModel(
            subject: "Black Friday", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: [Self.message]
        )
        let window = hostedWindow(ThreadReaderWorkspace(
            thread: thread, openComposer: {}, selectedMessageID: "m1",
            messageMenu: MessageMenuProvider(
                entries: { _ in MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 0)) },
                perform: { _, _ in }
            ),
            ownAddresses: ["oleg.olhapi@gmail.com"]
        )
        .environment(\.messagePeopleActions, MessagePeopleActions(showContact: { opened.append($0) })))
        defer { window.orderOut(nil) }
        try await settle()

        let name = try XCTUnwrap(element("conversation.message.sender"))
        XCTAssertTrue(AX.press(name))
        try await settle()
        XCTAssertEqual(opened.last, ContactPaneSender(
            messageID: "m1", address: "contact@threejs-journey.com", displayName: "Three.js Journey"
        ))
        XCTAssertNil(element("conversation.message.recipients"), "no rows open in the header")

        let summary = try XCTUnwrap(element("conversation.message.recipients-summary"))
        XCTAssertTrue(AX.texts(summary).contains { $0.contains("to Me, Maria Chen & 1 more") }, "\(AX.texts(summary))")
        XCTAssertTrue(AX.press(summary))
        var list: NSObject?
        for _ in 0..<40 where list == nil {
            try await Task.sleep(for: .milliseconds(50))
            list = element("people.list")
        }
        XCTAssertNotNil(list, "the People popover didn't open")
        for section in ["from", "to", "cc"] {
            XCTAssertNotNil(element("people.section.\(section)"), section)
        }
        let me = try XCTUnwrap(element("people.person.oleg.olhapi@gmail.com"))
        XCTAssertEqual(AX.label(me), "Me, oleg.olhapi@gmail.com", "the own address shows under Me")
        let maria = try XCTUnwrap(element("people.person.maria@x.example"))
        XCTAssertTrue(AX.press(maria))
        try await settle()
        XCTAssertEqual(opened.last, ContactPaneSender(
            messageID: "m1", address: "maria@x.example", displayName: "Maria Chen", isMessageSender: false
        ))
        XCTAssertNil(element("people.list"), "a row closes the popover")
    }

    /// Renders for the design loop, light and dark: the reader with the People popover open on
    /// "to …" (the popover's window drawn where it sits), and the Contact pane for a person
    /// picked there and for the user's own address. Runs only with `PLAINPOST_READER_SNAPSHOT_DIR`.
    func testRenderPeopleSnapshots() async throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_READER_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_READER_SNAPSHOT_DIR to render the People snapshots.")
        }
        let directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let message = ThreadMessageModel(
            id: "m1", sender: "contact@threejs-journey.com", senderDisplayName: "Three.js Journey",
            replyTo: "bruno.simon@threejs-journey.com", dateLabel: "Today 09:12", body: .plainText(
                "Hi there,\n\nBlack Friday is here: the whole Three.js Journey course is half price until Monday."
            ),
            to: ["work.address.for.newsletters@olhapi.example", "Maria Chen <maria.chen@northwind.example>", "tom@okafor.example"],
            cc: ["very.long.mailbox.name.for.wrapping@studio-north-wind-collective.example"]
        )
        let thread = ThreadDetailModel(
            subject: "Black Friday and a fresh Three.js course", participants: [], summaryStatus: "", actionItems: [],
            availableActions: [], messages: [message]
        )
        let own: Set<String> = ["work.address.for.newsletters@olhapi.example"]
        for dark in [false, true] {
            let mode = dark ? "dark" : "light"
            NSApplication.shared.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
            defer { NSApplication.shared.appearance = nil }
            let window = hostedWindow(
                ThreadReaderWorkspace(
                    thread: thread, openComposer: {}, selectedMessageID: "m1",
                    messageMenu: MessageMenuProvider(
                        entries: { _ in MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2)) },
                        perform: { _, _ in }
                    ),
                    ownAddresses: own
                )
                .environment(\.messagePeopleActions, MessagePeopleActions(showContact: { _ in }))
                .background(PlainpostTokens.Palette.canvas),
                size: NSSize(width: 1_000, height: 620)
            )
            window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
            defer { window.orderOut(nil) }
            try await settle()
            try await snapshot(window, to: directory.appendingPathComponent("mac-reader-header-\(mode).png"))
            let summary = try XCTUnwrap(element("conversation.message.recipients-summary"))
            XCTAssertTrue(AX.press(summary))
            var popover: NSWindow?
            for _ in 0..<40 where popover == nil {
                try await Task.sleep(for: .milliseconds(50))
                popover = NSApplication.shared.windows.first { $0 !== window && $0.isVisible && String(describing: type(of: $0)).contains("Popover") }
            }
            try await Task.sleep(for: .milliseconds(400))
            let recipients = MessageRecipients(message: message, ownAddresses: own)
            // The popover's glass isn't drawn offscreen: its list (the same view) goes where the popover sits, on the
            // window's background.
            let shownPopover = try XCTUnwrap(popover)
            let list = hostedWindow(
                MessagePeopleList(recipients: recipients).background(Color(nsColor: .windowBackgroundColor)),
                size: shownPopover.contentView?.bounds.size ?? shownPopover.frame.size
            )
            list.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
            try await settle()
            try await snapshot(window, popover: shownPopover, popoverContent: list.contentView,
                               to: directory.appendingPathComponent("mac-people-popover-\(mode).png"))
            list.orderOut(nil)
            popover?.orderOut(nil)

            for (name, person) in [("maria", recipients.rows[2].people[1]), ("me", recipients.rows[2].people[0])] {
                let contact = recipients.contact(person)
                let pane = ContactPaneModel(
                    card: MailContactCard(name: contact.displayName, addresses: [contact.normalizedAddress],
                                          organization: nil, jobTitle: nil, phoneNumbers: []),
                    activity: .empty, senderMuted: false, canUnsubscribe: contact.offersUnsubscribe, isOwn: contact.isOwn
                )
                var actions = ContactPaneActions()
                if contact.ruleAddress != nil { actions.toggleMuteSender = {} }
                let paneWindow = hostedWindow(
                    ContactPanelCard(pane: pane, actions: actions)
                        .frame(width: 320, height: 420)
                        .background(PlainpostTokens.Palette.canvas),
                    size: NSSize(width: 320, height: 420)
                )
                paneWindow.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
                try await settle()
                try await snapshot(paneWindow, to: directory.appendingPathComponent("mac-contact-pane-\(name)-\(mode).png"))
                paneWindow.orderOut(nil)
            }
        }
    }

    /// The window's content as a PNG; with `popover`, its window drawn over where it sits.
    private func snapshot(
        _ window: NSWindow, popover: NSWindow? = nil, popoverContent: NSView? = nil, to url: URL
    ) async throws {
        let content = try XCTUnwrap(window.contentView)
        for _ in 0..<20 {
            try await Task.sleep(for: .milliseconds(25))
            content.layoutSubtreeIfNeeded()
        }
        let image = NSImage(size: content.bounds.size)
        image.lockFocus()
        func draw(_ view: NSView, at origin: NSPoint) throws {
            let bitmap = try XCTUnwrap(view.bitmapImageRepForCachingDisplay(in: view.bounds))
            view.cacheDisplay(in: view.bounds, to: bitmap)
            bitmap.draw(in: NSRect(origin: origin, size: view.bounds.size))
        }
        try draw(content, at: .zero)
        if let popover, let popoverContent = popoverContent ?? popover.contentView {
            let origin = NSPoint(x: popover.frame.minX - window.frame.minX, y: popover.frame.minY - window.frame.minY)
            try draw(popoverContent, at: origin)
            let path = NSBezierPath(roundedRect: NSRect(origin: origin, size: popoverContent.bounds.size), xRadius: 12, yRadius: 12)
            NSColor.gray.withAlphaComponent(0.5).setStroke()
            path.stroke()
        }
        image.unlockFocus()
        let tiff = try XCTUnwrap(image.tiffRepresentation)
        let png = try XCTUnwrap(NSBitmapImageRep(data: tiff)?.representation(using: .png, properties: [:]))
        try png.write(to: url)
        print("snapshot: \(url.path)")
    }

    /// Every window's elements: the popover is a window of its own.
    private func element(_ identifier: String) -> NSObject? {
        for window in NSApplication.shared.windows where window.isVisible {
            if let found = AX.elements(window).first(where: { AX.identifier($0) == identifier }) { return found }
        }
        return nil
    }

    private func hostedWindow<V: View>(_ view: V, size: NSSize = NSSize(width: 1_000, height: 900)) -> NSWindow {
        // SwiftUI publishes its hosted AX tree only for assistive clients.
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"),
            with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let host = NSHostingView(rootView: view)
        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.titled], backing: .buffered, defer: false
        )
        window.contentView = host
        window.makeKeyAndOrderFront(nil)
        host.frame = NSRect(origin: .zero, size: size)
        host.layoutSubtreeIfNeeded()
        return window
    }

    private func settle() async throws {
        for _ in 0..<10 { try await Task.sleep(for: .milliseconds(20)) }
    }
}
#endif
