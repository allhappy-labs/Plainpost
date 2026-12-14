import Foundation

/// Where a tap on one of this device's job alerts opens the app (#95): the follow-up's sent message, or a missed
/// Send Later's kept draft. The Mac service posts these alerts under its own bundle, so a tap reaches the service;
/// it hands the tap to the app as a `plainpost-alert:` URL (`url`), opened with the app that contains the service,
/// which launches it when it is quit. The app reads the URL back (`init(url:)`) and resolves it like any
/// notification open (`openToken`), so the window and the destination follow the same path a new-mail tap takes.
///
/// The URL only names a place: opening it never sends, dismisses or changes anything, so a URL some other process
/// opens can do no more than show a draft or a message.
public enum DeviceJobAlertTap: Equatable, Sendable {
    /// The conversation of the sent message the follow-up watches (else the Follow-ups list).
    case followUp(accountID: AccountID, draftID: DraftID)
    /// The draft a missed Send Later kept, in Drafts.
    case missedSend(accountID: AccountID, draftID: DraftID)

    public static let scheme = "plainpost-alert"
    /// The alert's `userInfo` key the service reads the tap back from.
    public static let userInfoKey = "plainpost.deviceJobAlert"
    /// An ID's longest form: a URL stays well under the 256-byte notification-open token limit.
    static let maximumIDLength = 96

    private var parts: (host: String, accountID: AccountID, draftID: DraftID) {
        switch self {
        case .followUp(let accountID, let draftID): ("follow-up", accountID, draftID)
        case .missedSend(let accountID, let draftID): ("missed-send", accountID, draftID)
        }
    }

    public var accountID: AccountID { parts.accountID }
    public var draftID: DraftID { parts.draftID }

    /// `plainpost-alert://follow-up?account=…&draft=…`.
    public var url: URL {
        var components = URLComponents()
        components.scheme = Self.scheme
        components.host = parts.host
        // Strictly encoded: `&`, `=` and `+` in an ID stay part of it.
        let unreserved = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~")
        func encoded(_ value: String) -> String { value.addingPercentEncoding(withAllowedCharacters: unreserved) ?? "" }
        components.percentEncodedQueryItems = [URLQueryItem(name: "account", value: encoded(parts.accountID.rawValue)),
                                               URLQueryItem(name: "draft", value: encoded(parts.draftID.rawValue))]
        // Every part is a plain string set above: the URL always forms.
        return components.url!
    }

    public init?(url: URL) {
        guard url.scheme?.lowercased() == Self.scheme,
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false),
              components.path.isEmpty || components.path == "/",
              let items = components.queryItems, items.count == 2,
              let account = Self.id(named: "account", in: items),
              let draft = Self.id(named: "draft", in: items) else { return nil }
        switch components.host?.lowercased() {
        case "follow-up": self = .followUp(accountID: AccountID(account), draftID: DraftID(draft))
        case "missed-send": self = .missedSend(accountID: AccountID(account), draftID: DraftID(draft))
        default: return nil
        }
    }

    /// What the alert carries, for the service to read back at a tap.
    public var userInfo: [String: String] { [Self.userInfoKey: url.absoluteString] }

    public init?(userInfo: [AnyHashable: Any]) {
        guard let string = userInfo[Self.userInfoKey] as? String, let url = URL(string: string) else { return nil }
        self.init(url: url)
    }

    /// The app's notification-open token for the tap (`PlainpostAppRuntime.resolveNotificationOpen`).
    public var openToken: String { url.absoluteString }

    public init?(openToken: String) {
        guard openToken.hasPrefix("\(Self.scheme):"), let url = URL(string: openToken) else { return nil }
        self.init(url: url)
    }

    private static func id(named name: String, in items: [URLQueryItem]) -> String? {
        let values = items.filter { $0.name == name }
        guard values.count == 1, let value = values[0].value, !value.isEmpty, value.count <= maximumIDLength,
              !value.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) || $0 == " " }) else { return nil }
        return value
    }
}
