import Foundation
@testable import PlainpostAccounts
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Spec §1 success criterion 1 and §6.2: the default path never says IMAP, SMTP, server, Sync
/// Node, Node, Central or trust; IMAP and SMTP appear only in Server settings and Advanced.
@MainActor
final class OnboardingJargonTests: XCTestCase {
    private static let forbidden = ["imap", "smtp", "server", "sync node", "node", "central", "trust"]

    /// Every onboarding string and the Gmail, Outlook and iCloud setup screens. Allowed: "Use
    /// my own server" and what it opens (that is the door to running a server), and the
    /// collapsed Server settings (`ServerSettingsDisclosure` reads only the `EmailFirstSetupCopy`
    /// strings after its `serverSettings` marker, none of which is on the default path).
    func testDefaultPathCopyHasNoJargon() {
        let ownServer: Set<String> = [
            OnboardingCopy.Sync.useOwnServer, OnboardingCopy.Sync.ownServerTitle, OnboardingCopy.Sync.ownServerLead,
        ]
        let strings = OnboardingCopy.allStrings.filter { !ownServer.contains($0) }
            + EmailFirstSetupCopy.defaultPathStrings(providers: ["Gmail", "Outlook", "iCloud"])
            + EmailFirstSetupCopy.appPasswordStrings(MailProviderCatalog.icloudGuide(customDomain: false))
            + EmailFirstSetupCopy.appPasswordStrings(MailProviderCatalog.icloudGuide(customDomain: true))
            + [AccountSetupViewModel.microsoftSignInUnavailableMessage, AccountSetupViewModel.googleSignInUnavailableMessage]
        XCTAssertGreaterThan(strings.count, 40)
        for string in strings {
            for word in Self.forbidden where Self.containsWord(word, in: string) {
                XCTFail("\"\(string)\" says \(word)")
            }
        }
        // The own-server sheet's actions say what they do, without "Sync Node".
        XCTAssertEqual(SyncNodeOverview.Action.setUpSyncNode.title, "Set Up Your Own Server…")
        XCTAssertEqual(SyncNodeOverview.Action.joinWithCode.title, "Join with a Code…")
    }

    /// No string literal anywhere in `Sources` or `Apps/PlainpostiOS` (tests aside) says Sync
    /// Node, IMAP, SMTP or Plainpost Account in any case, except the lines in
    /// `JargonAllowlist.rows`. Hostnames, keys and identifiers (`imap.gmail.com`,
    /// `account-setup.imap-host`, a bare `"imap"`) aren't words and don't count. Each entry is
    /// tagged, with why:
    ///
    /// - `after-P1`: user-visible, in a redesign Phase 3+ area: its session rewords it.
    /// - `server-settings`: inside Server settings or Advanced (Activity, Agent Approvals).
    /// - `provider-term`: a provider's own setting name the user or an admin must find.
    /// - `internal`: an invariant error, log line, test fixture or stored-text contract.
    /// - `protocol`: a value the Node checks, not copy.
    ///
    /// A new jargon string fails here; so does an entry whose line is gone, so the list
    /// shrinks as the copy is fixed.
    func testNoJargonOutsideTheAllowlist() throws {
        let root = Self.repositoryRoot
        let allowlist = try Self.allowlist(root: root)
        var found: [Entry] = []
        for directory in ["Sources", "Apps/PlainpostiOS"] {
            let base = root.appendingPathComponent(directory)
            let files = FileManager.default.enumerator(at: base, includingPropertiesForKeys: nil)?
                .compactMap { $0 as? URL }.filter { $0.pathExtension == "swift" } ?? []
            for file in files {
                // Both resolved: the enumerator can name /tmp as /private/tmp.
                let path = String(file.resolvingSymlinksInPath().path.dropFirst(root.resolvingSymlinksInPath().path.count + 1))
                guard !Self.isTestPath(path) else { continue }
                for line in try String(contentsOf: file, encoding: .utf8).components(separatedBy: .newlines) {
                    let trimmed = line.trimmingCharacters(in: .whitespaces)
                    guard !trimmed.hasPrefix("//"), Self.hasJargonLiteral(trimmed) else { continue }
                    found.append(Entry(path: path, line: trimmed))
                }
            }
        }
        XCTAssertGreaterThan(found.count, 20, "the scan found the sources")
        let allowed = Set(allowlist.map(\.entry))
        let unexpected = found.filter { !allowed.contains($0) }
        XCTAssertTrue(unexpected.isEmpty, "New jargon (fix the copy, or tag it in JargonAllowlist.swift):\n"
            + unexpected.map { "\($0.path)\t\($0.line)" }.joined(separator: "\n"))
        let present = Set(found)
        let stale = allowlist.filter { !present.contains($0.entry) }
        XCTAssertTrue(stale.isEmpty, "Allowlist entries whose line is gone (remove them):\n"
            + stale.map { "\($0.tag)\t\($0.entry.path)\t\($0.entry.line)" }.joined(separator: "\n"))
        XCTAssertTrue(allowlist.allSatisfy { Self.tags.contains($0.tag) }, "Unknown tag in JargonAllowlist.swift")
    }

    /// The pages only the iPhone shows are on the default path: nothing there may name the machinery.
    func testIPhoneOnboardingHasNoJargon() throws {
        let directory = Self.repositoryRoot.appendingPathComponent("Sources/PlainpostUI/Mobile/Onboarding")
        let files = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
        XCTAssertFalse(files.isEmpty)
        for file in files {
            for line in try String(contentsOf: file, encoding: .utf8).components(separatedBy: .newlines) {
                let trimmed = line.trimmingCharacters(in: .whitespaces)
                XCTAssertTrue(trimmed.hasPrefix("//") || !Self.hasJargonLiteral(trimmed), "\(file.lastPathComponent): \(trimmed)")
            }
        }
    }

    /// The summary line is on unless turned off, so what's sent is more than what you ask about.
    func testOwnKeyPrivacyLineNamesEverythingItSends() {
        for vendor in RemoteAIVendor.allCases {
            let line = OnboardingCopy.AI.privacyLine(.ownKey, vendor: vendor)
            XCTAssertTrue(line.contains(vendor.displayName), line)
            for word in ["open", "sort"] { XCTAssertTrue(line.lowercased().contains(word), line) }
            XCTAssertFalse(line.lowercased().contains("dictate"), "dictation stays on the device: \(line)")
        }
    }

    /// Your own server keeps accurate words: the feature is Plainpost Sync, the machine is yours.
    func testSelfHostWordingSaysYourOwnServer() {
        let wording = NodeWording.selfHost
        XCTAssertEqual(wording.productName, "Plainpost Sync")
        XCTAssertEqual(wording.yourName, "your own server")
        XCTAssertEqual(wording.yourNameCapitalized, "Your own server")
        XCTAssertEqual(wording.theName, "your server")
        XCTAssertEqual(wording.theNameCapitalized, "Your server")
        XCTAssertEqual(wording.aName, "your own server")
        XCTAssertEqual(NodeWording.hosted.yourName, "Plainpost Sync")
    }

    func testTheScanIsCaseInsensitiveAndSkipsHostnames() {
        XCTAssertTrue(Self.hasJargonLiteral(#"Text("Your sync node is off")"#))
        XCTAssertTrue(Self.hasJargonLiteral(#"Text("Check the Imap settings.")"#))
        XCTAssertTrue(Self.hasJargonLiteral(#"Text("On different Sync Nodes.")"#))
        XCTAssertTrue(Self.hasJargonLiteral(#"x ? "through your Sync Node." : """#))
        XCTAssertFalse(Self.hasJargonLiteral(#"imapHost: "imap.gmail.com","#))
        XCTAssertFalse(Self.hasJargonLiteral(#"host: "imap.\(domain)""#))
        XCTAssertFalse(Self.hasJargonLiteral(#".accessibilityIdentifier("account-setup.imap-host")"#))
        XCTAssertFalse(Self.hasJargonLiteral(#"let id = kind == .incoming ? "imap" : "smtp""#))
        XCTAssertFalse(Self.hasJargonLiteral(#"rawValue: "account:\(id):imap-password""#))
    }

    // MARK: Helpers

    struct Entry: Hashable {
        let path: String
        let line: String
    }

    private static let tags: Set<String> = [
        "after-P1", "server-settings", "provider-term", "internal", "protocol",
    ]

    private static let literal = try! NSRegularExpression(pattern: #""[^"]*""#)
    /// The words, not inside a hostname, key or path.
    private static let jargonWord = try! NSRegularExpression(
        pattern: #"(?<![\w\-:/])(?<!\w\.)(sync nodes?|imap|smtp|plainpost account)(?![\w\-:/])(?!\.[\w\\])"#,
        options: [.caseInsensitive]
    )

    static func hasJargonLiteral(_ line: String) -> Bool {
        literal.matches(in: line, range: NSRange(line.startIndex..., in: line)).contains { match in
            guard let range = Range(match.range, in: line) else { return false }
            let inner = String(line[range].dropFirst().dropLast())
            guard !["imap", "smtp"].contains(inner.lowercased()) else { return false }
            return jargonWord.firstMatch(in: inner, range: NSRange(inner.startIndex..., in: inner)) != nil
        }
    }

    private static func isTestPath(_ path: String) -> Bool {
        path.contains("Tests/") || path.hasPrefix("Apps/PlainpostiOS/PlainpostTests/")
    }

    static func containsWord(_ word: String, in string: String) -> Bool {
        string.range(of: "\\b\(NSRegularExpression.escapedPattern(for: word))\\b",
                     options: [.regularExpression, .caseInsensitive]) != nil
    }

    private static var repositoryRoot: URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
    }

    private static func allowlist(root: URL) throws -> [(tag: String, entry: Entry)] {
        JargonAllowlist.rows.components(separatedBy: .newlines).filter { !$0.isEmpty }.map { row in
            let fields = row.components(separatedBy: "\t")
            XCTAssertEqual(fields.count, 4, "tag, path, line, why: \(row)")
            return (fields[0], Entry(path: fields[1], line: fields.count > 2 ? fields[2] : ""))
        }
    }
}
