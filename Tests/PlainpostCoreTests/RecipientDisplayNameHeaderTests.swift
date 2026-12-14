import XCTest
@testable import PlainpostCore

/// Named recipients: the To and Cc headers carry the names (quoted or RFC 2047-encoded), the
/// envelope stays bare addresses, and a saved draft keeps the names.
final class RecipientDisplayNameHeaderTests: XCTestCase {
    private func draft(
        to: [String], cc: [String] = [], bcc: [String] = [], names: [String: String], from: String = "me@x.test"
    ) -> Draft {
        Draft(
            id: DraftID("drf_names"), accountID: AccountID("acc"), from: EmailAddress(from),
            to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) }, bcc: bcc.map { EmailAddress($0) },
            subject: "Hi", bodyPlain: "Body", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil,
            recipientNames: names
        )
    }

    private func headers(_ draft: Draft) throws -> String {
        try DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(draft).headers
    }

    /// The header's value for `name`, unfolded.
    private func header(_ name: String, in headers: String) -> String? {
        let unfolded = headers.replacingOccurrences(of: "\r\n ", with: " ")
        return unfolded.components(separatedBy: "\r\n")
            .first { $0.hasPrefix("\(name): ") }
            .map { String($0.dropFirst(name.count + 2)) }
    }

    func testAnASCIINameIsWrittenAsIs() throws {
        let rendered = try headers(draft(to: ["bob@x.test"], names: ["bob@x.test": "Bob Stone"]))
        XCTAssertEqual(header("To", in: rendered), "Bob Stone <bob@x.test>")
    }

    func testANameWithACommaIsQuoted() throws {
        let rendered = try headers(draft(to: ["j@y.test", "k@y.test"], names: ["j@y.test": "Doe, Jane"]))
        XCTAssertEqual(header("To", in: rendered), "\"Doe, Jane\" <j@y.test>, k@y.test")
    }

    func testAQuoteAndABackslashInANameAreEscaped() throws {
        let rendered = try headers(draft(to: ["ann@x.test"], names: ["ann@x.test": "Ann \"The Boss\" Lee\\"]))
        XCTAssertEqual(header("To", in: rendered), "\"Ann \\\"The Boss\\\" Lee\\\\\" <ann@x.test>")
    }

    func testNonASCIINamesAreEncodedWords() throws {
        let rendered = try headers(draft(
            to: ["olena@x.test"], cc: ["juergen@x.test"],
            names: ["olena@x.test": "Олена Коваль", "juergen@x.test": "Jürgen Müller"]
        ))
        let encodedOlena = "=?UTF-8?B?\(Data("Олена Коваль".utf8).base64EncodedString())?="
        let encodedJuergen = "=?UTF-8?B?\(Data("Jürgen Müller".utf8).base64EncodedString())?="
        XCTAssertEqual(header("To", in: rendered), "\(encodedOlena) <olena@x.test>")
        XCTAssertEqual(header("Cc", in: rendered), "\(encodedJuergen) <juergen@x.test>")
        XCTAssertTrue(rendered.unicodeScalars.allSatisfy(\.isASCII), "Headers stay ASCII for servers without SMTPUTF8")
    }

    func testALongNamedListFoldsAndEveryLineStaysShort() throws {
        let addresses = (1...6).map { "person\($0)@example.test" }
        let names = Dictionary(uniqueKeysWithValues: addresses.map { ($0, "Персона з довгим ім’ям \($0.prefix(7))") })
        let rendered = try headers(draft(to: addresses, names: names))
        for line in rendered.components(separatedBy: "\r\n") {
            XCTAssertLessThanOrEqual(line.utf8.count, 78, line)
        }
        let to = try XCTUnwrap(header("To", in: rendered))
        XCTAssertEqual(to.components(separatedBy: ">,").count, 6)
    }

    func testTheEnvelopeStaysBareAddresses() throws {
        let named = draft(
            to: ["bob@x.test"], cc: ["j@y.test"], bcc: ["hidden@z.test"],
            names: ["bob@x.test": "Bob", "j@y.test": "Doe, Jane", "hidden@z.test": "Secret"]
        )
        let rendered = try DraftRenderer().render(named)
        XCTAssertEqual(rendered.envelopeRecipients.map(\.rawValue), ["bob@x.test", "j@y.test", "hidden@z.test"])
        XCTAssertFalse(rendered.headers.contains("Secret"), "Bcc names are never written")
        XCTAssertFalse(rendered.headers.contains("hidden@z.test"))
    }

    func testARecipientHoldingItsNameIsWrittenNamedAndSentBare() throws {
        // Older drafts (and a held draft decoded before names were kept) hold `Name <address>`.
        let legacy = draft(to: ["Ada Lovelace <ada@x.test>", "\"Doe, Jane\" <j@y.test>"], names: [:], from: "Мій <me@x.test>")
        let rendered = try DraftRenderer().render(legacy)
        XCTAssertEqual(header("To", in: rendered.headers), "Ada Lovelace <ada@x.test>, \"Doe, Jane\" <j@y.test>")
        XCTAssertEqual(header("From", in: rendered.headers), "=?UTF-8?B?\(Data("Мій".utf8).base64EncodedString())?= <me@x.test>")
        XCTAssertEqual(rendered.envelopeRecipients.map(\.rawValue), ["ada@x.test", "j@y.test"])
    }

    func testUnnamedRecipientsRenderAsTheyAlwaysDid() throws {
        let plain = draft(to: ["a@x.test", "b@x.test"], cc: ["c@x.test"], names: [:])
        let rendered = try headers(plain)
        XCTAssertTrue(rendered.contains("\r\nTo: a@x.test, b@x.test\r\n"), rendered)
        XCTAssertTrue(rendered.contains("\r\nCc: c@x.test\r\n"), rendered)
        // The hash of a draft without names is unchanged by the new field.
        XCTAssertEqual(plain.contentHash, Draft(
            id: plain.id, accountID: plain.accountID, from: plain.from, to: plain.to, cc: plain.cc, bcc: plain.bcc,
            subject: plain.subject, bodyPlain: plain.bodyPlain, createdBy: plain.createdBy, aiGenerated: false, sourceThreadID: nil
        ).contentHash)
    }

    func testNamesRoundTripThroughASavedDraftAndCountInItsHash() throws {
        let named = draft(to: ["Bob@X.test"], cc: ["j@y.test"], bcc: ["h@z.test"],
                          names: ["bob@x.test": "Bob", "j@y.test": "Doe, Jane", "h@z.test": "Hidden", "gone@x.test": "Gone"])
        XCTAssertEqual(named.recipientNames, ["bob@x.test": "Bob", "j@y.test": "Doe, Jane", "h@z.test": "Hidden"],
                       "Only the draft's own recipients keep names")
        let decoded = try JSONDecoder().decode(Draft.self, from: JSONEncoder().encode(named))
        XCTAssertEqual(decoded, named)
        XCTAssertEqual(decoded.displayRecipients(decoded.to), ["Bob <Bob@X.test>"])
        XCTAssertEqual(decoded.displayRecipients(decoded.cc), ["\"Doe, Jane\" <j@y.test>"])
        XCTAssertNotEqual(named.contentHash, draft(to: ["Bob@X.test"], cc: ["j@y.test"], bcc: ["h@z.test"], names: [:]).contentHash)
        // A draft saved before names existed decodes with none.
        let unnamed = draft(to: ["a@x.test"], names: [:])
        let json = try XCTUnwrap(String(data: JSONEncoder().encode(unnamed), encoding: .utf8))
        XCTAssertFalse(json.contains("recipientNames"))
        // Copies keep the names.
        XCTAssertEqual(named.scheduling(sendAt: Date(), followUpAt: nil, followUpAlerts: nil).recipientNames, named.recipientNames)
        XCTAssertEqual(named.recordingServerDraft(uid: 4, mailboxID: "Drafts").recipientNames, named.recipientNames)
    }

    func testANamedHeldDraftComesBackWithBareAddressesAndItsNames() throws {
        let named = draft(to: ["olena@x.test"], cc: ["j@y.test"], names: ["olena@x.test": "Олена", "j@y.test": "Doe, Jane"])
        let held = try NodeHeldDraft.saved(named, revision: "2")
        let decoded = try HeldDraftDecoder.draft(held, accountID: named.accountID, createdBy: "local-user", localCopy: nil, scheduledSendAt: nil)
        XCTAssertEqual(decoded.to.map(\.rawValue), ["olena@x.test"])
        XCTAssertEqual(decoded.cc.map(\.rawValue), ["j@y.test"])
        XCTAssertEqual(decoded.recipientNames, ["olena@x.test": "Олена", "j@y.test": "Doe, Jane"])
        let again = try headers(decoded)
        XCTAssertEqual(header("To", in: again), header("To", in: try headers(named)), "Saving it again writes the same To")
        XCTAssertEqual(header("Cc", in: again), header("Cc", in: try headers(named)))
    }

    func testDisplayFormQuotesOnlyWhatTheComposerMustReadBack() {
        XCTAssertEqual(MailboxHeaderFormat.displayForm(address: "a@x", name: "Ann Lee"), "Ann Lee <a@x>")
        XCTAssertEqual(MailboxHeaderFormat.displayForm(address: "a@x", name: "Jürgen"), "Jürgen <a@x>")
        XCTAssertEqual(MailboxHeaderFormat.displayForm(address: "a@x", name: "Doe, Jane"), "\"Doe, Jane\" <a@x>")
        XCTAssertEqual(MailboxHeaderFormat.displayForm(address: "a@x", name: nil), "a@x")
        XCTAssertEqual(MailboxHeaderFormat.displayForm(address: "a@x", name: "A@X"), "a@x")
        XCTAssertEqual(MailboxHeaderFormat.parts(of: "\"Ann \\\"A\\\" Lee\" <a@x>").name, "Ann \"A\" Lee")
    }
}
