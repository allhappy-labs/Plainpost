import Foundation
@testable import PlainpostCore
import XCTest

/// The writer profile: its prompt line, its limits and its `writer_profile.v1` payload.
final class WriterProfileTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func profile(_ name: String = "", _ job: String = "", _ company: String = "", _ about: String = "") -> WriterProfile {
        WriterProfile(name: name, jobTitle: job, company: company, companyDescription: about, updatedAt: now)
    }

    func testPromptLineSkipsEmptyParts() {
        XCTAssertNil(profile().promptLine)
        XCTAssertNil(profile("  ", "\n").promptLine, "whitespace is empty")
        XCTAssertEqual(
            profile("Maryna Vdovenko", "Founder", "Plainpost", "We make a private mail app.").promptLine,
            "You are writing as Maryna Vdovenko, Founder at Plainpost. About the company: We make a private mail app."
        )
        XCTAssertEqual(profile("Maryna").promptLine, "You are writing as Maryna.")
        XCTAssertEqual(profile("Maryna", "Founder").promptLine, "You are writing as Maryna, Founder.")
        XCTAssertEqual(profile("Maryna", "", "Plainpost").promptLine, "You are writing as Maryna at Plainpost.")
        XCTAssertEqual(profile("", "Founder", "Plainpost").promptLine, "You are writing as the Founder at Plainpost.")
        XCTAssertEqual(profile("", "", "", "A mail app").promptLine, "About the company: A mail app.")
        XCTAssertEqual(
            profile("Sam", "", "", "A mail app!").promptLine, "You are writing as Sam. About the company: A mail app!",
            "a description's own end punctuation is kept"
        )
    }

    func testValidatedTrimsAndRefusesOverlongFields() throws {
        let trimmed = try profile(" Sam ", "\tCEO", "Acme \n", " Rockets ").validated()
        XCTAssertEqual(trimmed, profile("Sam", "CEO", "Acme", "Rockets"))
        XCTAssertNoThrow(try profile(String(repeating: "a", count: 80)).validated())
        XCTAssertThrowsError(try profile(String(repeating: "a", count: 81)).validated())
        XCTAssertThrowsError(try profile("", "", String(repeating: "a", count: 81)).validated())
        XCTAssertNoThrow(try profile("", "", "", String(repeating: "a", count: 500)).validated())
        XCTAssertThrowsError(try profile("", "", "", String(repeating: "a", count: 501)).validated())
    }

    func testWirePayloadIsCanonicalAndRoundTrips() throws {
        let value = profile("Sam", "CEO", "Acme/Rockets", "Rockets")
        let data = try WriterProfileRecordV1.encode(value)
        XCTAssertEqual(
            String(decoding: data, as: UTF8.self),
            #"{"company":"Acme/Rockets","companyDescription":"Rockets","jobTitle":"CEO","kind":"writer_profile.v1","name":"Sam","updatedAt":"2027-01-15T08:00:00Z"}"#
        )
        XCTAssertEqual(try WriterProfileRecordV1.decode(data), value)
        XCTAssertThrowsError(try WriterProfileRecordV1.decode(Data(#"{"kind":"other.v1","name":"","jobTitle":"","company":"","companyDescription":"","updatedAt":"2027-01-15T08:00:00Z"}"#.utf8)))
    }
    func testPromptLineIsOneLine() {
        let line = profile("Sam\n Lee", "Chief\tExecutive", "Acme\n\nInc", "Rockets.\nAnd   satellites.").promptLine
        XCTAssertEqual(line, "You are writing as Sam Lee, Chief Executive at Acme Inc. About the company: Rockets. And satellites.")
        XCTAssertFalse(line?.contains("\n") ?? true)
    }
}
