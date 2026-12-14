import SwiftUI
import XCTest
@testable import PlainpostApp

final class PlainpostMenuBarMarkTests: XCTestCase {
    /// The approved construction (option S3): the app icon's envelope in the rounded square, 1 pt lines at 18 pt.
    func testGeometryMatchesApprovedConstruction() {
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.canvasSize, 100)
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.strokeWidth, 5.6)
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.strokeWidth * 18 / PlainpostMenuBarMarkGeometry.canvasSize, 1, accuracy: 0.01)
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.outerRect, CGRect(x: 5, y: 5, width: 90, height: 90))
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.cornerRadius, 24)
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.sealCenter, CGPoint(x: 49, y: 49.5))
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.sealRadius, 5.4)
        XCTAssertEqual(PlainpostMenuBarMarkGeometry.folds, [
            [CGPoint(x: 3, y: 55), CGPoint(x: 97, y: 25)],
            [CGPoint(x: 12, y: 52), CGPoint(x: 50, y: 72), CGPoint(x: 97, y: 42)],
            [CGPoint(x: 4, y: 99), CGPoint(x: 50, y: 72), CGPoint(x: 96, y: 99)],
        ])
    }

    /// The wedge starts on the flap's fold, and its lower edges and the bottom pocket's folds meet at one V.
    func testTheFoldsMeetWhereTheEnvelopeFolds() {
        let geometry = PlainpostMenuBarMarkGeometry.self
        let wedgeStart = geometry.wedgeEdges[0]
        XCTAssertEqual(geometry.y(on: geometry.flapFold, at: wedgeStart.x), wedgeStart.y, accuracy: 0.6)
        XCTAssertEqual(geometry.wedgeEdges[1], geometry.vertex)
        XCTAssertEqual(geometry.pocketFolds[1], geometry.vertex)
    }

    /// The seal sits inside the wedge, clear of the flap's fold above it and of the V below it.
    func testTheSealSitsInsideTheWedge() {
        let geometry = PlainpostMenuBarMarkGeometry.self
        let seal = geometry.sealCenter
        let clearance = geometry.sealRadius + geometry.strokeWidth / 2
        XCTAssertGreaterThan(seal.y - geometry.y(on: geometry.flapFold, at: seal.x), clearance)
        XCTAssertGreaterThan(geometry.y(on: [geometry.wedgeEdges[0], geometry.vertex], at: seal.x) - seal.y, clearance)
    }

    @MainActor
    func testMarkRendersAtSupportedSizesInLightAndDark() {
        for colorScheme in [ColorScheme.light, .dark] {
            for size in [16.0, 18.0, 20.0, 24.0] {
                let renderer = ImageRenderer(
                    content: PlainpostMenuBarMark()
                        .frame(width: size, height: size)
                        .environment(\.colorScheme, colorScheme)
                )
                renderer.proposedSize = ProposedViewSize(width: size, height: size)
                XCTAssertNotNil(renderer.nsImage)
            }
        }
    }

    @MainActor
    func testMenuBarImageIsAnEighteenPointTemplate() {
        let image = PlainpostMenuBarMarkImage.template

        XCTAssertEqual(image.size, NSSize(width: 18, height: 18))
        XCTAssertTrue(image.isTemplate)
        XCTAssertNotNil(image.tiffRepresentation)
    }

    /// The locked icon is the mark with a lock drawn beside it (issue #53): the strip right of the mark has ink.
    @MainActor
    func testLockedMenuBarImageDrawsALockBesideTheMark() throws {
        let image = PlainpostMenuBarMarkImage.lockedTemplate

        XCTAssertEqual(image.size, NSSize(width: 27, height: 18))
        XCTAssertTrue(image.isTemplate)
        let tiff = try XCTUnwrap(image.tiffRepresentation)
        let bitmap = try XCTUnwrap(NSBitmapImageRep(data: tiff))
        if let path = ProcessInfo.processInfo.environment["PLAINPOST_MENU_BAR_MARK_PNG"] {
            try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: path))
        }
        let lockStart = bitmap.pixelsWide * 19 / 27
        var inked = 0
        for x in lockStart..<bitmap.pixelsWide {
            for y in 0..<bitmap.pixelsHigh where (bitmap.colorAt(x: x, y: y)?.alphaComponent ?? 0) > 0.5 {
                inked += 1
            }
        }
        XCTAssertGreaterThan(inked, 20, "the lock symbol did not render")
    }
}
