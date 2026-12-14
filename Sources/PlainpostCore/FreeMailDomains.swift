import Foundation

/// Big free-mail providers, where one domain is millions of unrelated people, so Block Domain
/// is never offered for them. One shared list for the message menu and the block sheet.
public enum FreeMailDomains {
    public static let all: Set<String> = [
        "gmail.com", "googlemail.com",
        "outlook.com", "hotmail.com", "hotmail.co.uk", "live.com", "msn.com",
        "icloud.com", "me.com", "mac.com",
        "yahoo.com", "yahoo.co.uk", "yahoo.fr", "yahoo.de", "ymail.com", "rocketmail.com",
        "aol.com",
        "proton.me", "protonmail.com", "pm.me",
        "gmx.com", "gmx.de", "gmx.net", "web.de",
        "mail.com", "zoho.com", "yandex.com", "yandex.ru", "mail.ru",
        "fastmail.com", "tutanota.com", "tuta.io",
    ]

    /// Whether `domain` (any case, with or without a leading "@") is one of them.
    public static func contains(_ domain: String) -> Bool {
        var key = domain.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if key.hasPrefix("@") { key.removeFirst() }
        return all.contains(key)
    }
}
