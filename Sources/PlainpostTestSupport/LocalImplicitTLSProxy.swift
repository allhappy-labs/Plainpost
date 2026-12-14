import Foundation

/// Finds a command-line tool the fixtures need, on Macs with Homebrew in either place or with only
/// the tools Apple ships. Falls back to the system path, which fails with a clear "no such file".
public enum LocalTestTool {
    public static func path(_ name: String) -> String {
        let candidates = ["/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"].map { "\($0)/\(name)" }
        return candidates.first(where: FileManager.default.isExecutableFile(atPath:)) ?? "/usr/bin/\(name)"
    }
}

#if os(macOS)
// Runs openssl in a Process, which iOS doesn't have.
/// Test-only TLS front end for the protocol-faithful loopback mail servers.
/// The generated certificate is returned to the caller, never installed in
/// the system trust store.
public final class LocalImplicitTLSProxy: @unchecked Sendable {
    private let directory: URL
    private let process: Process
    private let stopLock = NSLock()
    private var stopped = false
    /// Signalled by the termination handler, which runs on Foundation's own queue: stopping
    /// doesn't depend on the calling thread's run loop, as `waitUntilExit()` does.
    private let exited = DispatchSemaphore(value: 0)
    public let port: UInt16
    public let certificate: Data

    public init(forwardingTo backendPort: Int, certificateName: String = "localhost") throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-mail-tls-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let authorityURL = directory.appendingPathComponent("authority.pem")
        let authorityKeyURL = directory.appendingPathComponent("authority.key")
        let authorityDERURL = directory.appendingPathComponent("authority.der")
        let certificateURL = directory.appendingPathComponent("certificate.pem")
        let keyURL = directory.appendingPathComponent("key.pem")
        let requestURL = directory.appendingPathComponent("certificate.csr")
        let extensionsURL = directory.appendingPathComponent("server.ext")
        let portURL = directory.appendingPathComponent("port.txt")
        try Self.run(Self.openssl, [
            "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
            "-keyout", authorityKeyURL.path, "-out", authorityURL.path,
            "-subj", "/CN=Plainpost Fixture CA",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign"
        ])
        try Self.run(Self.openssl, [
            "req", "-newkey", "rsa:2048", "-nodes",
            "-keyout", keyURL.path, "-out", requestURL.path,
            "-subj", "/CN=\(certificateName)"
        ])
        let subjectAltName = certificateName == "localhost"
            ? "IP:127.0.0.1,DNS:localhost" : "DNS:\(certificateName)"
        try "basicConstraints=critical,CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\nsubjectAltName=\(subjectAltName)\n"
            .write(to: extensionsURL, atomically: true, encoding: .utf8)
        try Self.run(Self.openssl, [
            "x509", "-req", "-in", requestURL.path,
            "-CA", authorityURL.path, "-CAkey", authorityKeyURL.path, "-CAcreateserial",
            "-out", certificateURL.path, "-days", "1", "-extfile", extensionsURL.path
        ])
        try Self.run(Self.openssl, [
            "x509", "-in", authorityURL.path, "-outform", "der", "-out", authorityDERURL.path
        ])
        certificate = try Data(contentsOf: authorityDERURL)
        process = Process()
        process.executableURL = URL(fileURLWithPath: Self.python)
        process.arguments = ["-u", "-c", Self.proxyScript, certificateURL.path, keyURL.path, portURL.path, String(backendPort)]
        let output = Pipe()
        process.standardOutput = output
        process.standardError = output
        let exited = exited
        process.terminationHandler = { _ in exited.signal() }
        try process.run()
        let deadline = Date().addingTimeInterval(5)
        var listeningPort: UInt16?
        while Date() < deadline {
            if let value = try? String(contentsOf: portURL, encoding: .utf8),
               let parsed = UInt16(value.trimmingCharacters(in: .whitespacesAndNewlines)) {
                listeningPort = parsed
                break
            }
            Thread.sleep(forTimeInterval: 0.02)
        }
        guard let listeningPort else {
            process.terminate()
            try process.waitForExit()
            throw LocalImplicitTLSProxyError.cannotStart
        }
        port = listeningPort
    }

    deinit { stop() }

    public func stop() {
        stopLock.lock()
        defer { stopLock.unlock() }
        guard !stopped else { return }
        stopped = true
        if process.isRunning {
            // A teardown that waited on a proxy still alive after SIGTERM hung a run at 0% CPU
            // (2026-11-08, not reproduced since): bound the wait, then SIGKILL, which a stopped or
            // TERM-ignoring child can't refuse, and say so, so the next occurrence leaves evidence.
            process.terminate()
            if exited.wait(timeout: .now() + 5) == .timedOut {
                let pid = process.processIdentifier
                FileHandle.standardError.write(Data(
                    "LocalImplicitTLSProxy: pid \(pid) outlived SIGTERM for 5 s; sending SIGKILL\n".utf8))
                kill(pid, SIGKILL)
                _ = exited.wait(timeout: .now() + 5)
            }
        }
        if FileManager.default.fileExists(atPath: directory.path) {
            try? FileManager.default.removeItem(at: directory)
        }
    }

    private static let openssl = LocalTestTools.openssl
    private static let python = LocalTestTools.python

    private static func run(_ executable: String, _ arguments: [String]) throws {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = arguments
        process.standardOutput = Pipe()
        process.standardError = Pipe()
        try process.run()
        try process.waitForExit()
        guard process.terminationStatus == 0 else { throw LocalImplicitTLSProxyError.cannotStart }
    }

    private static let proxyScript = #"""
import select
import socket
import ssl
import sys
import threading

cert, key, port_file, backend_port = sys.argv[1:]
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.minimum_version = ssl.TLSVersion.TLSv1_2
context.load_cert_chain(cert, key)
listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
listener.bind(('127.0.0.1', 0))
listener.listen(16)
with open(port_file, 'w', encoding='utf-8') as output:
    output.write(str(listener.getsockname()[1]))

def relay(client):
    try:
        with context.wrap_socket(client, server_side=True) as secure:
            with socket.create_connection(('127.0.0.1', int(backend_port))) as backend:
                sockets = [secure, backend]
                while True:
                    ready, _, _ = select.select(sockets, [], [], 30)
                    if not ready:
                        return
                    for source in ready:
                        data = source.recv(65536)
                        if not data:
                            return
                        (backend if source is secure else secure).sendall(data)
    except (OSError, ssl.SSLError):
        pass

while True:
    connection, _ = listener.accept()
    threading.Thread(target=relay, args=(connection,), daemon=True).start()
"""#
}

public enum LocalImplicitTLSProxyError: Error {
    case cannotStart
}
#endif

/// The command-line tools the local TLS fixtures run.
public enum LocalTestTools {
    /// Homebrew's, by its versioned path too: the unversioned link isn't always there. Without
    /// Homebrew in either place, the one Apple ships (`LocalTestTool`).
    public static let openssl = ["/opt/homebrew/bin/openssl", "/opt/homebrew/opt/openssl@3/bin/openssl", "/usr/local/opt/openssl@3/bin/openssl"]
        .first { FileManager.default.isExecutableFile(atPath: $0) } ?? LocalTestTool.path("openssl")

    public static let python = ["/opt/homebrew/bin/python3", "/usr/bin/python3"]
        .first { FileManager.default.isExecutableFile(atPath: $0) } ?? LocalTestTool.path("python3")
}
