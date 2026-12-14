import Foundation
import PlainpostNodeTransport

extension NodeEndpointURL {
    /// A server address as a person types it (Reconnect, Use a Recovery Key; both apps): surrounding space and
    /// trailing slashes go, any case reads, a missing scheme is https and a missing port 443. Nil for anything
    /// that still isn't a Node address.
    public static func typed(_ text: String) -> NodeEndpointURL? {
        var value = text.trimmingCharacters(in: .whitespacesAndNewlines)
        while value.hasSuffix("/") { value.removeLast() }
        guard !value.isEmpty, !value.contains(where: \.isWhitespace) else { return nil }
        if !value.lowercased().hasPrefix("https://"), !value.contains("://") { value = "https://" + value }
        // A Node address is a scheme, a host and a port: none of it is case-sensitive.
        value = value.lowercased()
        if let endpoint = try? NodeEndpointURL(value) { return endpoint }
        return try? NodeEndpointURL(value + ":443")
    }
}
