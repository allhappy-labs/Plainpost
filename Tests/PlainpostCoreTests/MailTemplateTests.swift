import XCTest
@testable import PlainpostCore

final class MailTemplateTests: XCTestCase {
    private let epoch = Date(timeIntervalSince1970: 1_000)

    func testPayloadRoundTripsAndDecodesStrictly() throws {
        let template = MailTemplate(
            id: "tpl_a", name: "Thanks", to: "maria@northwind.example", cc: "", bcc: "",
            subject: "Thanks", bodyMarkdown: "Hi {{recipient.first_name}},",
            createdAt: epoch, updatedAt: epoch.addingTimeInterval(5), lastUsedAt: epoch.addingTimeInterval(9)
        )
        let payload = try template.payload()
        XCTAssertEqual(try MailTemplate.decode(payload: payload, expectedID: "tpl_a"), template)
        XCTAssertThrowsError(try MailTemplate.decode(payload: payload, expectedID: "tpl_other")) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .invalidPayload)
        }
        XCTAssertThrowsError(try MailTemplate.decode(payload: Data("not json".utf8), expectedID: nil)) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .invalidPayload)
        }
    }

    func testAnOlderPayloadWithoutOptionalFieldsDecodes() throws {
        let json = #"{"id":"tpl_old","name":"Old","createdAt":1000}"#
        let template = try MailTemplate.decode(payload: Data(json.utf8), expectedID: "tpl_old")
        XCTAssertEqual(template.to, "")
        XCTAssertEqual(template.bodyMarkdown, "")
        XCTAssertEqual(template.updatedAt, epoch)
        XCTAssertNil(template.lastUsedAt)
    }

    func testValidationTrimsTheNameRequiresOneAndCapsThePayloadAt64KB() throws {
        XCTAssertEqual(try MailTemplate(name: "  Thanks \n", createdAt: epoch).validated().name, "Thanks")
        XCTAssertThrowsError(try MailTemplate(name: "   ", createdAt: epoch).validated()) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .missingName)
        }
        XCTAssertNoThrow(try MailTemplate(name: "Fits", bodyMarkdown: String(repeating: "a", count: 60_000), createdAt: epoch).validated())
        XCTAssertThrowsError(try MailTemplate(name: "Big", bodyMarkdown: String(repeating: "a", count: 66_000), createdAt: epoch).validated()) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .tooLarge)
        }
        let oversized = Data(String(repeating: " ", count: MailTemplate.maximumPayloadBytes + 1).utf8)
        XCTAssertThrowsError(try MailTemplate.decode(payload: oversized, expectedID: nil)) {
            XCTAssertEqual($0 as? MailTemplateValidationError, .tooLarge)
        }
    }

    func testSettingsOrderIsAlphabeticalAndInsertOrderIsMostRecentlyUsedFirst() {
        let gamma = MailTemplate(id: "g", name: "gamma", createdAt: epoch, updatedAt: epoch.addingTimeInterval(30))
        let alpha = MailTemplate(id: "a", name: "alpha", createdAt: epoch, updatedAt: epoch, lastUsedAt: epoch.addingTimeInterval(10))
        let beta = MailTemplate(id: "b", name: "Beta", createdAt: epoch, updatedAt: epoch, lastUsedAt: epoch.addingTimeInterval(20))
        let delta = MailTemplate(id: "d", name: "delta", createdAt: epoch, updatedAt: epoch)
        XCTAssertEqual(MailTemplate.alphabetical([gamma, beta, delta, alpha]).map(\.id), ["a", "b", "d", "g"])
        // Used newest first, then never-used by newest edit.
        XCTAssertEqual(MailTemplate.recentFirst([gamma, alpha, delta, beta]).map(\.id), ["b", "a", "g", "d"])
    }

    func testInMemoryStoreSavesMarksUsedAndDeletes() throws {
        let store = InMemoryMailTemplateStore()
        try store.saveMailTemplate(MailTemplate(id: "tpl_a", name: " A ", createdAt: epoch))
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.name, "A")
        try store.markMailTemplateUsed(id: "tpl_a", at: epoch.addingTimeInterval(60))
        try store.markMailTemplateUsed(id: "tpl_missing", at: epoch)
        XCTAssertEqual(try store.mailTemplate(id: "tpl_a")?.lastUsedAt, epoch.addingTimeInterval(60))
        try store.deleteMailTemplate(id: "tpl_a")
        XCTAssertEqual(try store.mailTemplates(), [])
    }
}
