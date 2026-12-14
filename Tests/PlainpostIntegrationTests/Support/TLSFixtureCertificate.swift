import Foundation

/// A TLS fixture's self-signed certificate. The core checks the host against the SAN (Go ignores
/// the CN), so it names 127.0.0.1; its DER is the test anchor the client trusts it with
/// (`CoreSMTPClient.trustAnchorsDER`).
enum TLSFixtureCertificate {
    /// The openssl arguments that write a one-day self-signed certificate for 127.0.0.1.
    static func opensslArguments(certificate: URL, key: URL) -> [String] {
        [
            "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", key.path, "-out", certificate.path,
            "-days", "1", "-subj", "/CN=localhost",
            "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost",
        ]
    }

    /// The DER bytes of a PEM certificate file.
    static func der(fromPEM url: URL) throws -> Data {
        let pem = try String(contentsOf: url, encoding: .utf8)
        let body = pem.components(separatedBy: "\n")
            .filter { !$0.hasPrefix("-----") }
            .joined()
        guard let der = Data(base64Encoded: body, options: .ignoreUnknownCharacters) else {
            throw CocoaError(.fileReadCorruptFile)
        }
        return der
    }
}
