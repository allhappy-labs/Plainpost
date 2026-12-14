import Darwin
import Foundation
import XCTest
import PlainpostCoreBridge
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

final class SMTPHarnessTests: XCTestCase {
    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testDisconnectAfterDataIsDeliveryUncertainAndNeverRetried() async throws {
        let server = LocalSMTPServer(
            username: "me@example.com",
            password: "secret",
            disconnectAfterData: true
        )
        try await server.start()
        defer { server.stop() }

        let client = loopbackSMTPClient(port: server.port)
        do {
            try await client.send(
                username: "me@example.com",
                password: "secret",
                from: EmailAddress("me@example.com"),
                to: [EmailAddress("alice@example.com")],
                data: "Subject: uncertain\r\n\r\nbody"
            )
            XCTFail("Expected the post-DATA disconnect to be delivery-uncertain")
        } catch {
            XCTAssertEqual(error as? SMTPClientError, .deliveryUncertain)
        }
        let accepted = await server.acceptedMessages()
        XCTAssertEqual(accepted.count, 1)
    }

    /// A server that resets the connection while the message body is still
    /// being written must fail the send with an error. It must never raise
    /// SIGPIPE, which kills the app or PlainpostService (Darwin has no
    /// MSG_NOSIGNAL, so the socket itself must carry SO_NOSIGPIPE).
    func testServerResetDuringDataWriteFailsWithoutSIGPIPE() async throws {
        // Run with the default disposition so the result never depends on a
        // SIG_IGN inherited from the launching shell.
        let previous = signal(SIGPIPE, SIG_DFL)
        defer { signal(SIGPIPE, previous) }

        let listener = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        XCTAssertGreaterThanOrEqual(listener, 0)
        var address = sockaddr_in()
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr = in_addr(s_addr: inet_addr("127.0.0.1"))
        let bound = withUnsafePointer(to: &address) { pointer in
            pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(listener, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        XCTAssertEqual(bound, 0)
        XCTAssertEqual(Darwin.listen(listener, 1), 0)
        var bound4 = sockaddr_in()
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        _ = withUnsafeMutablePointer(to: &bound4) { pointer in
            pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                getsockname(listener, $0, &length)
            }
        }
        let port = Int(UInt16(bigEndian: bound4.sin_port))

        let serverThread = Thread {
            let peer = Darwin.accept(listener, nil, nil)
            guard peer >= 0 else { return }
            func write(_ text: String) {
                _ = Array(text.utf8).withUnsafeBytes { Darwin.send(peer, $0.baseAddress, $0.count, 0) }
            }
            write("220 localhost\r\n")
            var pending = Data()
            var byte: UInt8 = 0
            while Darwin.recv(peer, &byte, 1, 0) == 1 {
                pending.append(byte)
                guard byte == UInt8(ascii: "\n") else { continue }
                let line = String(decoding: pending, as: UTF8.self).uppercased()
                pending.removeAll()
                if line.hasPrefix("EHLO") {
                    write("250-localhost\r\n250 AUTH PLAIN\r\n")
                } else if line.hasPrefix("AUTH") {
                    write("235 ok\r\n")
                } else if line.hasPrefix("DATA") {
                    write("354 go\r\n")
                    break
                } else {
                    write("250 ok\r\n")
                }
            }
            var reset = linger(l_onoff: 1, l_linger: 0)
            _ = setsockopt(peer, SOL_SOCKET, SO_LINGER, &reset, socklen_t(MemoryLayout<linger>.size))
            Darwin.close(peer)
            Darwin.close(listener)
        }
        serverThread.start()

        let client = loopbackSMTPClient(port: port)
        do {
            try await client.send(
                username: "me@example.com",
                password: "secret",
                from: EmailAddress("me@example.com"),
                to: [EmailAddress("alice@example.com")],
                data: "Subject: reset\r\n\r\n" + String(repeating: "x\r\n", count: 4 << 20)
            )
            XCTFail("Expected the reset connection to fail the send")
        } catch {
            // Any thrown error is a pass; reaching here means no SIGPIPE.
        }
    }

    func testSMTPDeliveryCapturesRenderedMessage() async throws {
        let server = LocalSMTPServer(username: "me@example.com", password: "secret")
        try await server.start()
        defer { server.stop() }

        let client = loopbackSMTPClient(port: server.port)
        let message = """
        From: me@example.com
        To: alice@example.com
        Subject: Re: Availability

        Tuesday works for me.
        """

        try await client.send(
            username: "me@example.com",
            password: "secret",
            from: EmailAddress("me@example.com"),
            to: [EmailAddress("alice@example.com")],
            data: message
        )

        let acceptedMessages = await server.acceptedMessages()
        XCTAssertEqual(acceptedMessages.count, 1)
        XCTAssertEqual(acceptedMessages[0].mailFrom, EmailAddress("me@example.com"))
        XCTAssertEqual(acceptedMessages[0].recipients, [EmailAddress("alice@example.com")])
        XCTAssertTrue(acceptedMessages[0].data.contains("Subject: Re: Availability"))
        XCTAssertTrue(acceptedMessages[0].data.contains("Tuesday works for me."))
    }

    /// A message over the bridge's 64 KiB inline limit reaches the core through a temporary file and
    /// arrives whole, its line endings CRLF and its dot-led lines stuffed and unstuffed.
    func testLargeMessageIsDeliveredWholeThroughTheCore() async throws {
        let server = LocalSMTPServer(username: "me@example.com", password: "secret")
        try await server.start()
        defer { server.stop() }

        let line = String(repeating: "abcdefghij", count: 7) + "\r\n"
        let body = String(repeating: line, count: 4_000) + ".leading dot\r\nlast line"
        let message = "Subject: Large\r\n\r\n" + body
        XCTAssertGreaterThan(message.utf8.count, 256 * 1024)

        try await loopbackSMTPClient(port: server.port).send(
            username: "me@example.com",
            password: "secret",
            from: EmailAddress("me@example.com"),
            to: [EmailAddress("alice@example.com")],
            data: message
        )

        let accepted = await server.acceptedMessages()
        XCTAssertEqual(accepted.count, 1)
        let received = try XCTUnwrap(accepted.first?.data)
        XCTAssertTrue(received.contains("Subject: Large"))
        XCTAssertTrue(received.contains(".leading dot"))
        XCTAssertFalse(received.contains("..leading dot"))
        XCTAssertTrue(received.contains("last line"))
        XCTAssertEqual(received.components(separatedBy: line).count - 1, 4_000)
    }

    func testRecipientRejectionReturnsTypedSMTPError() async throws {
        let rejectedRecipient = EmailAddress("blocked@example.com")
        let server = LocalSMTPServer(
            username: "me@example.com",
            password: "secret",
            rejectedRecipients: [rejectedRecipient]
        )
        try await server.start()
        defer { server.stop() }

        let client = loopbackSMTPClient(port: server.port)

        do {
            try await client.send(
                username: "me@example.com",
                password: "secret",
                from: EmailAddress("me@example.com"),
                to: [rejectedRecipient],
                data: "Subject: Blocked\n\nThis should not be accepted."
            )
            XCTFail("Expected recipient rejection")
        } catch {
            XCTAssertEqual(
                error as? SMTPClientError,
                .recipientRejected(rejectedRecipient, code: 550, message: "Recipient rejected")
            )
        }

        let acceptedMessages = await server.acceptedMessages()
        XCTAssertTrue(acceptedMessages.isEmpty)
    }
}
