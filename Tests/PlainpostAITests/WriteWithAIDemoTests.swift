import XCTest
@testable import PlainpostAI
import PlainpostCore

/// The onboarding demo's sample thread, sign-off and profile highlights: pure, shared by both apps.
final class WriteWithAIDemoTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let profile = WriterProfile(
        name: "Maryna Vdovenko", jobTitle: "Creative Director", company: "Fern & Field",
        companyDescription: "We design brands for small food businesses.", updatedAt: Date(timeIntervalSince1970: 0)
    )

    func testThreadAddressesTheProfileAndFallsBack() {
        let thread = WriteWithAIDemo.thread(profile: profile, now: now)
        XCTAssertEqual(thread.subject, WriteWithAIDemo.subject)
        XCTAssertEqual(thread.messages.map(\.senderName), ["Dana Reyes", "Maryna Vdovenko", "Dana Reyes"])
        XCTAssertEqual(thread.messages.map(\.isFromUser), [false, true, false])
        XCTAssertEqual(thread.messages.map(\.sentAt), thread.messages.map(\.sentAt).sorted(), "oldest first")
        XCTAssertTrue(thread.messages[0].body.hasPrefix("Hi Maryna,\n\n"))
        XCTAssertTrue(thread.messages[0].body.contains("recommended Fern & Field"))
        XCTAssertEqual(thread.messages[1].signature, "Maryna")
        XCTAssertTrue(thread.latest.body.hasPrefix("Thanks, Maryna!"))
        XCTAssertTrue(thread.latest.body.contains("rough quote"))
        XCTAssertEqual(thread.latest.fullText, thread.latest.body + "\n\nDana")
        XCTAssertFalse(thread.messages[0].preview.hasPrefix("Hi"), "a collapsed row skips the greeting")
        XCTAssertFalse(thread.messages[0].preview.contains("\n"))

        for empty in [nil, WriterProfile(updatedAt: now)] {
            let plain = WriteWithAIDemo.thread(profile: empty, now: now)
            XCTAssertTrue(plain.messages[0].body.hasPrefix("Hi there,"))
            XCTAssertTrue(plain.messages[0].body.contains("recommended you"))
            XCTAssertEqual(plain.messages[1].senderName, "You")
            XCTAssertNil(plain.messages[1].signature)
            XCTAssertTrue(plain.latest.body.hasPrefix("Thanks! "))
        }
    }

    func testSignOffFollowsToneAndProfile() {
        XCTAssertEqual(WriteWithAIDemo.signOff(profile: profile, tone: .friendly),
                       "All the best,\nMaryna Vdovenko\nCreative Director, Fern & Field")
        XCTAssertEqual(WriteWithAIDemo.signOff(profile: profile, tone: .formal)?.hasPrefix("Kind regards,\n"), true)
        XCTAssertEqual(WriteWithAIDemo.signOff(profile: profile, tone: .concise)?.hasPrefix("Best,\n"), true)
        let nameOnly = WriterProfile(name: " Sam  Lee ", updatedAt: now)
        XCTAssertEqual(WriteWithAIDemo.signOff(profile: nameOnly, tone: .friendly), "All the best,\nSam Lee")
        let companyOnly = WriterProfile(company: "Acme", updatedAt: now)
        XCTAssertEqual(WriteWithAIDemo.signOff(profile: companyOnly, tone: .formal), "Kind regards,\nAcme")
        XCTAssertNil(WriteWithAIDemo.signOff(profile: WriterProfile(companyDescription: "x", updatedAt: now), tone: .friendly))
        XCTAssertNil(WriteWithAIDemo.signOff(profile: nil, tone: .friendly))
    }

    func testModelSignOffIsNotDoubled() {
        XCTAssertEqual(WriteWithAIDemo.withoutSignOff("Hi Dana,\n\nYes, April works.\n\nBest regards,\n[Your Name]\n"),
                       "Hi Dana,\n\nYes, April works.")
        XCTAssertEqual(WriteWithAIDemo.withoutSignOff("Hi Dana,\n\nYes.\n\nThanks!"), "Hi Dana,\n\nYes.")
        XCTAssertEqual(WriteWithAIDemo.withoutSignOff("Hi Dana,\n\nThanks for the brief, it all sounds great."),
                       "Hi Dana,\n\nThanks for the brief, it all sounds great.", "a sentence that opens with Thanks stays")
        XCTAssertEqual(WriteWithAIDemo.withoutSignOff("  Best,  "), "Best,", "a one-paragraph answer stays whole")
    }

    func testReplyMarksEveryProfilePart() {
        let model = "Hi Dana,\n\nAt fern & field we design brands for small food businesses, so this fits. Maryna can do Friday."
        let reply = WriteWithAIDemo.reply(modelText: model, profile: profile, tone: .friendly)
        XCTAssertEqual(reply.text, model + "\n\nAll the best,\nMaryna Vdovenko\nCreative Director, Fern & Field")
        let marked = reply.spans.filter { $0.field != nil }.map { "\($0.field!.rawValue):\($0.text)" }
        XCTAssertEqual(marked, [
            "company:fern & field", "companyDescription:we design brands for small food businesses", "name:Maryna",
            "name:Maryna Vdovenko", "jobTitle:Creative Director", "company:Fern & Field",
        ], "ignoring case; the full name over the first; the description without its full stop")
        XCTAssertTrue(reply.showsProfile)
        XCTAssertEqual(reply.spans.map(\.text).joined(), reply.text, "the runs make up the text")
    }

    func testHighlightsAreWholeWordsAndNeverOverlap() {
        let acme = WriterProfile(name: "Al", company: "Acme", companyDescription: "Acme builds rockets", updatedAt: now)
        let spans = WriteWithAIDemo.profileSpans(in: "Acmeville and Acme. Acme builds rockets, Al.", profile: acme)
        XCTAssertEqual(spans.filter { $0.field != nil }.map(\.text), ["Acme", "Acme builds rockets", "Al"],
                       "Acmeville isn't Acme; the description wins over the company inside it")
        XCTAssertEqual(WriteWithAIDemo.profileSpans(in: "Plain text.", profile: nil), [.init("Plain text.")])
        XCTAssertEqual(WriteWithAIDemo.profileSpans(in: "", profile: acme), [])
        let reply = WriteWithAIDemo.reply(modelText: "Sounds good.", profile: WriterProfile(updatedAt: now), tone: .friendly)
        XCTAssertEqual(reply.text, "Sounds good.")
        XCTAssertFalse(reply.showsProfile, "no profile, no caption")
    }

    func testTimeLabels() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Berlin")!
        let locale = Locale(identifier: "en_GB")
        let label = { (offset: TimeInterval) in WriteWithAIDemo.timeLabel(self.now.addingTimeInterval(offset), now: self.now, calendar: calendar, locale: locale) }
        // 1_800_000_000 is Friday 15 January 2027, 09:00 in Berlin.
        XCTAssertEqual(label(-0.4 * 3_600), "08:36")
        XCTAssertEqual(label(-26 * 3_600), "Yesterday")
        XCTAssertEqual(label(-50 * 3_600), "Wed")
    }
}
