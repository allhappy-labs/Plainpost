import XCTest
@testable import PlainpostCore

final class ListUnsubscribeTests: XCTestCase {
    func testHTTPSAndMailtoWithOneClick() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<mailto:leave@lists.example.com?subject=unsubscribe>, <https://lists.example.com/u?id=42>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        ))

        XCTAssertEqual(value.httpsURL, URL(string: "https://lists.example.com/u?id=42"))
        XCTAssertEqual(value.mailto, URL(string: "mailto:leave@lists.example.com?subject=unsubscribe"))
        XCTAssertTrue(value.oneClick)
    }

    func testMailtoOnly() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<mailto:leave@lists.example.com>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        ))

        XCTAssertNil(value.httpsURL)
        XCTAssertEqual(value.mailto, URL(string: "mailto:leave@lists.example.com"))
        XCTAssertFalse(value.oneClick, "one-click needs an https URL")
    }

    func testHTTPSWithoutPostHeaderIsNotOneClick() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<https://lists.example.com/u>",
            listUnsubscribePost: nil
        ))

        XCTAssertEqual(value.httpsURL, URL(string: "https://lists.example.com/u"))
        XCTAssertFalse(value.oneClick)
    }

    func testHTTPURLIsDropped() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<http://lists.example.com/u>, <mailto:leave@lists.example.com>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        ))

        XCTAssertNil(value.httpsURL)
        XCTAssertEqual(value.mailto, URL(string: "mailto:leave@lists.example.com"))
        XCTAssertFalse(value.oneClick)
        XCTAssertNil(ListUnsubscribe.parse(
            listUnsubscribe: "<http://lists.example.com/u>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        ), "an http-only header offers nothing")
    }

    func testMalformedHeaderIsNil() {
        XCTAssertNil(ListUnsubscribe.parse(listUnsubscribe: nil, listUnsubscribePost: nil))
        XCTAssertNil(ListUnsubscribe.parse(listUnsubscribe: "", listUnsubscribePost: nil))
        XCTAssertNil(ListUnsubscribe.parse(
            listUnsubscribe: "https://lists.example.com/u", listUnsubscribePost: "List-Unsubscribe=One-Click"
        ), "URIs must be in angle brackets")
        XCTAssertNil(ListUnsubscribe.parse(listUnsubscribe: "<not a url>, <ftp://x.example.com/u>", listUnsubscribePost: nil))
        XCTAssertNil(ListUnsubscribe.parse(listUnsubscribe: "<https://lists.example.com/u", listUnsubscribePost: nil))
    }

    func testFoldedHeaderAndCaseInsensitiveSchemes() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<MAILTO:leave@lists.example.com>,\r\n <HTTPS://lists.example.com/u>",
            listUnsubscribePost: " list-unsubscribe=one-click "
        ))

        XCTAssertEqual(value.httpsURL?.host, "lists.example.com")
        XCTAssertNotNil(value.mailto)
        XCTAssertTrue(value.oneClick)
    }

    func testRoundTripsThroughJSON() throws {
        let value = try XCTUnwrap(ListUnsubscribe.parse(
            listUnsubscribe: "<https://lists.example.com/u>, <mailto:leave@lists.example.com>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        ))
        let decoded = try JSONDecoder().decode(ListUnsubscribe.self, from: JSONEncoder().encode(value))
        XCTAssertEqual(decoded, value)
    }

    func testDecodingKeepsTheInvariant() throws {
        let decode = { (json: String) in try JSONDecoder().decode(ListUnsubscribe.self, from: Data(json.utf8)) }

        let noLink = try decode(#"{"mailto":"mailto:leave@lists.example.com","oneClick":true}"#)
        XCTAssertNil(noLink.httpsURL)
        XCTAssertFalse(noLink.oneClick, "one-click never decodes without an https link")
        let http = try decode(#"{"httpsURL":"http://lists.example.com/u","oneClick":true}"#)
        XCTAssertNil(http.httpsURL, "an http link never decodes as the https one")
        XCTAssertFalse(http.oneClick)
        let valid = try decode(#"{"httpsURL":"https://lists.example.com/u","oneClick":true}"#)
        XCTAssertEqual(valid.httpsURL, URL(string: "https://lists.example.com/u"))
        XCTAssertTrue(valid.oneClick)
    }
}
