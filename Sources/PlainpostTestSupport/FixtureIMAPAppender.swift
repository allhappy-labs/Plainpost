import Foundation
import Network
import Security

/// Puts a message on a test IMAP server, as new mail arriving from elsewhere: LOGIN, APPEND to
/// a mailbox, LOGOUT, over implicit TLS trusting only `anchorDER` (the Go core's debug IMAP
/// fixture, `DebugStartIMAPFixture`). Test code only: the apps' IMAP is the Go core's since
/// phase 4 (P4-g deleted the Swift client), and this speaks just enough IMAP to deliver.
public enum FixtureIMAPAppender {
    public enum Failure: Error, Equatable {
        case connection(String)
        case refused(String)
        case closed
    }

    public static func append(
        host: String, port: UInt16, anchorDER: Data, username: String, password: String,
        mailbox: String = "INBOX", message: String, timeout: TimeInterval = 15
    ) async throws {
        let session = try await Session.open(host: host, port: port, anchorDER: anchorDER, timeout: timeout)
        defer { session.cancel() }
        _ = try await session.readLine() // greeting
        try await session.command("a1 LOGIN \(quoted(username)) \(quoted(password))", tag: "a1")
        let literal = Data(message.utf8)
        try await session.send("a2 APPEND \(quoted(mailbox)) {\(literal.count)}\r\n")
        let continuation = try await session.readLine()
        guard continuation.hasPrefix("+") else { throw Failure.refused(continuation) }
        try await session.send(literal + Data("\r\n".utf8))
        try await session.awaitTagged("a2")
        try? await session.command("a3 LOGOUT", tag: "a3")
    }

    private static func quoted(_ value: String) -> String {
        "\"" + value.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\""
    }

    private final class Session: @unchecked Sendable {
        private let connection: NWConnection
        private let queue = DispatchQueue(label: "FixtureIMAPAppender")
        private var buffer = Data()
        private let timeout: TimeInterval

        private init(connection: NWConnection, timeout: TimeInterval) {
            self.connection = connection
            self.timeout = timeout
        }

        static func open(host: String, port: UInt16, anchorDER: Data, timeout: TimeInterval) async throws -> Session {
            let tls = NWProtocolTLS.Options()
            guard let anchor = SecCertificateCreateWithData(nil, anchorDER as CFData) else {
                throw Failure.connection("The fixture's certificate isn't DER.")
            }
            sec_protocol_options_set_verify_block(tls.securityProtocolOptions, { _, trustRef, complete in
                let trust = sec_trust_copy_ref(trustRef).takeRetainedValue()
                SecTrustSetPolicies(trust, SecPolicyCreateSSL(true, host as CFString))
                SecTrustSetAnchorCertificates(trust, [anchor] as CFArray)
                SecTrustSetAnchorCertificatesOnly(trust, true)
                complete(SecTrustEvaluateWithError(trust, nil))
            }, DispatchQueue(label: "FixtureIMAPAppender.verify"))
            let connection = NWConnection(
                host: NWEndpoint.Host(host), port: NWEndpoint.Port(rawValue: port)!,
                using: NWParameters(tls: tls))
            let session = Session(connection: connection, timeout: timeout)
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                let resumed = Resumed()
                connection.stateUpdateHandler = { state in
                    switch state {
                    case .ready:
                        if resumed.claim() { continuation.resume() }
                    case .failed(let error), .waiting(let error):
                        if resumed.claim() { continuation.resume(throwing: Failure.connection("\(error)")) }
                    case .cancelled:
                        if resumed.claim() { continuation.resume(throwing: Failure.closed) }
                    default:
                        break
                    }
                }
                connection.start(queue: session.queue)
            }
            return session
        }

        func cancel() { connection.cancel() }

        func send(_ text: String) async throws { try await send(Data(text.utf8)) }

        func send(_ data: Data) async throws {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                connection.send(content: data, completion: .contentProcessed { error in
                    if let error { continuation.resume(throwing: Failure.connection("\(error)")) } else { continuation.resume() }
                })
            }
        }

        func command(_ line: String, tag: String) async throws {
            try await send(line + "\r\n")
            try await awaitTagged(tag)
        }

        func awaitTagged(_ tag: String) async throws {
            while true {
                let line = try await readLine()
                guard line.hasPrefix(tag + " ") else { continue }
                guard line.dropFirst(tag.count + 1).uppercased().hasPrefix("OK") else { throw Failure.refused(line) }
                return
            }
        }

        func readLine() async throws -> String {
            let deadline = Date().addingTimeInterval(timeout)
            while true {
                if let range = buffer.range(of: Data("\r\n".utf8)) {
                    let line = String(decoding: buffer[buffer.startIndex..<range.lowerBound], as: UTF8.self)
                    buffer.removeSubrange(buffer.startIndex..<range.upperBound)
                    return line
                }
                guard Date() < deadline else { throw Failure.connection("timed out") }
                let chunk: Data = try await withCheckedThrowingContinuation { continuation in
                    connection.receive(minimumIncompleteLength: 1, maximumLength: 65_536) { data, _, isComplete, error in
                        if let error { return continuation.resume(throwing: Failure.connection("\(error)")) }
                        if let data, !data.isEmpty { return continuation.resume(returning: data) }
                        continuation.resume(throwing: isComplete ? Failure.closed : Failure.connection("no data"))
                    }
                }
                buffer.append(chunk)
            }
        }
    }

    private final class Resumed: @unchecked Sendable {
        private let lock = NSLock()
        private var done = false
        func claim() -> Bool { lock.withLock { defer { done = true }; return !done } }
    }
}
