import XCTest
@testable import PlainpostCore

final class TemplateResolverTests: XCTestCase {
    private let ada = PersonName(first: "Ada", last: "Lovelace", full: "Ada Lovelace")
    private let maria = PersonName(first: "Maria", last: "Chen", full: "Maria Chen")

    private func template(to: String = "", cc: String = "", subject: String = "", body: String) -> MailTemplate {
        MailTemplate(id: "tpl_test", name: "Test", to: to, cc: cc, subject: subject, bodyMarkdown: body,
                     createdAt: Date(timeIntervalSince1970: 0))
    }

    private func apply(_ template: MailTemplate, recipient: PersonName?) -> ResolvedTemplate {
        TemplateResolver.apply(template, context: TemplateContext(sender: ada, recipient: recipient))
    }

    private func assertNoMarker(_ resolved: ResolvedTemplate, file: StaticString = #filePath, line: UInt = #line) {
        for text in [resolved.subject, resolved.bodyMarkdown] + resolved.to + resolved.cc + resolved.bcc {
            XCTAssertFalse(text.contains("{{"), text, file: file, line: line)
            XCTAssertFalse(text.contains("\u{E000}"), text, file: file, line: line)
        }
    }

    func testEachOfTheSixVariablesResolves() {
        let body = TemplateVariable.allCases.map(\.marker).joined(separator: "|")
        let resolved = apply(template(subject: "Lunch with {{my.first_name}}", body: body), recipient: maria)
        XCTAssertEqual(resolved.bodyMarkdown, "Ada|Lovelace|Ada Lovelace|Maria|Chen|Maria Chen")
        XCTAssertEqual(resolved.subject, "Lunch with Ada")
        XCTAssertEqual(resolved.unresolvedVariables, [])
        XCTAssertEqual(TemplateVariable.recipientFirstName.marker, "{{recipient.first_name}}")
    }

    func testMarkersAreMatchedIgnoringCaseAndInnerSpaces() {
        XCTAssertEqual(apply(template(body: "Hi {{ Recipient.First_Name }}"), recipient: maria).bodyMarkdown, "Hi Maria")
    }

    func testUnknownRecipientNameTidiesTheGreeting() {
        let cases = [
            ("Hi {{recipient.first_name}},", "Hi,"),
            ("Hi {{recipient.first_name}} there", "Hi there"),
            ("Dear {{recipient.first_name}} {{recipient.last_name}},", "Dear,"),
            ("{{recipient.first_name}}, thanks for this.", "thanks for this."),
            ("Best, {{recipient.full_name}}", "Best,"),
            ("Hi {{recipient.first_name}}!", "Hi!"),
            ("Hi {{recipient.first_name}},\n\nSee you  soon.", "Hi,\n\nSee you  soon."),
        ]
        for (body, expected) in cases {
            let resolved = apply(template(body: body), recipient: .unknown)
            XCTAssertEqual(resolved.bodyMarkdown, expected, body)
            assertNoMarker(resolved)
        }
    }

    func testNoRecipientReportsTheRecipientVariablesInFirstUseOrder() {
        let resolved = apply(
            template(body: "{{recipient.last_name}} {{my.first_name}} {{recipient.first_name}} {{recipient.last_name}}"),
            recipient: nil
        )
        XCTAssertEqual(resolved.bodyMarkdown, "Ada")
        XCTAssertEqual(resolved.unresolvedVariables, [.recipientLastName, .recipientFirstName])
        XCTAssertTrue(resolved.unresolvedVariables.allSatisfy(\.isRecipient))
    }

    func testUnknownVariablesAndMarkersInRecipientsNeverSurvive() {
        let resolved = apply(
            template(
                to: "{{recipient.full_name}}, team@example.com",
                cc: "{{my.nickname}}",
                subject: "Re {{recipient.nickname}}",
                body: "Hi {{recipient.first-name}}, {{ my.first_name }}"
            ),
            recipient: maria
        )
        XCTAssertEqual(resolved.to, ["team@example.com"])
        XCTAssertEqual(resolved.cc, [])
        XCTAssertEqual(resolved.subject, "Re")
        XCTAssertEqual(resolved.bodyMarkdown, "Hi, Ada")
        XCTAssertEqual(resolved.unresolvedVariables, [])
        assertNoMarker(resolved)
    }

    func testANameContainingBracesNeverBecomesAMarker() {
        let odd = PersonName(first: "{{my.first_name}}", last: "", full: "{{my.first_name}}")
        let resolved = apply(template(body: "Hi {{recipient.first_name}}"), recipient: odd)
        XCTAssertEqual(resolved.bodyMarkdown, "Hi {my.first_name}")
        assertNoMarker(resolved)
    }

    func testANestedMarkerNeverSurvivesAssembly() {
        let resolved = apply(template(subject: "A {{my.{{my.first_name}}}} B", body: "Hi {{my.{{my.first_name}}}}, bye"), recipient: maria)
        assertNoMarker(resolved)
        XCTAssertFalse(resolved.bodyMarkdown.contains("my."))
        XCTAssertEqual(resolved.bodyMarkdown, "Hi, bye")
        XCTAssertEqual(resolved.subject, "A B")
    }

    func testBracesAroundAMarkerCannotAssembleAnotherOne() {
        let odd = PersonName(first: "{my.first_name}", last: "", full: "{my.first_name}")
        let resolved = apply(template(subject: "{{{recipient.first_name}}}", body: "Hi {{{recipient.first_name}}}!"), recipient: odd)
        assertNoMarker(resolved)
        XCTAssertFalse(resolved.bodyMarkdown.contains("my."))
        XCTAssertEqual(resolved.bodyMarkdown, "Hi!")
        XCTAssertEqual(resolved.subject, "")
    }

    func testAMarkerMissingItsClosingBraceIsBlankedButUnknownTextStaysLiteral() {
        let resolved = apply(
            template(subject: "Re {{recipient.first_name", body: "Hi {{my.first_name} and {{recipient.last_name, {{foo}} {{ my.x"),
            recipient: maria
        )
        assertNoMarker(resolved.withoutLiteralFoo)
        XCTAssertFalse(resolved.bodyMarkdown.lowercased().contains("{{my"))
        XCTAssertFalse(resolved.bodyMarkdown.lowercased().contains("{{recipient"))
        XCTAssertTrue(resolved.bodyMarkdown.contains("{{foo}}"), "an unknown name that is not ours stays as typed")
        XCTAssertEqual(resolved.subject, "Re")
    }

    func testAMarkerPaddedWithManySpacesCannotSurvive() {
        let pad = String(repeating: " ", count: 40)
        let resolved = apply(
            template(subject: "{{\(pad)my.first_name}}", body: "Hi {{\(pad)Recipient\(pad).first_name\(pad)}}, and {{\(pad)my.first_name"),
            recipient: maria
        )
        assertNoMarker(resolved)
        XCTAssertFalse(resolved.bodyMarkdown.lowercased().contains("my."))
        XCTAssertFalse(resolved.bodyMarkdown.lowercased().contains("recipient."))
        XCTAssertEqual(resolved.subject, "")
    }

    func testAMarkerThatNeverClosesTakesOnlyItsOwnName() {
        let resolved = apply(template(body: "Dear {{recipient.first_name, thanks for waiting"), recipient: maria)
        XCTAssertEqual(resolved.bodyMarkdown, "Dear, thanks for waiting")
    }

    func testAFieldLongerThanTheBoundIsStillBlanked() {
        let resolved = apply(template(body: "Hi {{my.\(String(repeating: "x", count: 200))}} there"), recipient: maria)
        XCTAssertFalse(resolved.bodyMarkdown.contains("{{"))
    }

    func testAMarkerDoesNotSpanLines() {
        let resolved = apply(template(body: "{{my.first\nname}}\nHi {{my.first_name}}"), recipient: maria)
        XCTAssertFalse(resolved.bodyMarkdown.contains("{{"))
        XCTAssertTrue(resolved.bodyMarkdown.hasSuffix("Hi Ada"))
    }

    func testValuesFilledIntoTheSubjectAreOneLine() {
        let messy = PersonName(first: "Ada", last: "Love\nlace\t\u{0007} II", full: "Ada\r\n  Love\nlace")
        let resolved = apply(template(subject: "For {{recipient.full_name}} / {{recipient.last_name}}", body: "{{recipient.full_name}}"), recipient: messy)
        XCTAssertEqual(resolved.subject, "For Ada Love lace / Love lace II")
        XCTAssertEqual(resolved.bodyMarkdown, "Ada\r\n  Love\nlace", "the body keeps its values as they are")
    }

    func testMergeAddsMissingRecipientsKeepsASubjectAndAppendsTheBody() {
        let resolved = ResolvedTemplate(
            to: ["Maria@Northwind.example", "tom@okafor.example"], cc: ["finance@example.com"], bcc: [],
            subject: "Invoice", bodyMarkdown: "Thanks!", unresolvedVariables: []
        )
        let merged = TemplateResolver.merge(resolved, into: TemplateComposeFields(
            to: "Maria Chen <maria@northwind.example>", cc: "", bcc: "",
            subject: "Re: Planning", bodyMarkdown: "Sounds good.\n\n"
        ))
        XCTAssertEqual(merged.to, "Maria Chen <maria@northwind.example>, tom@okafor.example")
        XCTAssertEqual(merged.cc, "finance@example.com")
        XCTAssertEqual(merged.bcc, "")
        XCTAssertEqual(merged.subject, "Re: Planning")
        XCTAssertEqual(merged.bodyMarkdown, "Sounds good.\n\nThanks!")
    }

    func testMergeSetsAnEmptySubjectAndFillsAnEmptyBody() {
        let resolved = ResolvedTemplate(to: [], cc: [], bcc: [], subject: "Invoice", bodyMarkdown: "\nThanks!\n", unresolvedVariables: [])
        let merged = TemplateResolver.merge(resolved, into: TemplateComposeFields(to: "", cc: "", bcc: "", subject: "  ", bodyMarkdown: ""))
        XCTAssertEqual(merged.subject, "Invoice")
        XCTAssertEqual(merged.bodyMarkdown, "Thanks!")
        XCTAssertEqual(merged.to, "")
    }

    func testMergePutsTheBodyAboveAForwardedMessage() {
        let resolved = ResolvedTemplate(to: [], cc: [], bcc: [], subject: "", bodyMarkdown: "Thanks!", unresolvedVariables: [])
        let header = TemplateResolver.forwardedMessageHeader
        XCTAssertEqual(
            TemplateResolver.merge(resolved, into: TemplateComposeFields(to: "", cc: "", bcc: "", subject: "Fwd: X", bodyMarkdown: "Note\n\n\(header)\nFrom: A")).bodyMarkdown,
            "Note\n\nThanks!\n\n\(header)\nFrom: A"
        )
        XCTAssertEqual(
            TemplateResolver.merge(resolved, into: TemplateComposeFields(to: "", cc: "", bcc: "", subject: "Fwd: X", bodyMarkdown: "\(header)\nFrom: A")).bodyMarkdown,
            "Thanks!\n\n\(header)\nFrom: A"
        )
    }

    func testMergePutsTheBodyAboveAQuoteInAReopenedDraft() {
        let resolved = ResolvedTemplate(to: [], cc: [], bcc: [], subject: "", bodyMarkdown: "Thanks!", unresolvedVariables: [])
        let merged = TemplateResolver.merge(resolved, into: TemplateComposeFields(
            to: "", cc: "", bcc: "", subject: "Re: X",
            bodyMarkdown: "Sounds good.\n\nOn Sep 26, Maria Chen wrote:\n> Hello"
        ))
        XCTAssertEqual(merged.bodyMarkdown, "Sounds good.\n\nThanks!\n\nOn Sep 26, Maria Chen wrote:\n> Hello")
    }

    func testMergingTwiceAddsTheBodyTwice() {
        let resolved = ResolvedTemplate(to: ["a@example.com"], cc: [], bcc: [], subject: "", bodyMarkdown: "Thanks!", unresolvedVariables: [])
        let once = TemplateResolver.merge(resolved, into: TemplateComposeFields(to: "", cc: "", bcc: "", subject: "", bodyMarkdown: ""))
        let twice = TemplateResolver.merge(resolved, into: once)
        XCTAssertEqual(twice.bodyMarkdown, "Thanks!\n\nThanks!")
        XCTAssertEqual(twice.to, "a@example.com")
    }

    func testRecipientListSplitsLikeTheComposer() {
        XCTAssertEqual(TemplateRecipientList.split("a@x.com; b@x.com\nc@x.com,, "), ["a@x.com", "b@x.com", "c@x.com"])
        XCTAssertEqual(TemplateRecipientList.address("Maria Chen <maria@northwind.example>"), "maria@northwind.example")
        XCTAssertEqual(TemplateRecipientList.addressKey(" Maria@Northwind.example "), "maria@northwind.example")
        XCTAssertEqual(TemplateRecipientList.union("a@x.com, ", adding: ["A@X.com", "b@x.com"]), "a@x.com, b@x.com")
        XCTAssertEqual(TemplateRecipientList.union("a@x.com, ", adding: ["A@X.com"]), "a@x.com, ")
    }
}

private extension ResolvedTemplate {
    /// The same fields with the literal `{{foo}}` taken out, for the "no marker" check.
    var withoutLiteralFoo: ResolvedTemplate {
        ResolvedTemplate(
            to: to, cc: cc, bcc: bcc,
            subject: subject.replacingOccurrences(of: "{{foo}}", with: ""),
            bodyMarkdown: bodyMarkdown.replacingOccurrences(of: "{{foo}}", with: ""),
            unresolvedVariables: unresolvedVariables
        )
    }
}
