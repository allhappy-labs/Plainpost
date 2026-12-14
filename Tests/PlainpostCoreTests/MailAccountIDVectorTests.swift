import Foundation
import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/message-identity-v1 `account-ids-v2.json`: `AccountID.stableAccountID(email:scope:)`, the mail
/// account ID v2 (conversation-state design §2.4). The Go twin is
/// Services/PlainpostGo/core/policy/rules/vector_account_ids_test.go (`rules.StableAccountID`).
final class MailAccountIDVectorTests: XCTestCase {
    private struct Account: Decodable {
        let email: String
        let scope: String
    }

    private struct Input: Decodable {
        let accounts: [Account]
    }

    private struct Expect: Decodable {
        let accountIDs: [String]
    }

    func testVectorAccountIDsV2() throws {
        let run = try ProtocolVectors.forEachCase(family: "message-identity-v1", file: "account-ids-v2.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            try vector.expectEqual(input.accounts.count, expect.accountIDs.count, "accounts and expected IDs")
            for (account, expected) in zip(input.accounts, expect.accountIDs) {
                guard let scope = MailAccountIDScope(rawValue: account.scope) else {
                    try vector.expectEqual(account.scope, "personal or a UUID", "scope")
                    continue
                }
                let id = AccountID.stableAccountID(email: EmailAddress(account.email), scope: scope)
                try vector.expectEqual(id.rawValue, expected, "stableAccountID(\(account.email), \(account.scope))")
            }
        }
        XCTAssertGreaterThan(run.ran, 0)
    }

    func testScopeRefusesOtherValues() {
        for value in ["", "Personal", "team", "4f2c1c9e6b1d4c359f0a2b7e9d1a3c55", "{4f2c1c9e-6b1d-4c35-9f0a-2b7e9d1a3c55}"] {
            XCTAssertNil(MailAccountIDScope(rawValue: value), value)
        }
        let tenant = UUID(uuidString: "4F2C1C9E-6B1D-4C35-9F0A-2B7E9D1A3C55")!
        XCTAssertEqual(MailAccountIDScope.team(tenantID: tenant).rawValue, "4f2c1c9e-6b1d-4c35-9f0a-2b7e9d1a3c55")
        XCTAssertEqual(MailAccountIDScope(rawValue: "personal"), .personal)
    }
}
