import Foundation
import XCTest

/// The vault's mail credential keys are named only by their sanctioned readers and writers.
final class CredentialKeyReadersTests: XCTestCase {
    func testDirectCredentialKeysAreReadOnlyByTheCoreSecretHost() throws {
        let sources = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources")
        let allowed: Set<String> = [
            "PlainpostAccounts/MailCredentialKeys.swift",        // MailCredentialKeys
            "PlainpostDB/SQLiteMailStore.swift",                 // deletion intent (PlainpostDB cannot see MailCredentialKeys)
            "PlainpostSecrets/CredentialCapabilityCodec.swift",  // test capability allowlist
            // The Go core's SecretStore host port (phase 4 plan decision 12, P4-b): since P4-g, which
            // deleted the Swift credential resolver, the only reader of these four keys of an account
            // (`CoreSecretHost.recordKey`). The core applies the checks the resolver did (auth method per
            // account, `oauthServersMatch` for bearer tokens).
            "PlainpostCoreBridge/CoreSecretHost.swift",
        ]
        var offenders: [String] = []
        let enumerator = try XCTUnwrap(FileManager.default.enumerator(at: sources, includingPropertiesForKeys: nil))
        for case let file as URL in enumerator where file.pathExtension == "swift" {
            let text = try String(contentsOf: file, encoding: .utf8)
            guard text.contains(":imap-password") || text.contains(":smtp-password")
                    || text.contains(":google-refresh-token") || text.contains(":microsoft-refresh-token") else { continue }
            let relative = file.path.replacingOccurrences(of: sources.path + "/", with: "")
            if !allowed.contains(relative) { offenders.append(relative) }
        }
        XCTAssertEqual(offenders, [])
    }
}
