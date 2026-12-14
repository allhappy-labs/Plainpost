import Combine
import Foundation
import os
import PlainpostCore
import PlainpostDB
#if canImport(AppKit)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif

/// How Plainpost unsubscribes from one message's list.
enum UnsubscribeMethod: Equatable {
    /// The RFC 8058 one-click POST to the https link.
    case oneClick(URL)
    /// An email to the mailto link, sent after the confirmation.
    case mailto(URL)
    /// The https link, opened in the browser.
    case browser(URL)

    /// How the unsubscribe is remembered (`unsubscribed_senders.method`).
    var storedName: String {
        switch self {
        case .oneClick: "oneClick"
        case .mailto: "mailto"
        case .browser: "browser"
        }
    }
}

enum UnsubscribePlan {
    /// The first method the links allow: one-click, then mailto, then the browser. A mailto
    /// link without exactly one usable address doesn't count.
    static func method(for links: ListUnsubscribe) -> UnsubscribeMethod? {
        if links.oneClick, let url = links.httpsURL { return .oneClick(url) }
        if let mailto = links.mailto, UnsubscribeEmail(mailto: mailto) != nil { return .mailto(mailto) }
        if let url = links.httpsURL { return .browser(url) }
        return nil
    }

    /// Unsubscribe is offered for a message with a usable link, from a sender not already
    /// unsubscribed from on this device.
    static func offers(_ links: ListUnsubscribe?, isUnsubscribed: Bool) -> Bool {
        guard let links, method(for: links) != nil else { return false }
        return !isUnsubscribed
    }
}

/// The email a mailto link asks for. It goes to exactly one address: the link's first, which
/// must be a single plain addr-spec. `to=`, `cc=`, `bcc=` and every other header field are
/// ignored, so a list can never make Plainpost write to anyone else. The subject ("Unsubscribe"
/// when the link names none) and the body are kept on one line each.
struct UnsubscribeEmail: Equatable, Sendable {
    static let defaultSubject = "Unsubscribe"

    var to: String
    var subject: String
    var body: String

    init(to: String, subject: String, body: String) {
        self.to = to
        self.subject = subject
        self.body = body
    }

    /// Nil for a link that isn't mailto or whose first address isn't one plain addr-spec.
    init?(mailto url: URL) {
        guard url.scheme?.lowercased() == "mailto",
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false),
              let path = components.percentEncodedPath.removingPercentEncoding else { return nil }
        // The first address only; the rest of the list is ignored.
        let first = path.split(separator: ",", maxSplits: 1, omittingEmptySubsequences: false).first.map(String.init) ?? ""
        guard let address = Self.addrSpec(first) else { return nil }
        var subject = ""
        var body = ""
        for item in components.queryItems ?? [] {
            switch item.name.lowercased() {
            case "subject": subject = Self.oneLine(item.value ?? "")
            case "body": body = Self.oneLine(item.value ?? "")
            default: break
            }
        }
        self.init(to: address, subject: subject.isEmpty ? Self.defaultSubject : subject, body: body)
    }

    /// `value`, trimmed, when it is one `local@domain` (`MailtoLink`'s rule, shared with the
    /// default mail app's links).
    static func addrSpec(_ value: String) -> String? {
        MailtoLink.addrSpec(value)
    }

    private static func oneLine(_ value: String) -> String {
        MailtoLink.oneLine(value)
    }
}

/// How a mailto email went out: sent, or handed off with its delivery uncertain (it may well
/// have gone, so it counts as sent).
enum UnsubscribeEmailOutcome: Equatable, Sendable {
    case sent, uncertain
}

/// "Unsubscribe from news@shop.com?" as the sheet shows it.
struct UnsubscribeSheetModel: Identifiable, Equatable {
    let id = UUID()
    let messageID: String
    /// The sender's address, lowercased.
    let sender: String
    let method: UnsubscribeMethod
    /// The page "Open link" opens when the automatic unsubscribe fails.
    let fallbackURL: URL?
    var markExistingDone = true
    /// The unsubscribe is running: the sheet stays up with a spinner and its buttons off.
    var isWorking = false

    var title: String { "Unsubscribe from \(sender)?" }

    var methodLine: String {
        switch method {
        case .oneClick(let url):
            "Plainpost will ask \(url.host ?? url.absoluteString) to stop sending you mail."
        case .mailto(let url):
            "Plainpost will send an unsubscribe email to \(UnsubscribeEmail(mailto: url)?.to ?? url.absoluteString)."
        case .browser:
            "Plainpost will open the unsubscribe page in your browser."
        }
    }

    static let markExistingTitle = "Also mark their existing mail Done"
}

/// "Unsubscribed from news@shop.com", or "Couldn't unsubscribe automatically" with Open link.
struct UnsubscribeToast: Identifiable, Equatable {
    let id = UUID()
    let title: String
    /// Offered as "Open link" after a failure, when the message has an https link.
    let openURL: URL?
}

/// Unsubscribe (spec §5.5): one-click, then a mailto email, then the browser, always after the
/// confirmation sheet, which stays up with a spinner until the outcome is known. A sender
/// unsubscribed from is remembered on this device, and the offer goes. "Also mark their
/// existing mail Done" marks the sender's Inbox mail Done as one batch, with Done's own toast
/// and Undo. No rule is made, so unsubscribing never mutes the sender.
@MainActor
final class UnsubscribeController: ObservableObject {
    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "unsubscribe")

    @Published var sheet: UnsubscribeSheetModel?
    @Published private(set) var toast: UnsubscribeToast?

    /// The message's List-Unsubscribe links. The session sets it.
    var listUnsubscribe: @MainActor (_ messageID: String) -> ListUnsubscribe? = { _ in nil }
    /// The account a message is in: a mailto email goes out from it. The session sets it.
    var accountID: @MainActor (_ messageID: String) -> AccountID? = { _ in nil }
    /// Whether the user unsubscribed from an address on this device. The runtime sets it.
    var isUnsubscribed: @MainActor (_ address: String) -> Bool = { _ in false }
    /// Remembers an unsubscribe. The runtime sets it.
    var markUnsubscribed: @MainActor (_ address: String, _ method: String, _ at: Date) throws -> Void = { _, _, _ in }
    /// Sends a mailto email through the account's normal send path, with no Undo window. The
    /// runtime sets it.
    var sendEmail: @MainActor (UnsubscribeEmail, AccountID) async throws -> UnsubscribeEmailOutcome = { _, _ in
        throw PlainpostError.validationFailed("Sending isn't available.")
    }
    /// The sender's messages in the Inbox, every account's in the session. The runtime sets it.
    var existingInboxMessageIDs: @MainActor (_ address: String) -> [String] = { _ in [] }
    /// Marks messages Done as one batch, with Done's toast and Undo. The root view sets it.
    var markDone: @MainActor (_ messageIDs: [String]) -> Void = { _ in }
    /// Opens a page in the browser.
    var openURL: @MainActor (URL) -> Void = { url in
        #if canImport(AppKit)
        NSWorkspace.shared.open(url)
        #elseif canImport(UIKit)
        UIApplication.shared.open(url)
        #endif
    }

    private let http: any UnsubscribeHTTPClient
    private let now: () -> Date
    /// `isUnsubscribed` answers by address, read once each: menus and the header ask on every
    /// redraw. Forgotten on every store change signal, so another window's unsubscribe shows.
    private var knownUnsubscribed: [String: Bool] = [:]
    private var storeChanges: AnyCancellable?

    init(
        http: any UnsubscribeHTTPClient = UnsubscribeClient(),
        now: @escaping () -> Date = Date.init,
        storeChanges: AnyPublisher<MailStoreChangeScope, Never> = MailStoreChangeSignal.mainThreadPublisher()
    ) {
        self.http = http
        self.now = now
        // Remembering an unsubscribe posts `.all`.
        self.storeChanges = storeChanges.sink { [weak self] scope in
            guard scope == .all else { return }
            MainActor.assumeIsolated { self?.knownUnsubscribed.removeAll() }
        }
    }

    /// Whether Unsubscribe is offered for `messageID` from `sender`.
    func offers(messageID: String, sender: String) -> Bool {
        UnsubscribePlan.offers(listUnsubscribe(messageID), isUnsubscribed: hasUnsubscribed(Self.normalized(sender)))
    }

    private func hasUnsubscribed(_ address: String) -> Bool {
        if let known = knownUnsubscribed[address] { return known }
        let answer = isUnsubscribed(address)
        knownUnsubscribed[address] = answer
        return answer
    }

    /// Shows the confirmation sheet; none when Unsubscribe isn't offered.
    func begin(messageID: String, sender: String) {
        guard sheet?.isWorking != true else { return }
        let address = Self.normalized(sender)
        guard let links = listUnsubscribe(messageID), !hasUnsubscribed(address),
              let method = UnsubscribePlan.method(for: links) else {
            sheet = nil
            return
        }
        sheet = UnsubscribeSheetModel(messageID: messageID, sender: address, method: method, fallbackURL: links.httpsURL)
    }

    func cancel() {
        guard sheet?.isWorking != true else { return }
        sheet = nil
    }

    /// Unsubscribes as the sheet said, with the sheet up and working until the outcome is
    /// known. Success is remembered and, with `markExistingDone`, the sender's Inbox mail is
    /// marked Done; a failure changes nothing and says so.
    func confirm(markExistingDone: Bool) async {
        guard var sheet, !sheet.isWorking else { return }
        sheet.isWorking = true
        self.sheet = sheet
        defer { if self.sheet?.id == sheet.id { self.sheet = nil } }
        var title = "Unsubscribed from \(sheet.sender)"
        switch sheet.method {
        case .oneClick(let url):
            guard await http.postOneClick(url) == .unsubscribed else { return showFailure(sheet) }
        case .mailto(let url):
            guard let email = UnsubscribeEmail(mailto: url), let accountID = accountID(sheet.messageID) else {
                return showFailure(sheet)
            }
            do {
                if try await sendEmail(email, accountID) == .uncertain { title = "Unsubscribe email sent" }
            } catch {
                Self.logger.error("Unsubscribe email failed: \(error.localizedDescription, privacy: .public)")
                return showFailure(sheet)
            }
        case .browser(let url):
            openURL(url)
        }
        remember(sheet)
        if markExistingDone {
            let ids = existingInboxMessageIDs(sheet.sender)
            if !ids.isEmpty { markDone(ids) }
        }
        // The browser is its own answer: whether the page unsubscribed isn't known here.
        if case .browser = sheet.method { return }
        show(title: title, openURL: nil)
    }

    /// A status line in the same toast, for a sender action with no Undo (Move to Important,
    /// Move to Split).
    func showStatus(_ title: String) {
        show(title: title, openURL: nil)
    }

    /// The failure toast's Open link.
    func openFailedLink() {
        guard let url = toast?.openURL else { return }
        dismissToast()
        openURL(url)
    }

    /// The toast went (its time was up, it was dismissed or replaced in the window's toast slot).
    func dismissToast() {
        toast = nil
    }

    /// The unsubscribe already happened, so a failure to remember it is only logged: the
    /// offer then stays until it is remembered.
    private func remember(_ sheet: UnsubscribeSheetModel) {
        do {
            try markUnsubscribed(sheet.sender, sheet.method.storedName, now())
            knownUnsubscribed[sheet.sender] = true
        } catch {
            Self.logger.error("Couldn't remember an unsubscribe: \(error.localizedDescription, privacy: .public)")
        }
    }

    private func showFailure(_ sheet: UnsubscribeSheetModel) {
        show(title: "Couldn't unsubscribe automatically", openURL: sheet.fallbackURL)
    }

    /// Shows the toast until the window's toast slot lets it go (`dismissToast`).
    private func show(title: String, openURL: URL?) {
        toast = UnsubscribeToast(title: title, openURL: openURL)
    }

    private static func normalized(_ address: String) -> String {
        EmailAddress.normalized(address)
    }
}
