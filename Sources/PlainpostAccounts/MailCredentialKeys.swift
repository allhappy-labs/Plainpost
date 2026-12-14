import Foundation
import PlainpostCore
import PlainpostSecrets

/// The vault record keys for one account's mail credentials. The Go core reads them through its
/// SecretStore host port (`CoreSecretHost`, spec A4); since P4-g that is the only reader.
public enum MailCredentialKeys {
    public static func imapPassword(_ id: AccountID) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):imap-password")
    }

    public static func smtpPassword(_ id: AccountID) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):smtp-password")
    }

    public static func googleRefreshToken(_ id: AccountID) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):google-refresh-token")
    }

    public static func microsoftRefreshToken(_ id: AccountID) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):microsoft-refresh-token")
    }

    /// A Direct Google account's Google Calendar grant (SPEC-H 8.1): the refresh token of a calendar-only Google
    /// sign-in, apart from the mail credential whatever the mail signs in with. Written, read and deleted by the core
    /// only, through `CoreSecretHost` (`core/engine/accounts/calendar_grant.go`).
    public static func googleCalendarRefreshToken(_ id: AccountID) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):google-calendar-refresh-token")
    }

    /// A Direct account's CalDAV password for one calendar connection (the core's calendar scope, phase 7
    /// decision 8): written and deleted by the core only, through `CoreSecretHost`.
    public static func calendarPassword(_ id: AccountID, connectionID: String) -> CredentialRecordKey {
        CredentialRecordKey(rawValue: "account:\(id.rawValue):calendar-password:\(connectionID)")
    }

    /// A calendar connection ID a record key may carry: a canonical lowercase UUID.
    public static func isCalendarConnectionID(_ value: String) -> Bool {
        value.utf8.count == 36 && UUID(uuidString: value) != nil && value == value.lowercased()
    }
}

public enum MailCredentialError: Error, Equatable, Sendable {
    /// The account has no usable stored credential.
    case unavailable
    /// The provider refused the account's grant; the user must sign in again.
    case reauthorizationRequired
    /// This build has no configured OAuth client for the selected provider.
    case oauthNotConfigured
}

/// Exchange's refusal of SMTP AUTH for a mailbox that has it turned off:
/// `535 5.7.139 ... SmtpClientAuthentication is disabled for the Mailbox`. Microsoft setup reads
/// it to say the mailbox can't send (the Graph-or-SMTP send itself is the core's since P4-b/P4-g).
public enum MicrosoftSMTPAuthentication {
    public static func isDisabled(_ error: SMTPClientError) -> Bool {
        let raw: String
        switch error {
        case .refusedBeforeData(let value): raw = value
        default: return false
        }
        return raw.contains("5.7.139") || raw.range(of: "SmtpClientAuthentication is disabled", options: .caseInsensitive) != nil
    }
}

/// Grant installs (setup and reauthorization) of one account run one at a time, process-wide: each
/// reads the records it may restore, stores the new refresh token, then publishes the account, and
/// two overlapping installs for the same address must never restore over each other's token. (The
/// Swift token providers serialized this until P4-g deleted them; the core refreshes tokens now.)
public actor AccountGrantInstallQueue {
    public static let shared = AccountGrantInstallQueue()

    private var tails: [AccountID: Task<Void, Never>] = [:]
    private var pending: [AccountID: Int] = [:]

    public func run<T: Sendable>(
        _ accountID: AccountID, _ body: @escaping @Sendable () async throws -> T
    ) async throws -> T {
        let previous = tails[accountID]
        pending[accountID, default: 0] += 1
        let task = Task<T, Error> {
            await previous?.value
            return try await body()
        }
        tails[accountID] = Task { _ = try? await task.value }
        defer {
            pending[accountID, default: 1] -= 1
            if pending[accountID] == 0 { pending[accountID] = nil; tails[accountID] = nil }
        }
        return try await task.value
    }

    /// Installs for `accountID` started and not finished (tests).
    public func pendingInstalls(for accountID: AccountID) -> Int { pending[accountID] ?? 0 }
}
