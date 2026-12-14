import Foundation

/// A Sync Node endpoint: an HTTPS origin with an explicit port whose host is a
/// MagicDNS name or a public DNS name. The rule is shared with the Node and the
/// provisioning script through Protocol/node-sync-v1/fixtures/origin-v1.json.
public struct NodeEndpointURL: Equatable, Sendable {
    public let url: URL

    public init(_ canonicalValue: String) throws {
        guard let components = URLComponents(string: canonicalValue),
              components.scheme == "https", components.user == nil, components.password == nil,
              components.path.isEmpty, components.query == nil, components.fragment == nil,
              let host = components.encodedHost, host == host.lowercased(), Self.isOriginHost(host),
              let port = components.port,
              let url = components.url
        else { throw NodeSessionError.invalidValue }
        let expected = "https://\(host):\(port)"
        guard canonicalValue == expected, (1...65535).contains(port) else {
            throw NodeSessionError.invalidValue
        }
        self.url = url
    }

    /// Names that never resolve publicly; a host equal to one, or under one, is local.
    private static let reservedSuffixes = ["localhost", "local", "internal", "home.arpa", "lan", "test"]

    private static func isOriginHost(_ host: String) -> Bool {
        let labels = host.split(separator: ".", omittingEmptySubsequences: false)
        guard labels.count >= 2, host.utf8.count <= 253 else { return false }
        let wellFormed = labels.allSatisfy { label in
            guard !label.isEmpty, label.utf8.count <= 63, label.first != "-", label.last != "-" else { return false }
            return label.utf8.allSatisfy { ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57) || $0 == 45 }
        }
        guard wellFormed, let last = labels.last, !isNumericLabel(last) else { return false }
        return !reservedSuffixes.contains { host == $0 || host.hasSuffix("." + $0) }
    }

    /// A label a URL parser would read as an IPv4 part: all decimal digits, or
    /// 0x followed by hex digits.
    private static func isNumericLabel(_ label: Substring) -> Bool {
        if label.hasPrefix("0x") {
            return label.dropFirst(2).utf8.allSatisfy { ($0 >= 48 && $0 <= 57) || ($0 >= 97 && $0 <= 102) }
        }
        return label.utf8.allSatisfy { $0 >= 48 && $0 <= 57 }
    }
}
