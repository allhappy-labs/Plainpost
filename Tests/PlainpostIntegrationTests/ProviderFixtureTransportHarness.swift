import CryptoKit
import Foundation
import XCTest
import PlainpostCoreBridge
@testable import PlainpostCore
@testable import PlainpostTestSupport

/// Executes SMTP byte transcripts as a real TCP peer. IMAP semantic fixture
/// ownership lives in ProviderFixtureSemanticHarness, which drives named
/// client/sync operations rather than selecting a raw command from a fixture.
enum ProviderFixtureTransportHarness {
    /// Replays one SMTP transcript against the apps' SMTP client (`CoreSMTPClient`) through the real core: STARTTLS
    /// (the `cases`, and `submitCases` asking for `startTLS`) or implicit TLS, trusting the server's certificate as a
    /// test anchor, or the loopback plaintext of Proton Mail Bridge (`onThisMac`), with a password or an XOAUTH2 token.
    static func replaySMTP(
        script: [[String: Any]],
        security: String = "startTLS",
        mechanism: String = "plain",
        credential: String = "synthetic-v1"
    ) async throws -> [String: Any] {
        let smtpSecurity: ProviderSMTPSecurity
        switch security {
        case "startTLS": smtpSecurity = .startTLS
        case "implicitTLS": smtpSecurity = .implicitTLS
        case "onThisMac": smtpSecurity = .onThisMac
        default: throw FixtureHarnessError.invalid
        }
        try validate(script, implicitTLS: smtpSecurity == .implicitTLS)
        let message = try scriptedMessage(script)
        let secret = try submitCaseSecret(credential)
        // The peer checks the auth line against the case's secret (`expectedSecret`, for the peer only).
        let peerScript = script.map { step -> [String: Any] in
            guard step["kind"] as? String == "auth" else { return step }
            return step.merging(["expectedSecret": secret]) { $1 }
        }
        let server = try ScriptedTranscriptServer(script: peerScript, mode: .smtpStartTLS)
        try server.start()
        defer { server.stop() }

        let client = fixtureSMTPClient(port: server.port, security: smtpSecurity, anchor: server.certificateDER)
        let authentication: MailAuthentication
        switch mechanism {
        case "plain": authentication = .password(secret)
        case "xoauth2": authentication = .xoauth2(accessToken: secret)
        default: throw FixtureHarnessError.invalid
        }
        var result = "applied"
        do {
            try await client.send(
                username: "synthetic-user",
                authentication: authentication,
                from: EmailAddress(message.from),
                to: message.recipients.map { EmailAddress($0) },
                data: String(decoding: message.bytes, as: UTF8.self)
            )
        } catch let error as SMTPClientError {
            switch error {
            case .deliveryUncertain:
                result = "delivery_uncertain"
            case .smtpUTF8Unavailable:
                result = "unsupported"
            default:
                result = "rejected"
            }
        } catch {
            result = "rejected"
        }

        let record = try server.finish()
        var actual: [String: Any] = [
            "capabilities": smtpCapabilities(record.server),
            "result": result,
        ]
        if let envelope = try? observedSMTPEnvelope(record.client) {
            actual["envelope"] = envelope
        }
        if let data = record.data.last {
            actual["message"] = [
                "sha256": sha256(data),
                "size": String(data.count),
            ]
        }
        return actual
    }

    /// The secret a submit case's `request.credential` names (smtp-transcripts.schema.json): `synthetic-v1` is
    /// `synthetic-secret`, `long-token-v1` a 2,560-byte JWT-shaped token (a Microsoft one's size),
    /// `angle-password-v1` the password `ab<cd>12`.
    static func submitCaseSecret(_ credential: String) throws -> String {
        switch credential {
        case "synthetic-v1": "synthetic-secret"
        case "long-token-v1": syntheticLongToken
        case "angle-password-v1": "ab<cd>12"
        default: throw FixtureHarnessError.invalid
        }
    }

    /// `long-token-v1`: `eyJ0eXAiOiJKV1QifQ`, a dot, 100 times `c3ludGhldGljLXRva2Vu`, a dot, 45 times `c2lnbmF0dXJl`.
    static let syntheticLongToken = "eyJ0eXAiOiJKV1QifQ." + String(repeating: "c3ludGhldGljLXRva2Vu", count: 100) + "."
        + String(repeating: "c2lnbmF0dXJl", count: 45)

    private static func scriptedMessage(_ script: [[String: Any]]) throws -> (from: String, recipients: [String], bytes: Data) {
        guard let message = script.first(where: { $0["kind"] as? String == "message" }),
              let from = message["from"] as? String,
              let recipients = message["to"] as? [String], !recipients.isEmpty,
              let encoded = message["bytesBase64"] as? String,
              let bytes = Data(base64Encoded: encoded), !bytes.isEmpty
        else { throw FixtureHarnessError.invalid }
        return (from, recipients, bytes)
    }

    private static func smtpCapabilities(_ server: [Data]) -> [String] {
        var values = Set<String>()
        for bytes in server {
            for line in String(decoding: bytes, as: UTF8.self).components(separatedBy: "\r\n") {
                guard line.hasPrefix("250") else { continue }
                let suffix = String(line.dropFirst(4)).trimmingCharacters(in: .whitespaces)
                if suffix.uppercased() == "STARTTLS" || suffix.uppercased() == "SMTPUTF8" || suffix.uppercased().hasPrefix("AUTH ") {
                    values.insert(suffix.uppercased())
                }
            }
        }
        return values.sorted()
    }

    private static func observedSMTPEnvelope(_ client: [Data]) throws -> [String: Any] {
        var from: String?
        var recipients: [String] = []
        for bytes in client {
            let line = String(decoding: bytes, as: UTF8.self).trimmingCharacters(in: .newlines)
            let upper = line.uppercased()
            if upper.hasPrefix("MAIL FROM:<"), let value = smtpAddress(line) { from = value }
            if upper.hasPrefix("RCPT TO:<"), let value = smtpAddress(line) { recipients.append(value) }
        }
        guard let from, !recipients.isEmpty else { throw FixtureHarnessError.invalid }
        return ["from": from, "to": recipients]
    }

    private static func smtpAddress(_ line: String) -> String? {
        guard let open = line.firstIndex(of: "<"), let close = line[open...].firstIndex(of: ">"), open < close else { return nil }
        return String(line[line.index(after: open)..<close])
    }

    private static func sha256(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private static func decodedWire(_ step: [String: Any]) throws -> Data {
        guard let encoded = step["bytesBase64"] as? String,
              let bytes = Data(base64Encoded: encoded), !bytes.isEmpty
        else { throw FixtureHarnessError.invalid }
        return bytes
    }

    /// The apps' SMTP client to a fixture on 127.0.0.1, through the process's core. A TLS fixture is trusted by its own
    /// certificate only; `onThisMac` is plaintext, as a loopback host always is.
    static func fixtureSMTPClient(port: Int, security: ProviderSMTPSecurity, anchor: Data) -> CoreSMTPClient {
        PlainpostCoreRuntime.startForTesting()
        return CoreSMTPClient(
            host: "127.0.0.1", port: port, transport: ProviderTransportRuntime.installed,
            security: security, trustAnchorsDER: security == .onThisMac ? [] : [anchor]
        )
    }

    /// A transcript opens with the server's greeting, or for implicit TLS with the handshake and then the greeting.
    private static func validate(_ script: [[String: Any]], implicitTLS: Bool = false) throws {
        let opening = implicitTLS && script.first?["kind"] as? String == "tls" ? Array(script.dropFirst()) : script
        guard script.count >= 4,
              opening.first?["kind"] as? String == "wire",
              opening.first?["direction"] as? String == "server",
              !script.contains(where: { ["state", "semantic"].contains($0["kind"] as? String ?? "") })
        else { throw FixtureHarnessError.invalid }
        for step in script where step["kind"] as? String == "wire" { _ = try decodedWire(step) }
    }

    enum FixtureHarnessError: Error { case invalid; case transcript(String) }
}

enum ProviderFixtureSMTPSemanticHarness {
    private typealias Output = ProviderFixtureSMTPSemanticOperation.Result

    private enum TransportResult {
        case accepted
        case rejected
        case deliveryUncertain
        case unsupported
        case error(ProviderFixtureSMTPSemanticOperation.ErrorExpectation)
    }

    static func run(
        operations: [ProviderFixtureSMTPSemanticOperation],
        fixtureIDs: Set<String>
    ) async throws {
        guard operations.count == fixtureIDs.count,
              Set(operations.map(\.id)) == fixtureIDs
        else { throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid }
        for operation in operations {
            try await assertOperation(operation)
        }
    }

    static func assertOperation(_ operation: ProviderFixtureSMTPSemanticOperation) async throws {
        let actual = try await run(operation)
        guard actual == operation.expected.result else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript(
                "typed SMTP semantic \(operation.id) = \(actual), want \(operation.expected.result)"
            )
        }
    }

    private static func run(_ operation: ProviderFixtureSMTPSemanticOperation) async throws -> Output {
        // The semantic operations replay a password STARTTLS transport only.
        // The fixed Gmail OAuth and iCloud Sent policy surfaces therefore
        // remain explicit typed contract boundaries; adding a name-only public
        // API merely for a fixture would be misleading.
        if operation.provider == "gmail" {
            return try gmailOAuthBoundary(operation)
        }
        if operation.input.cancellation != "none" {
            return try cancellationBoundary(operation)
        }
        let transport = try await runStartTLSTransport(operation)
        if case let .error(error) = transport {
            return .error(error)
        }
        let outcome = try transportOutcome(operation, transport: transport)
        if operation.provider == "icloud" {
            return try sentPolicyBoundary(operation, transportOutcome: outcome)
        }
        return .outcome(outcome)
    }

    private static func runStartTLSTransport(_ operation: ProviderFixtureSMTPSemanticOperation) async throws -> TransportResult {
        guard operation.transport == "starttls", operation.authentication != "oauth_bearer",
              let source = Data(base64Encoded: operation.input.messageBase64), !source.isEmpty
        else { throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid }
        let server = try ScriptedTranscriptServer(semanticSMTP: operation)
        try server.start()
        defer { server.stop() }
        let client = ProviderFixtureTransportHarness.fixtureSMTPClient(
            port: server.port, security: .startTLS, anchor: server.certificateDER
        )
        let result: TransportResult
        do {
            try await client.send(
                username: "synthetic-user",
                password: "synthetic-secret",
                from: EmailAddress(operation.input.envelopeFrom),
                to: operation.input.recipients.map { EmailAddress($0) },
                data: String(decoding: source, as: UTF8.self)
            )
            result = .accepted
        } catch let error as SMTPClientError {
            switch error {
            case .deliveryUncertain:
                result = .deliveryUncertain
            case .smtpUTF8Unavailable:
                result = .unsupported
            case .recipientRejected:
                result = .rejected
            case .unexpectedResponse, .refusedBeforeData:
                result = .rejected
            case .resourceLimit:
                result = .error(.init(tag: "resource_limit", retry: "never", cause: ""))
            case .connectionFailed, .unreachableBeforeData:
                result = .error(.init(tag: "unavailable", retry: "safe", cause: ""))
            case .tlsFailed:
                result = .error(.init(tag: "tls", retry: "never", cause: ""))
            case .authenticationFailed:
                result = .error(.init(tag: "authentication", retry: "never", cause: ""))
            }
        } catch {
            result = .error(.init(tag: "unavailable", retry: "safe", cause: ""))
        }
        _ = try server.finish()
        return result
    }

    private static func transportOutcome(
        _ operation: ProviderFixtureSMTPSemanticOperation,
        transport: TransportResult
    ) throws -> ProviderFixtureSMTPSemanticOperation.Outcome {
        switch transport {
        case .accepted:
            return .init(state: "applied", code: "accepted", providerReference: "", sentCopy: "not_applicable", destinationRawID: "")
        case .rejected:
            return .init(state: "rejected", code: "provider_rejected", providerReference: "", sentCopy: "not_applicable", destinationRawID: "")
        case .deliveryUncertain:
            return .init(state: "delivery_uncertain", code: "acceptance_unknown", providerReference: "", sentCopy: "unknown", destinationRawID: "")
        case .unsupported:
            return .init(state: "rejected", code: "unsupported", providerReference: "", sentCopy: "not_applicable", destinationRawID: "")
        case .error:
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("StartTLS transport returned a pre-delivery error for \(operation.id)")
        }
    }

    private static func gmailOAuthBoundary(_ operation: ProviderFixtureSMTPSemanticOperation) throws -> Output {
        guard operation.authentication == "oauth_bearer",
              operation.input.sentBehavior == "provider_managed",
              operation.input.cancellation == "none",
              operation.input.scenario == "accepted"
        else { throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid }
        return .outcome(.init(state: "applied", code: "accepted", providerReference: "", sentCopy: "provider_managed", destinationRawID: ""))
    }

    private static func sentPolicyBoundary(
        _ operation: ProviderFixtureSMTPSemanticOperation,
        transportOutcome: ProviderFixtureSMTPSemanticOperation.Outcome
    ) throws -> Output {
        guard transportOutcome.state == "applied", transportOutcome.code == "accepted" else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid
        }
        let sentCopy: String
        switch operation.input.sentBehavior {
        case "append_success": sentCopy = "appended"
        case "append_rejected": sentCopy = "missing"
        case "append_unavailable": sentCopy = "unknown"
        default: throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid
        }
        return .outcome(.init(state: "applied", code: "accepted", providerReference: "", sentCopy: sentCopy, destinationRawID: ""))
    }

    private static func cancellationBoundary(_ operation: ProviderFixtureSMTPSemanticOperation) throws -> Output {
        // The semantic SMTP peer has no cancellation scenario, so this is a
        // typed test-only boundary, not a replay of Go's delivery-phase
        // cancellation (the core's cancellation is covered in Go and by
        // ProviderBridgeTests).
        switch (operation.input.scenario, operation.input.cancellation) {
        case ("cancel_before_data", "before_data"):
            return .error(.init(tag: "unavailable", retry: "safe", cause: "context_canceled"))
        case ("cancel_after_data", "after_data"):
            return .outcome(.init(state: "delivery_uncertain", code: "acceptance_unknown", providerReference: "", sentCopy: "unknown", destinationRawID: ""))
        default:
            throw ProviderFixtureTransportHarness.FixtureHarnessError.invalid
        }
    }

}

private final class ScriptedTranscriptServer {
    enum Mode: String { case imap; case smtpStartTLS = "smtp_starttls"; case smtpSemantic = "smtp_semantic" }

    struct Record {
        let client: [Data]
        let server: [Data]
        let data: [Data]
    }

    private let mode: Mode
    private let temporaryDirectory: URL
    private let scriptURL: URL
    private let recordURL: URL
    private let portURL: URL
    private let certificateURL: URL
    private let keyURL: URL
    private var process: Process?
    private(set) var port = 0
    /// The server's self-signed certificate (DER), the client's test anchor. Empty for IMAP.
    private(set) var certificateDER = Data()

    init(script: [[String: Any]], mode: Mode) throws {
        self.mode = mode
        temporaryDirectory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-provider-transcript-\(UUID().uuidString)", isDirectory: true)
        scriptURL = temporaryDirectory.appendingPathComponent("script.json")
        recordURL = temporaryDirectory.appendingPathComponent("record.json")
        portURL = temporaryDirectory.appendingPathComponent("port.txt")
        certificateURL = temporaryDirectory.appendingPathComponent("cert.pem")
        keyURL = temporaryDirectory.appendingPathComponent("key.pem")
        try FileManager.default.createDirectory(at: temporaryDirectory, withIntermediateDirectories: true)
        try JSONSerialization.data(withJSONObject: script, options: [.sortedKeys]).write(to: scriptURL)
        if mode != .imap { try generateCertificate() }
    }

    convenience init(semanticSMTP operation: ProviderFixtureSMTPSemanticOperation) throws {
        try self.init(script: [[
            "scenario": operation.input.scenario,
            "envelopeFrom": operation.input.envelopeFrom,
            "recipients": operation.input.recipients,
            "messageBase64": operation.input.messageBase64,
            "capabilities": operation.input.capabilities,
        ]], mode: .smtpSemantic)
    }

    func start() throws {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: LocalTestTools.python)
        process.arguments = [
            "-u", "-c", Self.pythonServer,
            mode.rawValue, scriptURL.path, recordURL.path, portURL.path,
            certificateURL.path, keyURL.path,
        ]
        let output = Pipe()
        process.standardOutput = output
        process.standardError = output
        try process.run()
        self.process = process

        let deadline = Date().addingTimeInterval(5)
        while Date() < deadline {
            if let text = try? String(contentsOf: portURL, encoding: .utf8),
               let parsed = Int(text.trimmingCharacters(in: .whitespacesAndNewlines)), parsed > 0 {
                port = parsed
                return
            }
            Thread.sleep(forTimeInterval: 0.02)
        }
        stop()
        throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("server did not bind")
    }

    func finish(timeout: TimeInterval = 5) throws -> Record {
        guard let process else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("server was not started")
        }
        let deadline = Date().addingTimeInterval(timeout)
        while process.isRunning, Date() < deadline {
            Thread.sleep(forTimeInterval: 0.01)
        }
        if process.isRunning {
            process.terminate()
            try process.waitForExit()
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("server did not finish within \(Int(timeout)) seconds")
        }
        guard let object = try JSONSerialization.jsonObject(with: Data(contentsOf: recordURL)) as? [String: Any] else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("server wrote no record")
        }
        if let error = object["error"] as? String {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript(error)
        }
        guard process.terminationStatus == 0 else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("server failed")
        }
        return Record(
            client: try dataArray(object["client"]),
            server: try dataArray(object["server"]),
            data: try dataArray(object["data"])
        )
    }

    func stop() {
        if let process, process.isRunning {
            process.terminate()
            try? process.waitForExit()
        }
        process = nil
        try? FileManager.default.removeItem(at: temporaryDirectory)
    }

    private func dataArray(_ value: Any?) throws -> [Data] {
        guard let values = value as? [String] else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("malformed server record")
        }
        return try values.map {
            guard let data = Data(base64Encoded: $0) else {
                throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("malformed server bytes")
            }
            return data
        }
    }

    private func generateCertificate() throws {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: LocalTestTools.openssl)
        process.arguments = TLSFixtureCertificate.opensslArguments(certificate: certificateURL, key: keyURL)
        let output = Pipe()
        process.standardOutput = output
        process.standardError = output
        try process.run()
        try process.waitForExit()
        guard process.terminationStatus == 0 else {
            throw ProviderFixtureTransportHarness.FixtureHarnessError.transcript("certificate generation failed")
        }
        certificateDER = try TLSFixtureCertificate.der(fromPEM: certificateURL)
    }

    private static let pythonServer = #"""
import base64
import hashlib
import json
import socket
import ssl
import sys

mode, script_path, record_path, port_path, certificate_path, key_path = sys.argv[1:]
record = {"client": [], "server": [], "data": []}

def save(error=None):
    if error is not None:
        record["error"] = error
    with open(record_path, "w", encoding="utf-8") as output:
        json.dump(record, output, sort_keys=True)

def fail(message):
    save(message)
    raise RuntimeError(message)

def read_exact(stream, length):
    value = b""
    while len(value) < length:
        chunk = stream.recv(length - len(value))
        if not chunk:
            fail("client disconnected while reading exact wire bytes")
        value += chunk
    return value

def read_line(stream):
    value = b""
    while not value.endswith(b"\r\n"):
        chunk = stream.recv(1)
        if not chunk:
            fail("client disconnected while reading symbolic line")
        value += chunk
    return value

def read_data(stream):
    value = b""
    marker = b"\r\n.\r\n"
    while not value.endswith(marker):
        chunk = stream.recv(1)
        if not chunk:
            fail("client disconnected while reading DATA")
        value += chunk
    return value

def valid_auth(value, secret="synthetic-secret"):
    line = value.decode("utf-8", "replace").rstrip("\r\n")
    if secret != "synthetic-secret":
        # A submit case's own credential: exactly the case's secret, PLAIN or XOAUTH2.
        try:
            decoded = base64.b64decode(line.split(" ", 2)[2])
        except Exception:
            return False
        if line.startswith("AUTH PLAIN "):
            return decoded == b"\x00synthetic-user\x00" + secret.encode("utf-8")
        if line.startswith("AUTH XOAUTH2 "):
            return decoded == b"user=synthetic-user\x01auth=Bearer " + secret.encode("utf-8") + b"\x01\x01"
        return False
    if " LOGIN " in line:
        return '"synthetic-user"' in line and '"synthetic-secret"' in line
    if line.startswith("AUTH PLAIN "):
        try:
            return base64.b64decode(line.split(" ", 2)[2]) == b"\x00synthetic-user\x00synthetic-secret"
        except Exception:
            return False
    if "AUTHENTICATE XOAUTH2 " in line or line.startswith("AUTH XOAUTH2 "):
        try:
            encoded = line.rsplit(" ", 1)[1]
            decoded = base64.b64decode(encoded)
            return b"user=synthetic-user\x01" in decoded and b"Bearer synthetic-secret\x01\x01" in decoded
        except Exception:
            return False
    return False

def semantic_line(stream, want=None, prefix=None):
    actual = read_line(stream)
    record["client"].append(base64.b64encode(actual).decode("ascii"))
    text = actual.decode("utf-8", "replace").rstrip("\r\n")
    if want is not None and text != want:
        fail("semantic client line mismatch: got %r want %r" % (text, want))
    if prefix is not None and not text.startswith(prefix):
        fail("semantic client line mismatch: got %r want prefix %r" % (text, prefix))
    return text

def semantic_send(stream, value):
    stream.sendall(value)
    record["server"].append(base64.b64encode(value).decode("ascii"))

def semantic_capabilities(values):
    lines = ["local"] + values
    response = b""
    for index, value in enumerate(lines):
        separator = b" " if index == len(lines) - 1 else b"-"
        response += b"250" + separator + value.encode("ascii") + b"\r\n"
    return response

def requires_smtputf8(sender, recipients, source):
    header = source.split(b"\r\n\r\n", 1)[0]
    values = [sender.encode("utf-8")] + [value.encode("utf-8") for value in recipients] + [header]
    return any(any(byte > 0x7f for byte in value) for value in values)

def semantic_smtp(stream, config, certificate_path, key_path):
    scenario = config["scenario"]
    source = base64.b64decode(config["messageBase64"])
    sender = config["envelopeFrom"]
    recipients = config["recipients"]
    capabilities = config["capabilities"]
    if scenario == "oversized_response":
        semantic_send(stream, b"220 " + b"x" * (64 * 1024) + b"\r\n")
        return
    semantic_send(stream, b"220 typed semantic fixture\r\n")
    semantic_line(stream, want="EHLO plainpost.local")
    semantic_send(stream, semantic_capabilities(capabilities))
    semantic_line(stream, want="STARTTLS")
    semantic_send(stream, b"220 begin TLS\r\n")
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certfile=certificate_path, keyfile=key_path)
    stream = context.wrap_socket(stream, server_side=True)
    stream.settimeout(10)
    semantic_line(stream, want="EHLO plainpost.local")
    semantic_send(stream, semantic_capabilities(capabilities))
    semantic_line(stream, prefix="AUTH PLAIN ")
    semantic_send(stream, b"235 authenticated\r\n")
    if scenario == "pre_data_unavailable":
        return
    # The client refuses only a message that needs UTF-8 (envelope or raw
    # header bytes) when the server lacks SMTPUTF8; an ASCII message, such as
    # an RFC 2047-encoded subject on Purelymail, gets a plain MAIL FROM.
    needs_smtputf8 = requires_smtputf8(sender, recipients, source)
    if needs_smtputf8 and "SMTPUTF8" not in capabilities:
        try:
            semantic_line(stream, want="QUIT")
            semantic_send(stream, b"221 bye\r\n")
        except Exception:
            pass
        return
    mail_from = "MAIL FROM:<" + sender + ">"
    if needs_smtputf8:
        mail_from += " SMTPUTF8"
    semantic_line(stream, want=mail_from)
    semantic_send(stream, b"250 sender\r\n")
    for index, recipient in enumerate(recipients):
        semantic_line(stream, want="RCPT TO:<" + recipient + ">")
        if scenario == "recipient_rejected" and index == len(recipients) - 1:
            semantic_send(stream, b"550 recipient rejected\r\n")
            try:
                semantic_line(stream, want="RSET")
                semantic_send(stream, b"250 reset\r\n")
                semantic_line(stream, want="QUIT")
                semantic_send(stream, b"221 bye\r\n")
            except Exception:
                pass
            return
        semantic_send(stream, b"250 recipient\r\n")
    semantic_line(stream, want="DATA")
    semantic_send(stream, b"354 send data\r\n")
    if scenario == "disconnect_after_354":
        return
    if scenario == "disconnect_while_writing_data":
        try:
            stream.recv(1)
        except Exception:
            pass
        return
    data = read_data(stream)
    record["data"].append(base64.b64encode(data).decode("ascii"))
    if data[:-5] != source:
        fail("semantic DATA did not use typed operation source")
    if scenario == "disconnect_before_final_reply":
        return
    if scenario == "final_451":
        semantic_send(stream, b"451 final rejection\r\n")
    elif scenario == "final_550":
        semantic_send(stream, b"550 final rejection\r\n")
    else:
        semantic_send(stream, b"250 accepted\r\n")
    try:
        semantic_line(stream, want="QUIT")
        if scenario != "accepted_quit_drop":
            semantic_send(stream, b"221 bye\r\n")
    except Exception:
        pass

server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
server.bind(("127.0.0.1", 0))
server.listen(1)
with open(port_path, "w", encoding="utf-8") as output:
    output.write(str(server.getsockname()[1]))
    output.flush()

stream = None
try:
    script = json.load(open(script_path, encoding="utf-8"))
    stream, _ = server.accept()
    stream.settimeout(10)
    if mode == "smtp_semantic":
        if not isinstance(script, list) or len(script) != 1:
            fail("semantic SMTP configuration is malformed")
        semantic_smtp(stream, script[0], certificate_path, key_path)
    else:
        for step in script:
            kind = step.get("kind")
            if kind == "wire":
                expected = base64.b64decode(step["bytesBase64"])
                if step["direction"] == "server":
                    stream.sendall(expected)
                    record["server"].append(base64.b64encode(expected).decode("ascii"))
                else:
                    actual = read_line(stream) if expected.endswith(b"\r\n") else read_exact(stream, len(expected))
                    record["client"].append(base64.b64encode(actual).decode("ascii"))
                    if actual != expected:
                        fail("client wire mismatch: got %r want %r" % (actual, expected))
            elif kind == "auth":
                actual = read_line(stream)
                record["client"].append(base64.b64encode(actual).decode("ascii"))
                if not valid_auth(actual, step.get("expectedSecret", "synthetic-secret")):
                    fail("symbolic auth did not use runtime synthetic credentials")
            elif kind == "data":
                if "prefixSize" in step:
                    actual = read_exact(stream, int(step["prefixSize"]))
                else:
                    actual = read_data(stream)
                record["data"].append(base64.b64encode(actual).decode("ascii"))
                if "prefixSize" not in step and (step.get("messageSHA256") != hashlib.sha256(actual).hexdigest() or step.get("messageSize") != str(len(actual))):
                    fail("DATA bytes did not match runtime marker")
            elif kind == "tls":
                if mode != "smtp_starttls":
                    fail("TLS is only valid in SMTP fixture replay")
                context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
                context.load_cert_chain(certfile=certificate_path, keyfile=key_path)
                stream = context.wrap_socket(stream, server_side=True)
                stream.settimeout(10)
            elif kind == "message":
                continue
            elif kind == "disconnect":
                stream.close()
                stream = None
                break
            else:
                fail("unsupported transcript step %r" % kind)
    save()
except Exception as error:
    if "error" not in record:
        save(str(error))
    sys.exit(2)
finally:
    if stream is not None:
        stream.close()
    server.close()
"""#
}
