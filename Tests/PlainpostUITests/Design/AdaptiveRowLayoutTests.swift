@testable import PlainpostUI
import SwiftUI
import XCTest
#if os(macOS)
import AppKit
#else
import UIKit
#endif

/// `ValueActionRow` and `ActionButtonRow` keep one line only while everything in it fits whole,
/// and stack otherwise: the iPhone's address chip with a long address, the Mac's wide column.
@MainActor
final class AdaptiveRowLayoutTests: XCTestCase {
    private static let address = "oleg.olhapi.vdovenko.long.address@gmail.com"

    private func size(_ view: some View, width: CGFloat) -> CGSize {
        #if os(macOS)
        let host = NSHostingController(rootView: view)
        return host.sizeThatFits(in: CGSize(width: width, height: 10_000))
        #else
        let host = UIHostingController(rootView: view)
        return host.sizeThatFits(in: CGSize(width: width, height: 10_000))
        #endif
    }

    private func chip(_ value: String, typeSize: DynamicTypeSize = .large) -> some View {
        ValueActionRow {
            Text(value).font(.body).identifierWrapping()
        } action: {
            Button("Change") {}.buttonStyle(.plainpost(.link, size: .inline)).font(.callout)
        }
        .dynamicTypeSize(typeSize)
    }

    private func oneLineHeight(typeSize: DynamicTypeSize = .large) -> CGFloat {
        size(Text("Ag").font(.body).dynamicTypeSize(typeSize), width: 1_000).height
    }

    func testValueAndActionShareALineWhereBothFit() {
        let height = size(chip("me@example.com"), width: 360).height
        XCTAssertLessThan(height, oneLineHeight() * 1.6, "a short address and Change on one line: \(height)")
    }

    func testALongValueTakesTheWidthAndTheActionGoesUnderIt() {
        let narrow = size(chip(Self.address), width: 300).height
        XCTAssertGreaterThan(narrow, oneLineHeight() * 1.6, "stacked under the address: \(narrow)")
        // The same row in a Mac-wide column keeps one line.
        let wide = size(chip(Self.address), width: 900).height
        XCTAssertLessThan(wide, oneLineHeight() * 1.6, "one line where it fits: \(wide)")
    }

    func testStackedValueWrapsRatherThanTruncating() {
        // Narrower than the address alone: stacked, it wraps onto more lines than value + action.
        let veryNarrow = size(chip(Self.address), width: 160).height
        XCTAssertGreaterThan(veryNarrow, oneLineHeight() * 2.6, "the address wraps whole: \(veryNarrow)")
    }

    #if os(iOS)
    func testLargeTextStacksARowThatFitsAtTheDefaultSize() {
        let value = "reader@example.test"
        XCTAssertLessThan(size(chip(value), width: 340).height, oneLineHeight() * 1.6)
        let large = size(chip(value, typeSize: .accessibility3), width: 340).height
        XCTAssertGreaterThan(large, oneLineHeight(typeSize: .accessibility3) * 1.6, "stacked at AX L: \(large)")
    }
    #endif

    /// A notice's message wraps beside its button where it keeps a readable measure (an iPad), and
    /// goes over the button where it wouldn't (a phone).
    func testProseValueWrapsBesideTheActionOnlyWithRoomToSpare() {
        let message = "Google needs you to sign in again before this account can sync. Your mail stays on this device."
        func row() -> some View {
            ValueActionRow(valueMinWidth: 280) {
                Text(message).fixedSize(horizontal: false, vertical: true)
            } action: {
                Button("Sign In Again") {}.buttonStyle(.plainpost(.primary, size: .small))
            }
        }
        let wideText = size(Text(message).fixedSize(horizontal: false, vertical: true), width: 820 - 160).height
        let buttonHeight = size(Button("Sign In Again") {}.buttonStyle(.plainpost(.primary, size: .small)), width: 400).height
        XCTAssertLessThan(size(row(), width: 820).height, max(wideText, buttonHeight) + 1, "beside the button on a wide row")
        XCTAssertGreaterThan(size(row(), width: 330).height,
                             size(Text(message).fixedSize(horizontal: false, vertical: true), width: 330).height + buttonHeight - 1,
                             "under the message on a phone")
    }

    /// A button group as a regular-width column shows it (the Mac, an iPad).
    private func buttons(_ secondary: String, _ primary: String) -> some View {
        ActionButtonRow {
            Button(secondary) {}.buttonStyle(.plainpost(.secondary, size: .large))
        } primary: {
            Button(primary) {}.buttonStyle(.plainpost(.primary, size: .large))
        }
        #if os(iOS)
        .environment(\.horizontalSizeClass, .regular)
        #endif
    }

    func testIdentifierBreakPointsKeepTheLineHeightAndWidth() {
        for font in [Font.body, .headline, .footnote] {
            let plain = size(Text(verbatim: "notifications@mail.example.com").font(font), width: 1_000)
            let breakable = size(Text(identifier: "notifications@mail.example.com").font(font), width: 1_000)
            XCTAssertEqual(breakable.height, plain.height, accuracy: 0.5)
            XCTAssertEqual(breakable.width, plain.width, accuracy: 0.5)
        }
    }

    func testButtonsStayBesideEachOtherWhereTheyFit() {
        let one = size(Button("Continue") {}.buttonStyle(.plainpost(.primary, size: .large)), width: 400).height
        XCTAssertLessThan(size(buttons("Not now", "Continue"), width: 400).height, one * 1.5)
    }

    func testButtonsStackRatherThanWrap() {
        let one = size(Button("Continue") {}.buttonStyle(.plainpost(.primary, size: .large)), width: 400).height
        let row = size(buttons("Add Another Account", "Turn on Plainpost Sync"), width: 300).height
        XCTAssertGreaterThan(row, one * 1.8, "one under another: \(row)")
    }

    #if os(iOS)
    /// An iPhone never puts a group of buttons side by side: the primary first, the destructive
    /// one last and set apart, each the full width, even where they would fit.
    func testAnIPhoneStacksEveryButtonGroupFullWidth() {
        let one = size(Button("Save") {}.buttonStyle(.plainpost(.primary, size: .large)), width: 400).height
        let group = ActionButtonRow {
            Button("Cancel") {}.buttonStyle(.plainpost(.secondary, size: .large))
        } primary: {
            Button("Save") {}.buttonStyle(.plainpost(.primary, size: .large))
        } destructive: {
            Button("Delete", role: .destructive) {}.buttonStyle(.plainpost(.destructive, size: .large))
        }
        .environment(\.horizontalSizeClass, .compact)
        let height = size(group, width: 400).height
        XCTAssertGreaterThanOrEqual(height, one * 3 + PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.l - 1,
                                    "three rows, Delete set apart: \(height)")
        // Each button takes the width it's offered there.
        let filled = size(Button("OK") {}.buttonStyle(.plainpost(.primary))
            .environment(\.plainpostButtonsFillProposedWidth, true), width: 400).width
        let natural = size(Button("OK") {}.buttonStyle(.plainpost(.primary)), width: 400).width
        XCTAssertEqual(filled, 400, accuracy: 0.5)
        XCTAssertLessThan(natural, 120)
    }

    /// A group with no primary (Add a Device's Share… and Copy Link) stacks full width too.
    func testAnIPhoneStacksAGroupOfSecondaryButtonsFullWidth() {
        let one = size(Button("Copy Link") {}.buttonStyle(.plainpost(.secondary)), width: 400).height
        let group = ActionButtonRow {
            Button("Share…") {}.buttonStyle(.plainpost(.secondary))
            Button("Copy Link") {}.buttonStyle(.plainpost(.secondary))
        } primary: {
            EmptyView()
        }
        .environment(\.horizontalSizeClass, .compact)
        let stacked = size(group, width: 400)
        XCTAssertGreaterThanOrEqual(stacked.height, one * 2 + PlainpostTokens.Spacing.s - 1, "two rows: \(stacked.height)")
        XCTAssertEqual(stacked.width, 400, accuracy: 0.5)
    }

    /// One button alone keeps its own width on an iPhone.
    func testAnIPhoneKeepsALoneButtonItsOwnSize() {
        let lone = ActionButtonRow { EmptyView() } primary: {
            Button("OK") {}.buttonStyle(.plainpost(.primary))
        }
        .environment(\.horizontalSizeClass, .compact)
        XCTAssertLessThan(size(lone, width: 400).width, 400)
    }

    /// An iPhone keeps a value's line for one short action only.
    func testAnIPhoneMovesTwoActionsUnderTheValue() {
        func row(_ sizeClass: UserInterfaceSizeClass) -> some View {
            ValueActionRow {
                Text("482 913")
            } action: {
                Button("Copy") {}.buttonStyle(.plainpost(.link, size: .inline))
                Button("Share") {}.buttonStyle(.plainpost(.link, size: .inline))
            }
            .environment(\.horizontalSizeClass, sizeClass)
        }
        XCTAssertLessThan(size(row(.regular), width: 400).height, oneLineHeight() * 1.6)
        XCTAssertGreaterThan(size(row(.compact), width: 400).height, oneLineHeight() * 1.6)
    }
    #endif
}

/// An identifier wraps at its parts, never hyphenated mid-word.
final class IdentifierLineBreaksTests: XCTestCase {
    func testBreakPointsFollowTheAtSignAndPrecedeEachDot() {
        let zws = "\u{200B}"
        XCTAssertEqual(IdentifierLineBreaks.breakable("reader@example.test"), "reader@\(zws)example\(zws).test")
        XCTAssertEqual(IdentifierLineBreaks.breakable("imap.gmail.com"), "imap\(zws).gmail\(zws).com")
        XCTAssertEqual(IdentifierLineBreaks.breakable(".hidden"), ".hidden", "no break before a leading dot")
        XCTAssertEqual(IdentifierLineBreaks.breakable("Work"), "Work")
    }
}
