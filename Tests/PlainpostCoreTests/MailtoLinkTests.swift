import Foundation
@testable import PlainpostCore
import XCTest

/// RFC 6068 mailto links, as the default mail app opens them: addresses in the path and in
/// to/cc/bcc, a percent-decoded subject and body, other headers ignored.
final class MailtoLinkTests: XCTestCase {
    private func link(_ string: String) -> MailtoLink? {
        URL(string: string).flatMap(MailtoLink.init(url:))
    }

    func testParsesPathAndQueryRecipients() throws {
        let parsed = try XCTUnwrap(link("mailto:anna@example.com,bo%40example.org?to=cy@example.net&cc=di@example.com,ed@example.com&bcc=fi@example.com"))
        XCTAssertEqual(parsed.to, ["anna@example.com", "bo@example.org", "cy@example.net"])
        XCTAssertEqual(parsed.cc, ["di@example.com", "ed@example.com"])
        XCTAssertEqual(parsed.bcc, ["fi@example.com"])
        XCTAssertNil(parsed.subject)
        XCTAssertNil(parsed.body)

        let upper = try XCTUnwrap(link("MAILTO:anna@example.com?CC=di@example.com"))
        XCTAssertEqual(upper.to, ["anna@example.com"])
        XCTAssertEqual(upper.cc, ["di@example.com"], "header names are case-insensitive")

        let none = try XCTUnwrap(link("mailto:?subject=Hello"))
        XCTAssertEqual(none.to, [], "a link may name no one")
        XCTAssertEqual(none.subject, "Hello")
    }

    func testDecodesSubjectAndBody() throws {
        let parsed = try XCTUnwrap(link("mailto:anna@example.com?subject=Lunch%20on%20Friday%3F&body=Hi%20Anna%2C%0D%0A%0D%0ASee%20you%20there.%20a+b"))
        XCTAssertEqual(parsed.subject, "Lunch on Friday?")
        XCTAssertEqual(parsed.body, "Hi Anna,\n\nSee you there. a+b", "CRLF becomes a line break; + stays +")

        let injected = try XCTUnwrap(link("mailto:anna@example.com?subject=Hi%0D%0ABcc:%20eve@example.com"))
        XCTAssertEqual(injected.subject, "Hi Bcc: eve@example.com", "a subject is one line")
        XCTAssertEqual(injected.bcc, [])
    }

    func testRejectsNonMailto() {
        XCTAssertNil(link("https://example.com"), "not mailto")
    }

    func testDisplayNamesSemicolonsAndBadEntries() throws {
        let named = try XCTUnwrap(link("mailto:Anna%20%3Canna@example.com%3E;bo@example.org?cc=%22Cy%2C%20Jr%22%20%3Ccy@example.net%3E"))
        XCTAssertEqual(named.to, ["anna@example.com", "bo@example.org"], "the address inside the name, and ; separates too")
        XCTAssertEqual(named.cc, ["cy@example.net"], "a quoted name's comma doesn't split it")

        let mixed = try XCTUnwrap(link("mailto:anna,bo@example.org?cc=not%20an%20address,di@example.com&bcc=a@b@c"))
        XCTAssertEqual(mixed.to, ["bo@example.org"], "only the bad entries go")
        XCTAssertEqual(mixed.cc, ["di@example.com"])
        XCTAssertEqual(mixed.bcc, [])

        let injected = try XCTUnwrap(link("mailto:anna@example.com%0D%0ABcc:eve@example.com?subject=Hi"))
        XCTAssertEqual(injected.to, [], "a line break never starts another header")
        XCTAssertEqual(injected.bcc, [])

        let nothing = try XCTUnwrap(link("mailto:not-an-address?subject=Hello&body=Hi"), "the click still opens a draft")
        XCTAssertEqual(nothing.to, [])
        XCTAssertEqual(nothing.subject, "Hello")
        XCTAssertEqual(nothing.body, "Hi")
        XCTAssertNotNil(link("mailto:anna@example.com,"), "an empty entry is skipped")
    }

    func testCapsSubjectBodyAndRecipients() throws {
        let many = (0..<150).map { "p\($0)@example.com" }.joined(separator: ",")
        let subject = String(repeating: "s", count: 1_200)
        let body = String(repeating: "b", count: 300_000)
        let parsed = try XCTUnwrap(link("mailto:\(many)?cc=x@example.com&subject=\(subject)&body=\(body)"))
        XCTAssertEqual(parsed.to.count + parsed.cc.count + parsed.bcc.count, MailtoLink.maxRecipients)
        XCTAssertEqual(MailtoLink.maxRecipients, 100)
        XCTAssertEqual(parsed.subject?.count, 998)
        XCTAssertEqual(parsed.body?.utf8.count, 256 * 1024)
    }

    func testIgnoresUnknownHeaders() throws {
        let parsed = try XCTUnwrap(link("mailto:anna@example.com?in-reply-to=%3C1@x%3E&x-mailer=evil&subject=Hi&from=eve@example.com"))
        XCTAssertEqual(parsed, MailtoLink(to: ["anna@example.com"], cc: [], bcc: [], subject: "Hi", body: nil))
    }

    func testAddrSpecMatchesUnsubscribeRules() {
        XCTAssertEqual(MailtoLink.addrSpec(" anna@example.com "), "anna@example.com")
        XCTAssertNil(MailtoLink.addrSpec("anna@example.com>"))
        XCTAssertNil(MailtoLink.addrSpec("@example.com"))
        XCTAssertNil(MailtoLink.addrSpec("anna@"))
        XCTAssertEqual(MailtoLink.address(inEntry: "Anna <anna@example.com>"), "anna@example.com")
        XCTAssertNil(MailtoLink.address(inEntry: "Anna <anna@example.com"))
    }
}
