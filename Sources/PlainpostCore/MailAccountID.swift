import CryptoKit
import Foundation

/// The namespace a mail account ID is derived in (conversation-state design §2.4): a mailbox a person holds for
/// themselves, or one a device holds through a membership of a team tenant. One address held both ways is two
/// accounts.
public enum MailAccountIDScope: Hashable, Sendable {
    case personal
    case team(tenantID: UUID)

    /// Reads "personal" or a team tenant UUID (any case).
    public init?(rawValue: String) {
        if rawValue == "personal" {
            self = .personal
        } else if rawValue.utf8.count == 36, let tenant = UUID(uuidString: rawValue) {
            self = .team(tenantID: tenant)
        } else {
            return nil
        }
    }

    /// The scope as hashed: "personal" or the lowercase team tenant ID.
    public var rawValue: String {
        switch self {
        case .personal: "personal"
        case let .team(tenantID): tenantID.uuidString.lowercased()
        }
    }
}

extension AccountID {
    /// The mail account ID every Plainpost device and the Sync Node give the account at `email` in `scope`:
    /// `acc2_` and the first 32 lowercase hex digits of SHA-256("plainpost.mail-account.v2" 0x00 scope 0x00 address),
    /// the address trimmed and lowercased (`lowercased()`, no normalization). Deterministic, so standalone devices
    /// agree without syncing; injective up to SHA-256; no address in the ID. Every account is `.personal` until a
    /// device holds mailboxes through team memberships. Pinned by Protocol/message-identity-v1 `account-ids-v2`,
    /// with the Go core's `rules.StableAccountID`.
    public static func stableAccountID(email: EmailAddress, scope: MailAccountIDScope) -> AccountID {
        var input = Data("plainpost.mail-account.v2".utf8)
        input.append(0)
        input.append(contentsOf: Data(scope.rawValue.utf8))
        input.append(0)
        input.append(contentsOf: Data(email.rawValue.lowercased().utf8))
        let hex = SHA256.hash(data: input).map { String(format: "%02x", $0) }.joined()
        return AccountID("acc2_" + hex.prefix(32))
    }

    /// The ID builds before account ID v2 gave the account at `email`: `acc_` and the lowercased address with every
    /// character that is neither a letter nor a number as `_`, so a.b@, a_b@, a-b@ and a+b@ collided. Nothing derives
    /// it any more: it is only the rescope's matcher, which moves the labels still scoped to an added account's old
    /// ID (`SQLiteMailStore`'s label rescope; the core's `RescopeV1MailRules` for rules). Pinned by
    /// Protocol/mail-rules-v1 `stableAccountIDs`, with the Go core's `rules.StableAccountIDv1`.
    public static func stableAccountIDv1(email: String) -> AccountID {
        let normalized = EmailAddress(email).rawValue
            .lowercased()
            .map { character -> Character in
                character.isLetter || character.isNumber ? character : "_"
            }
        return AccountID("acc_\(String(normalized))")
    }
}
