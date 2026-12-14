import Foundation

/// Who a sender's avatar without a picture shows: the name or address the app and every
/// notification derive the same way (initials, a brand glyph for a few services, a stable hue).
/// The app's `MailSenderIdentity` is this plus SwiftUI colours, so the notification extension's
/// monogram is the one the mail list draws. Local only: it never resolves anything remote.
public struct SenderMonogram: Equatable, Sendable {
    public enum Brand: Equatable, Sendable {
        case homegate
        case github
        case slack
        case linear
        case none

        public init(domain: String, candidate: String) {
            let identity = "\(domain) \(candidate)".lowercased()
            let normalizedCandidate = candidate.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            if domain == "homegate.ch" || domain.hasSuffix(".homegate.ch") || identity.contains("homegate") {
                self = .homegate
            } else if domain == "github.com" || domain.hasSuffix(".github.com") || normalizedCandidate == "github" {
                self = .github
            } else if domain == "slack.com" || domain.hasSuffix(".slack.com") || normalizedCandidate == "slack" {
                self = .slack
            } else if domain == "linear.app" || domain.hasSuffix(".linear.app") || normalizedCandidate == "linear" {
                self = .linear
            } else {
                self = .none
            }
        }

        public var label: String? {
            switch self {
            case .homegate: "Homegate"
            case .github: "GitHub"
            case .slack: "Slack"
            case .linear: "Linear"
            case .none: nil
            }
        }

        /// The SF Symbol drawn instead of initials.
        public var symbol: String? {
            switch self {
            case .homegate: "house.fill"
            case .github: "chevron.left.forwardslash.chevron.right"
            case .slack: "bubble.left.and.bubble.right.fill"
            case .linear: "line.3.horizontal.decrease.circle.fill"
            case .none: nil
            }
        }

        /// The brand's (lighter, deeper) sRGB colours; nil for `.none` (the palette's then).
        public var colors: (light: UInt32, deep: UInt32)? {
            switch self {
            case .homegate: (0x16A3D6, 0x1769E0)
            case .github: (0x4B5563, 0x1F2937)
            case .slack: (0x7C3AED, 0x4C1D95)
            case .linear: (0x64748B, 0x334155)
            case .none: nil
            }
        }
    }

    public let address: String
    public let displayName: String
    public let initials: String
    public let brand: Brand
    public let paletteIndex: Int

    public init(sender: String, displayName: String? = nil) {
        let parsedAddress = Self.address(from: sender)
        let domain = Self.domain(from: parsedAddress)
        let suppliedName = displayName?.trimmingCharacters(in: .whitespacesAndNewlines)
        let resolvedBrand = Brand(domain: domain, candidate: suppliedName ?? parsedAddress)
        let localPart = parsedAddress.split(separator: "@", maxSplits: 1).first.map(String.init) ?? parsedAddress
        let isAutomated = ["noreply", "no-reply", "notifications", "notification", "mailer-daemon"].contains(localPart.lowercased())
        let fallback = resolvedBrand.label
            ?? (isAutomated ? Self.domainLabel(domain) : Self.humanized(localPart))

        self.address = parsedAddress
        self.displayName = (suppliedName?.isEmpty == false ? suppliedName! : fallback)
        self.initials = Self.initials(from: self.displayName)
        self.brand = resolvedBrand
        self.paletteIndex = Self.paletteIndex(address: parsedAddress, displayName: self.displayName)
    }

    /// The sender's hue: by the whole address (people at one company each get their own, as
    /// they did not when it went by the domain), else by the name.
    public static func paletteIndex(address: String, displayName: String) -> Int {
        let key = address.lowercased()
        let seed = Self.stableHash(key.isEmpty ? displayName.lowercased() : key)
        return Int(seed % UInt64(palettes.count))
    }

    /// Nine hues spread round the wheel, each as (lighter, deeper) sRGB: the tinted disc takes the
    /// deeper at 16% in the light and the lighter at 26% in the dark, so two people in a thread
    /// rarely share one. Each address keeps its hue everywhere (the reader, the contact column,
    /// compose's From, its notifications). No violet or grape: beside the blue accent they read as
    /// a stray second accent (r8 panel on compose's violet From avatar).
    public static let palettes: [(light: UInt32, deep: UInt32)] = [
        (0x20C997, 0x087F5B), // teal
        (0x51CF66, 0x2B8A3E), // green
        (0xFF6B6B, 0xC92A2A), // red
        (0x3BC9DB, 0x0B7285), // cyan
        (0xFCC419, 0x9C6B00), // amber
        (0x94D82D, 0x5C940D), // lime
        (0xF06595, 0xC2255C), // pink
        (0x4C8DF6, 0x1F5FC9), // blue
        (0xFF922B, 0xD9480F), // orange
    ]

    /// The brand's colours, else the palette's for this sender.
    public var colors: (light: UInt32, deep: UInt32) {
        brand.colors ?? Self.palettes[paletteIndex]
    }

    /// The letters an avatar of `size` shows: two don't fit a small one ("NW" came out "N…"
    /// at 18 pt), so it shows the first.
    public func avatarInitials(size: Double) -> String {
        size < 24 ? String(initials.prefix(1)) : initials
    }

    public static func address(from value: String) -> String {
        let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        if let start = trimmed.lastIndex(of: "<"),
           let end = trimmed[trimmed.index(after: start)...].firstIndex(of: ">") {
            return String(trimmed[trimmed.index(after: start)..<end]).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return trimmed
    }

    private static func domain(from address: String) -> String {
        address.split(separator: "@", maxSplits: 1).dropFirst().first.map { String($0).lowercased() } ?? ""
    }

    private static func domainLabel(_ domain: String) -> String {
        let parts = domain.split(separator: ".").map(String.init)
        let ignored = Set(["mail", "email", "notifications", "notification", "updates", "news"])
        let candidate = parts.first(where: { !ignored.contains($0.lowercased()) }) ?? parts.first ?? "Sender"
        return humanized(candidate)
    }

    private static func humanized(_ value: String) -> String {
        let words = value.split(whereSeparator: { !$0.isLetter && !$0.isNumber }).map(String.init)
        guard !words.isEmpty else { return "Sender" }
        return words.map { word in
            word.count <= 4 && word == word.uppercased() ? word : word.prefix(1).uppercased() + word.dropFirst()
        }.joined(separator: " ")
    }

    private static func initials(from value: String) -> String {
        let words = value.split(whereSeparator: { !$0.isLetter && !$0.isNumber })
        if words.count >= 2 {
            return String(words[0].prefix(1) + words[1].prefix(1)).uppercased()
        }
        return String(value.prefix(2)).uppercased()
    }

    /// FNV-1a, then SplitMix64's finalizer: stable across launches (unlike `hashValue`), and
    /// addresses that differ only before a shared domain still land far apart in the palette.
    private static func stableHash(_ value: String) -> UInt64 {
        let fnv = value.utf8.reduce(0xCBF2_9CE4_8422_2325 as UInt64) { ($0 ^ UInt64($1)) &* 0x0000_0100_0000_01B3 }
        var z = fnv &+ 0x9E37_79B9_7F4A_7C15
        z = (z ^ (z >> 30)) &* 0xBF58_476D_1CE4_E5B9
        z = (z ^ (z >> 27)) &* 0x94D0_49BB_1331_11EB
        return z ^ (z >> 31)
    }
}
