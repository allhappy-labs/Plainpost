import XCTest
@testable import PlainpostCore

final class PersonNameTests: XCTestCase {
    private func name(_ first: String, _ last: String, _ full: String) -> PersonName {
        PersonName(first: first, last: last, full: full)
    }

    func testParsesEveryDisplayNameForm() {
        let cases: [(String?, PersonName)] = [
            ("Ada Lovelace", name("Ada", "Lovelace", "Ada Lovelace")),
            ("Lovelace, Ada", name("Ada", "Lovelace", "Ada Lovelace")),
            ("Ada", name("Ada", "", "Ada")),
            ("ada@example.com", .unknown),
            ("Ada Lovelace <ada@example.com>", name("Ada", "Lovelace", "Ada Lovelace")),
            ("\"Lovelace, Ada\" <ada@example.com>", name("Ada", "Lovelace", "Ada Lovelace")),
            ("<ada@example.com>", .unknown),
            ("", .unknown),
            (nil, .unknown),
            ("Mary Ann van der Berg", name("Mary", "Ann van der Berg", "Mary Ann van der Berg")),
        ]
        for (displayName, expected) in cases {
            XCTAssertEqual(PersonName.parse(displayName: displayName), expected, displayName ?? "nil")
        }
    }

    func testUnicodeTrailingCommasAndExtraSpaces() {
        XCTAssertEqual(PersonName.parse(displayName: "Zoë  Ångström"), name("Zoë", "Ångström", "Zoë Ångström"))
        XCTAssertEqual(PersonName.parse(displayName: "山田太郎"), name("山田太郎", "", "山田太郎"))
        XCTAssertEqual(PersonName.parse(displayName: "Ada Lovelace,"), name("Ada", "Lovelace", "Ada Lovelace"))
        XCTAssertEqual(PersonName.parse(displayName: ", Ada"), name("Ada", "", "Ada"))
        XCTAssertEqual(PersonName.parse(displayName: "  Ada   Lovelace  "), name("Ada", "Lovelace", "Ada Lovelace"))
    }

    func testANameThatIsReallyTheAddressIsNoName() {
        XCTAssertEqual(PersonName.parse(displayName: "info@example.com", address: "info@example.com"), .unknown)
        XCTAssertEqual(PersonName.parse(displayName: "INFO@Example.com", address: "info@example.com"), .unknown)
        XCTAssertEqual(PersonName.parse(displayName: "Info Desk", address: "info@example.com"), name("Info", "Desk", "Info Desk"))
    }

    func testLineBreaksAndControlCharactersBecomeSingleSpaces() {
        XCTAssertEqual(
            PersonName.parse(displayName: "Ada\r\nLovelace\t\u{0007}"),
            name("Ada", "Lovelace", "Ada Lovelace")
        )
        // A zero-width joiner is part of some names; it is not a separator.
        XCTAssertEqual(PersonName.parse(displayName: "Ka\u{200D}vya").full, "Ka\u{200D}vya")
    }

    func testFirstKnownTakesTheFirstCandidateThatIsAName() {
        XCTAssertEqual(
            PersonName.firstKnown(["maria@northwind.example", nil, "", "Maria Chen"], address: "maria@northwind.example"),
            name("Maria", "Chen", "Maria Chen")
        )
        XCTAssertEqual(PersonName.firstKnown(["maria@northwind.example", nil], address: "maria@northwind.example"), .unknown)
        XCTAssertTrue(PersonName.unknown.isUnknown)
    }

    func testALastCommaFirstSwapIsBlockedForSuffixesAndCompanyForms() {
        for suffix in ["Inc", "Inc.", "LLC", "Ltd", "Ltd.", "GmbH", "AG", "SA", "Jr", "Jr.", "Sr", "II", "III", "MD", "PhD", "Ph.D.", "Esq", "esq.",
                       "Corp", "Corp.", "Co", "Co.", "LLP", "LP", "L.P.", "PLC", "BV", "NV", "SAS", "SARL", "Pty", "Pty.", "Ltda",
                       "Limited", "Incorporated", "IV", "CPA", "DDS", "MBA"] {
            let parsed = PersonName.parse(displayName: "Smith, \(suffix)")
            XCTAssertEqual(parsed.first, "Smith", suffix)
            XCTAssertEqual(parsed.full, "Smith, \(suffix)", suffix)
        }
        XCTAssertEqual(PersonName.parse(displayName: "Acme, Inc."), name("Acme", "Inc.", "Acme, Inc."))
        XCTAssertEqual(PersonName.parse(displayName: "John Smith, Jr."), name("John", "Smith, Jr.", "John Smith, Jr."))
        XCTAssertEqual(PersonName.parse(displayName: "Lovelace, Ada"), name("Ada", "Lovelace", "Ada Lovelace"))
    }
}
