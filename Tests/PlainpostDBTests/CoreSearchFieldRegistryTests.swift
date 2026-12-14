import Foundation
import PlainpostCore
@testable import PlainpostDB
import XCTest

/// `MailSearchFieldRegistry` stays as static text in Swift (names, aliases, help) for the MCP and agent guides and
/// the search field's help, while the grammar (and the Refine chips, `SearchRefinements`) is the core's (phase 5 plan, decision 1; P5-S2b). This pins the two
/// together through the bridge: every name and alias the registry lists is a field the core resolves to that name,
/// in any case; every example it shows parses; the core's field suggestions are the registry's fields in its order,
/// with its descriptions; and a name the registry doesn't list is one the core refuses.
final class CoreSearchFieldRegistryTests: XCTestCase {
    private var directory: URL!
    private var store: SQLiteMailStore!
    private var service: CoreMailSearchService!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-fields-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        let now = Date(timeIntervalSince1970: 1_767_225_600)
        service = CoreMailSearchService(store: store, now: { now }, timeZone: { TimeZone(identifier: "UTC")! })
    }

    override func tearDownWithError() throws {
        service = nil
        store = nil
        try? FileManager.default.removeItem(at: directory)
    }

    func testEveryRegistryNameAndAliasIsTheCoresField() throws {
        for field in MailSearchFieldRegistry.all {
            for spelling in [field.name] + field.aliases {
                for written in [spelling, spelling.uppercased()] {
                    let query = written + ":"
                    let context = service.suggestionContext(
                        in: query, selection: MailSearchTextRange(location: query.utf16.count, length: 0)
                    )
                    XCTAssertEqual(context?.canonicalField, field.name, "\(written): the core's field")
                }
            }
        }
    }

    func testEveryRegistryExampleParsesAndAnAliasParsesAsItsName() throws {
        for field in MailSearchFieldRegistry.all {
            XCTAssertFalse(field.examples.isEmpty, field.name)
            for example in field.examples {
                let parsed = try service.parse(example)
                for alias in field.aliases where example.hasPrefix(field.name + ":") {
                    let aliased = alias + example.dropFirst(field.name.count)
                    XCTAssertEqual(try service.parse(aliased).expression, parsed.expression, aliased)
                    XCTAssertEqual(try service.parse(aliased).canonicalQuery, parsed.canonicalQuery, aliased)
                }
            }
        }
    }

    func testTheCoresFieldSuggestionsAreTheRegistrysFieldsWithItsDescriptions() async throws {
        let sections = try await service.suggestions(MailSearchSuggestionRequest(query: "", recentQueries: []))
        let fieldItems = sections.flatMap(\.items).filter { $0.id.hasPrefix("field:") }
        XCTAssertEqual(fieldItems.map(\.title), MailSearchFieldRegistry.all.map(\.name))
        XCTAssertEqual(fieldItems.map(\.detail), MailSearchFieldRegistry.all.map(\.description))
        XCTAssertEqual(fieldItems.map(\.insertion), MailSearchFieldRegistry.all.map { $0.name + ":" })
    }

    func testANameTheRegistryDoesntListIsOneTheCoreRefuses() throws {
        XCTAssertNil(MailSearchFieldRegistry.definition(for: "label"))
        XCTAssertThrowsError(try service.parse("label:work")) { error in
            guard case .unsupportedField(let name, _) = error as? MailSearchError else {
                return XCTFail("\(error)")
            }
            XCTAssertEqual(name, "label")
        }
    }
}
