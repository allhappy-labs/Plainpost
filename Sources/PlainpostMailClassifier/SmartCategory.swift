import Foundation

/// Addresses no person reads.
public enum AutomatedAddress {
    /// `no-reply@…`, `noreply@…`, and notification senders such as `notifications@github.com`.
    public static func isNoReply(_ address: String) -> Bool {
        let sender = address.lowercased()
        if sender.contains("no-reply") || sender.contains("noreply") { return true }
        let localPart = sender.split(separator: "@", maxSplits: 1).first.map(String.init) ?? sender
        return ["notification", "notifications", "notify", "alerts", "alert"].contains(localPart)
    }

    /// Also the addresses replies are relayed through, such as `reply@reply.github.com`: a person
    /// may read what lands there, but can't be invited to anything at it.
    public static func isNotAPerson(_ address: String) -> Bool {
        if isNoReply(address) { return true }
        let parts = address.lowercased().split(separator: "@", maxSplits: 1).map(String.init)
        guard parts.count == 2 else { return false }
        let local = parts[0], firstDomainLabel = parts[1].split(separator: ".").first.map(String.init) ?? ""
        return local == "reply" || local.hasPrefix("reply+") || ["reply", "notifications", "bounce", "bounces"].contains(firstDomainLabel)
    }
}

public enum SmartCategory: String, CaseIterable, Codable, Sendable {
    case personal
    case notification
    case newsletter
    case receipt
    case security
    case finance
    case travel
    case support
    case social
    case system
    case invitation
    case invitationResponse = "invitation_response"
    case unknown
}

public struct CategoryInput: Equatable, Sendable {
    public let from: String
    public let subject: String
    public let headers: [String: String]
    public let bodyPreview: String

    public init(from: String, subject: String, headers: [String: String], bodyPreview: String) {
        self.from = from
        self.subject = subject
        self.headers = headers
        self.bodyPreview = bodyPreview
    }
}

public struct CategoryResult: Equatable, Sendable {
    public let category: SmartCategory
    public let confidence: Double
    public let reason: String

    public init(category: SmartCategory, confidence: Double, reason: String) {
        self.category = category
        self.confidence = confidence
        self.reason = reason
    }
}

public struct SmartCategoryClassifier: Sendable {
    public init() {}

    /// The headers `classify` reads, under their names, leaving out the ones a message
    /// doesn't have. Direct sync, the Node mirror and the Node authority pass the same.
    public static func headers(listUnsubscribe: String?, precedence: String?, autoSubmitted: String?) -> [String: String] {
        var headers: [String: String] = [:]
        headers["List-Unsubscribe"] = listUnsubscribe
        headers["Precedence"] = precedence
        headers["Auto-Submitted"] = autoSubmitted
        return headers
    }

    public func classify(_ input: CategoryInput) -> CategoryResult {
        let headers = Dictionary(uniqueKeysWithValues: input.headers.map { key, value in
            (key.lowercased(), value.lowercased())
        })
        let sender = input.from.lowercased()
        let subject = input.subject.lowercased()
        let body = input.bodyPreview.lowercased()

        // Notifications and receipts first: many carry List-Unsubscribe too (GitHub, shops),
        // which only makes a newsletter when nothing stronger matched.
        if isAutoSubmitted(headers["auto-submitted"]) || isAutomatedSender(sender) {
            return CategoryResult(category: .notification, confidence: 0.86, reason: "Automated sender or header indicates notification mail.")
        }

        if subject.contains("receipt") || subject.contains("invoice") || body.contains("order confirmation") {
            return CategoryResult(category: .receipt, confidence: 0.78, reason: "Receipt or order wording found.")
        }

        if headers["list-unsubscribe"] != nil {
            return CategoryResult(category: .newsletter, confidence: 0.9, reason: "List-Unsubscribe header indicates subscription mail.")
        }

        if headers["precedence"]?.contains("bulk") == true {
            return CategoryResult(category: .newsletter, confidence: 0.82, reason: "Bulk precedence indicates subscription or marketing mail.")
        }

        if isHumanLike(sender: sender) {
            return CategoryResult(category: .personal, confidence: 0.72, reason: "Sender looks like a person rather than an automated source.")
        }

        return CategoryResult(category: .unknown, confidence: 0.4, reason: "No high-confidence local rule matched.")
    }

    /// RFC 3834: `no` is what a person's mail says; any other value is automated.
    private func isAutoSubmitted(_ value: String?) -> Bool {
        guard let value = value?.trimmingCharacters(in: .whitespaces), !value.isEmpty else { return false }
        return value != "no"
    }

    private func isAutomatedSender(_ sender: String) -> Bool { AutomatedAddress.isNoReply(sender) }

    private func isHumanLike(sender: String) -> Bool {
        let localPart = sender.split(separator: "@", maxSplits: 1).first.map(String.init) ?? sender
        if localPart.contains("-") || localPart.contains("_") || localPart.contains(".") {
            return true
        }

        let automatedWords = ["news", "newsletter", "support", "billing", "security", "alerts", "notify", "notification", "system"]
        if automatedWords.contains(where: { localPart.contains($0) }) {
            return false
        }

        return localPart.allSatisfy { $0.isLetter } && (3...32).contains(localPart.count)
    }
}
