import Foundation

/// Which local account a host user record is about (#76): the core sends a record about an account to the membership
/// that owns the account (`PutUserRecord`/`DeleteUserRecord.accountID`), and one about no account to the person's
/// personal membership. One rule for both apps, read from the record's own payload:
///
/// - `mail_label.v1`: an account-scoped label's `scope.accountID`; an every-account label is about none.
/// - `calendar_event_link.v1`: the link's `accountID`.
/// - `signature_defaults.v1`: the account whose address is `accountAddress` (`accountForAddress`), when exactly one
///   local account has it; none otherwise.
/// - Every other host kind (signatures, the writer profile, calendar preferences, snippets, the writing style, …) and a
///   deletion (no payload) name no account: the core keeps a deletion with the membership the record came from.
public enum UserRecordAccountBinding {
    public static func accountID(
        kind: String, payload: Data?, accountForAddress: (String) -> String?
    ) -> String? {
        guard let payload,
              let object = try? JSONSerialization.jsonObject(with: payload) as? [String: Any] else { return nil }
        let named: String?
        switch kind {
        case MailLabelRecordV1.kind:
            named = (object["scope"] as? [String: Any])?["accountID"] as? String
        case CalendarEventLink.recordKind:
            named = object["accountID"] as? String
        case SignatureDefaultsRecordV1.kind:
            named = (object["accountAddress"] as? String).flatMap(accountForAddress)
        default:
            named = nil
        }
        guard let named, !named.isEmpty else { return nil }
        return named
    }

    /// `accountForAddress` over a list of local accounts: the one whose address matches, compared without case;
    /// nil when none or more than one has it.
    public static func account(forAddress address: String, in accounts: [(id: String, address: String)]) -> String? {
        let matches = accounts.filter { $0.address.caseInsensitiveCompare(address) == .orderedSame }
        return matches.count == 1 ? matches[0].id : nil
    }
}
