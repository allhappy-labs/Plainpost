import SwiftUI
import XCTest
@testable import PlainpostUI

/// The avatar's hue is the sender's identity in a thread: one per person, from a palette wide
/// enough that the people in a thread rarely share one.
final class MailSenderAvatarHueTests: XCTestCase {
    func testThePaletteSpreadsItsHuesRoundTheWheelWithoutViolet() {
        let hues = MailSenderIdentity.palettes.map { hue(of: $0.0) }
        XCTAssertGreaterThanOrEqual(hues.count, 8)
        for (index, first) in hues.enumerated() {
            for second in hues[(index + 1)...] {
                let distance = min(abs(first - second), 360 - abs(first - second))
                XCTAssertGreaterThanOrEqual(distance, 15, "hues \(first) and \(second) are too close to tell apart")
            }
        }
        // No violet or purple (about 250-320 degrees): the app's one accent is blue.
        XCTAssertFalse(hues.contains { (250...320).contains($0) }, "a violet hue reads as a second accent")
    }

    /// By the whole address: two people at one company were one colour when it went by domain.
    func testTheHueFollowsTheSenderNotTheDomain() {
        let company = ["priya", "sam", "ops", "legal", "it", "jira", "anna", "ben", "chris", "dana", "eli", "fay"]
            .map { MailSenderIdentity(sender: "\($0)@northwind.example").paletteIndex }
        XCTAssertGreaterThanOrEqual(Set(company).count, 6)
        // The seeded thread's two people ("P" and "S", one company) differ.
        XCTAssertNotEqual(
            MailSenderIdentity(sender: "priya@northwind.example").paletteIndex,
            MailSenderIdentity(sender: "sam@northwind.example").paletteIndex
        )
        // Stable, and blind to case.
        XCTAssertEqual(
            MailSenderIdentity(sender: "Priya@Northwind.example").paletteIndex,
            MailSenderIdentity(sender: "priya@northwind.example").paletteIndex
        )
    }

    private func hue(of color: Color) -> Double {
        let resolved = color.resolve(in: EnvironmentValues())
        let r = Double(resolved.red), g = Double(resolved.green), b = Double(resolved.blue)
        let maxValue = max(r, g, b), minValue = min(r, g, b), delta = maxValue - minValue
        guard delta > 0 else { return 0 }
        var hue: Double
        if maxValue == r { hue = (g - b) / delta } else if maxValue == g { hue = (b - r) / delta + 2 } else { hue = (r - g) / delta + 4 }
        hue *= 60
        return hue < 0 ? hue + 360 : hue
    }
}
