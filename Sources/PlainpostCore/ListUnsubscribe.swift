import Foundation

/// A message's `List-Unsubscribe` (RFC 2369) and `List-Unsubscribe-Post` (RFC 8058) headers:
/// the first https and the first mailto link, and whether the https link takes a one-click
/// POST. An http link is never kept, so nothing is ever sent unencrypted.
public struct ListUnsubscribe: Codable, Equatable, Sendable {
    public let httpsURL: URL?
    public let mailto: URL?
    /// `List-Unsubscribe-Post: List-Unsubscribe=One-Click` was present and there's an https link.
    public let oneClick: Bool

    public init(httpsURL: URL?, mailto: URL?, oneClick: Bool) {
        self.httpsURL = httpsURL
        self.mailto = mailto
        self.oneClick = oneClick && httpsURL != nil
    }

    private enum CodingKeys: String, CodingKey { case httpsURL, mailto, oneClick }

    /// Decodes through `init(httpsURL:mailto:oneClick:)`, so a stored value never claims
    /// one-click without an https link, and an http link stored by mistake is dropped.
    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        let httpsURL = try container.decodeIfPresent(URL.self, forKey: .httpsURL)
        self.init(
            httpsURL: httpsURL?.scheme?.lowercased() == "https" ? httpsURL : nil,
            mailto: try container.decodeIfPresent(URL.self, forKey: .mailto),
            oneClick: try container.decode(Bool.self, forKey: .oneClick)
        )
    }

    /// The two header values, or nil when they offer no https or mailto link. Each link is a
    /// `<…>` entry of the comma-separated list; anything outside angle brackets is ignored.
    public static func parse(listUnsubscribe: String?, listUnsubscribePost: String?) -> ListUnsubscribe? {
        guard let listUnsubscribe else { return nil }
        var httpsURL: URL?
        var mailto: URL?
        for uri in bracketedURIs(in: listUnsubscribe) {
            guard let url = URL(string: uri), let scheme = url.scheme?.lowercased() else { continue }
            if scheme == "https", url.host?.isEmpty == false, httpsURL == nil {
                httpsURL = url
            } else if scheme == "mailto", mailto == nil {
                mailto = url
            }
        }
        guard httpsURL != nil || mailto != nil else { return nil }
        let oneClick = listUnsubscribePost?
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .caseInsensitiveCompare("List-Unsubscribe=One-Click") == .orderedSame
        return ListUnsubscribe(httpsURL: httpsURL, mailto: mailto, oneClick: oneClick)
    }

    /// The text of each complete `<…>` entry, with folding whitespace removed.
    private static func bracketedURIs(in value: String) -> [String] {
        var uris: [String] = []
        var current: String?
        for character in value {
            if character == "<" {
                current = ""
            } else if character == ">", let uri = current {
                uris.append(uri)
                current = nil
            } else if current != nil, !character.isWhitespace {
                current?.append(character)
            }
        }
        return uris
    }
}
