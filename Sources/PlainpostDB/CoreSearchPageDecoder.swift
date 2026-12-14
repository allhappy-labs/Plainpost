import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// A search page's response read straight into the app's models (P5-S2c), for `CoreMailSearchService.search`.
///
/// The generated `Codable` path (`JSONDecoder` into `CoreAPIV1.ResponseEnvelope`, then `CoreSearchMapping`) cost
/// 1.0 to 1.3 ms for a 50-hit page in Release, most of a page's ABI cost: every generated type checks its members
/// through a second keyed container, and the `Result` union sits on top. This reads the JSON once
/// (`JSONSerialization`) and builds the hits from it, with the generated types' checks on the members it reads:
/// required members present and of their type, the wire's enums, a hit's `kind`, booleans as booleans and counts
/// as integers. It ignores members it doesn't know (the generated decoder refuses them; the core's vectors pin the
/// shape). The parsed query (a few hundred bytes) and every other answer (a refusal, an unexpected result) take
/// the generated path, so their meaning is `CoreSearchMapping`'s.
///
/// Only this response is special-cased; the generated codecs stay the one implementation everywhere else.
enum CoreSearchPageDecoder {
    struct Malformed: Error {}

    /// The search page in `raw`, or the error the response means (`CoreSearchMapping.result(of:)`); a response it
    /// can't read is `MailSearchError.unavailable`.
    static func response(_ raw: CoreRawResponse) throws -> MailSearchResponse {
        // JSONSerialization's objects are autoreleased; a task's thread may not drain its pool between searches.
        try autoreleasepool { try decode(raw) }
    }

    private static func decode(_ raw: CoreRawResponse) throws -> MailSearchResponse {
        let response: [String: Any]
        do {
            response = try envelope(raw)
        } catch {
            throw MailSearchError.unavailable
        }
        guard (response["ok"] as? Bool) == true, let result = response["result"] as? [String: Any],
              result["kind"] as? String == CoreAPIV1.SearchResult.kind else {
            // A refusal or another result: the generated path, for its exact meaning.
            let decoded: CoreAPIV1.ResponseEnvelope
            do {
                decoded = try JSONDecoder().decode(
                    CoreAPIV1.ResponseEnvelope.self, from: JSONSerialization.data(withJSONObject: response)
                )
            } catch {
                throw MailSearchError.unavailable
            }
            _ = try CoreSearchMapping.result(of: decoded)
            throw MailSearchError.unavailable
        }
        do {
            return try page(result)
        } catch {
            // A page the app's models refuse (a highlight off a character boundary) is the core's fault: shown as
            // unavailable, never half a page.
            throw MailSearchError.unavailable
        }
    }

    /// The response envelope's object in `raw`.
    static func envelope(_ raw: CoreRawResponse) throws -> [String: Any] {
        let object = try JSONSerialization.jsonObject(with: raw.data)
        switch raw.form {
        case .envelope:
            guard let envelope = object as? [String: Any] else { throw Malformed() }
            return envelope
        case .callResultEvent:
            guard let event = (object as? [String: Any])?["event"] as? [String: Any],
                  event["kind"] as? String == "CallResult",
                  let envelope = event["response"] as? [String: Any] else { throw Malformed() }
            return envelope
        }
    }

    static func page(_ result: [String: Any]) throws -> MailSearchResponse {
        guard let parsedQuery = result["parsedQuery"], let mode = string(result["mode"]).flatMap(CoreAPIV1.SearchMode.init),
              let scope = result["scope"] as? [String: Any], let hits = result["hits"] as? [Any],
              let indexRevision = string(result["indexRevision"]) else { throw Malformed() }
        let parsed = try JSONDecoder().decode(
            CoreAPIV1.ParsedSearchQuery.self, from: JSONSerialization.data(withJSONObject: parsedQuery)
        )
        return MailSearchResponse(
            parsedQuery: try CoreSearchMapping.parsedQuery(parsed),
            mode: mode == .messages ? .messages : .conversations,
            scope: MailSearchSelectionScope(
                accountIDs: try strings(scope["accountIDs"]).map { AccountID($0) },
                mailboxIDs: try strings(scope["mailboxIDs"]).map { MailboxID($0) }
            ),
            hits: try hits.map(hit),
            nextCursor: try optionalString(result["nextCursor"]).map(MailSearchCursor.init(rawValue:)),
            indexRevision: indexRevision
        )
    }

    static func hit(_ value: Any) throws -> MailSearchHit {
        guard let h = value as? [String: Any] else { throw Malformed() }
        switch string(h["kind"]) {
        case CoreAPIV1.MessageSearchHit.kind:
            return .message(MailMessageSearchHit(
                stableID: try required(h["stableID"]), messageID: MessageID(try required(h["messageID"])),
                threadID: ThreadID(try required(h["threadID"])), accountID: AccountID(try required(h["accountID"])),
                sender: EmailAddress(try required(h["sender"])),
                senderDisplayName: try optionalString(h["senderDisplayName"]),
                recipients: try strings(h["recipients"]).map { EmailAddress($0) }, subject: try required(h["subject"]),
                sentAt: try optionalDouble(h["sentAt"]).map(Date.init(timeIntervalSince1970:)),
                snippet: try snippet(h["snippet"]), isUnread: try bool(h["isUnread"]),
                isFlagged: try bool(h["isFlagged"]), isDelegated: try bool(h["isDelegated"]),
                mailboxIDs: try strings(h["mailboxIDs"]).map { MailboxID($0) },
                hasAttachments: try bool(h["hasAttachments"]), hasDocuments: try bool(h["hasDocuments"]),
                subjectSnippet: try optionalSnippet(h["subjectSnippet"])
            ))
        case CoreAPIV1.ConversationSearchHit.kind:
            return .conversation(MailConversationSearchHit(
                stableID: try required(h["stableID"]), threadID: ThreadID(try required(h["threadID"])),
                accountID: AccountID(try required(h["accountID"])),
                bestMatchingMessageID: MessageID(try required(h["bestMatchingMessageID"])),
                subject: try required(h["subject"]), participants: try strings(h["participants"]),
                latestActivity: try optionalDouble(h["latestActivity"]).map(Date.init(timeIntervalSince1970:)),
                snippet: try snippet(h["snippet"]),
                matchingMessageCount: try int(h["matchingMessageCount"]),
                totalMessageCount: try int(h["totalMessageCount"]),
                receivedMessageCount: try int(h["receivedMessageCount"]),
                unreadMessageCount: try int(h["unreadMessageCount"]),
                hasAttachments: try bool(h["hasAttachments"]), hasDocuments: try bool(h["hasDocuments"]),
                bestMatchSender: try optionalString(h["bestMatchSender"]).map { EmailAddress($0) },
                bestMatchSenderDisplayName: try optionalString(h["bestMatchSenderDisplayName"]),
                subjectSnippet: try optionalSnippet(h["subjectSnippet"])
            ))
        default:
            throw Malformed()
        }
    }

    static func snippet(_ value: Any?) throws -> MailSearchSnippet {
        guard let s = value as? [String: Any], let highlights = s["highlights"] as? [Any] else { throw Malformed() }
        return try MailSearchSnippet(text: try required(s["text"]), highlights: highlights.map { value in
            guard let r = value as? [String: Any] else { throw Malformed() }
            return MailSearchTextRange(location: try int(r["location"]), length: try int(r["length"]))
        })
    }

    static func optionalSnippet(_ value: Any?) throws -> MailSearchSnippet? {
        isAbsent(value) ? nil : try snippet(value)
    }

    // MARK: Values, checked as the generated decoder checks them

    private static func isAbsent(_ value: Any?) -> Bool {
        value == nil || value is NSNull
    }

    private static func string(_ value: Any?) -> String? {
        value as? String
    }

    private static func required(_ value: Any?) throws -> String {
        guard let string = value as? String else { throw Malformed() }
        return string
    }

    private static func optionalString(_ value: Any?) throws -> String? {
        isAbsent(value) ? nil : try required(value)
    }

    private static func strings(_ value: Any?) throws -> [String] {
        guard let array = value as? [Any] else { throw Malformed() }
        return try array.map(required)
    }

    private static func number(_ value: Any?) throws -> NSNumber {
        // A JSON boolean is an NSNumber too; it is never a number here.
        guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else { throw Malformed() }
        return number
    }

    private static func bool(_ value: Any?) throws -> Bool {
        guard let number = value as? NSNumber, CFGetTypeID(number) == CFBooleanGetTypeID() else { throw Malformed() }
        return number.boolValue
    }

    private static func int(_ value: Any?) throws -> Int {
        // Exact only: 1.5 or a value past Int is refused, as `decode(Int.self)` refuses it.
        guard let int = try number(value) as? Int else { throw Malformed() }
        return int
    }

    private static func optionalDouble(_ value: Any?) throws -> Double? {
        isAbsent(value) ? nil : try number(value).doubleValue
    }
}
