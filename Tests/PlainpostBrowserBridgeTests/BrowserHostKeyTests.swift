import CryptoKit
import Foundation
import PlainpostBrowserIntegration
import PlainpostServiceIPC
import XCTest
import PlainpostTestSupport

/// The native host's one key (agent-actions design, section 16): made once across processes, rotated only when the app
/// says the approval ended, and remade when its record is damaged.
final class BrowserHostKeyTests: XCTestCase {
    private var home: URL!

    override func setUpWithError() throws {
        home = FileManager.default.temporaryDirectory.appendingPathComponent("host-keys-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: home)
    }

    private var keysDirectory: URL {
        home.appendingPathComponent("Library/Application Support/Plainpost/BrowserClients", isDirectory: true)
    }

    private func store() -> SecureEnclaveAgentClientKeyStore {
        SecureEnclaveAgentClientKeyStore(directory: keysDirectory, kind: .browser)
    }

    /// Two host processes started together (the browser starts one per port) make one key between them (Local API
    /// review N3): the key is checked and made under the record's `flock`, not an in-process lock.
    func testConcurrentHostProcessesMakeOneKey() throws {
        try XCTSkipUnless(SecureEnclave.isAvailable, "no Secure Enclave on this Mac")
        let processes = try (0..<6).map { _ in try start(["--pair"]) }
        let outputs = processes.map { finish($0) }
        for output in outputs { XCTAssertEqual(output.status, 0, output.text) }
        let codes = Set(outputs.map { $0.text.split(separator: "\n").first.map(String.init) ?? "" })
        XCTAssertEqual(codes.count, 1, "one pairing code: \(codes)")
        let records = try FileManager.default.contentsOfDirectory(atPath: keysDirectory.path).filter { $0.hasSuffix(".json") }
        XCTAssertEqual(records.count, 1)
    }

    /// The same across file handles in one process: separate stores over one folder, called at once, return one key,
    /// and a rotation for an ended grant made twice at once makes one new key.
    func testConcurrentCallersOverSeparateHandlesMakeOneKeyAndOneRotation() throws {
        try XCTSkipUnless(SecureEnclave.isAvailable, "no Secure Enclave on this Mac")
        let made = LockedStrings()
        DispatchQueue.concurrentPerform(iterations: 6) { _ in
            if let key = try? store().currentKey(for: BrowserHostGrant.clientName, replacing: nil) { made.append(key.agentKey) }
        }
        XCTAssertEqual(made.values.count, 6)
        XCTAssertEqual(Set(made.values).count, 1)
        let ended = try XCTUnwrap(store().key(for: BrowserHostGrant.clientName)).grantID
        let rotated = LockedStrings()
        DispatchQueue.concurrentPerform(iterations: 4) { _ in
            if let key = try? store().currentKey(for: BrowserHostGrant.clientName, replacing: ended) { rotated.append(key.agentKey) }
        }
        XCTAssertEqual(Set(rotated.values).count, 1, "one new key for the ended grant")
        XCTAssertFalse(rotated.values.contains(made.values[0]))
    }

    /// A damaged record heals (Local API review N8): it's set aside, a new key is made and its pairing code shown,
    /// rather than every request failing until the person deletes a file they don't know about.
    func testADamagedRecordIsSetAsideAndANewKeyMade() throws {
        try XCTSkipUnless(SecureEnclave.isAvailable, "no Secure Enclave on this Mac")
        let keys = store()
        let old = try keys.makeKey(for: BrowserHostGrant.clientName)
        let record = keys.recordURL(for: BrowserHostGrant.clientName)
        try Data("{\"clientName\":".utf8).write(to: record)
        XCTAssertThrowsError(try keys.key(for: BrowserHostGrant.clientName))

        let code = try BrowserHostGrant(keys: keys).pairingCode()
        XCTAssertNotEqual(code.agentKey, old.agentKey)
        XCTAssertEqual(try XCTUnwrap(keys.key(for: BrowserHostGrant.clientName)).agentKey, code.agentKey)
        let names = try FileManager.default.contentsOfDirectory(atPath: keysDirectory.path)
        XCTAssertTrue(names.contains { $0.hasPrefix(record.lastPathComponent + ".unreadable-") }, "\(names)")
    }

    /// Any process of the person's can start the host (Local API review N6), so `--pair` never rotates the key: a new
    /// key is made only when the app answers that the approval ended. `--pair --new-key` is refused, the key untouched.
    func testPairNeverRotatesTheKey() throws {
        try FileManager.default.createDirectory(at: keysDirectory, withIntermediateDirectories: true)
        let record = store().recordURL(for: BrowserHostGrant.clientName)
        let kept = Data(#"{"clientName":"Browser extension","key":"kept","lastSequence":7}"#.utf8)
        try kept.write(to: record)
        let output = finish(try start(["--pair", "--new-key"]))
        XCTAssertEqual(output.status, EX_USAGE, output.text)
        XCTAssertEqual(try Data(contentsOf: record), kept)
    }

    // MARK: - The host process

    private func start(_ arguments: [String]) throws -> (Process, Pipe) {
        let process = Process()
        process.executableURL = try bridgeExecutableURL()
        process.arguments = arguments
        process.environment = ProcessInfo.processInfo.environment.merging(["HOME": home.path]) { _, new in new }
        let output = Pipe()
        process.standardOutput = output
        process.standardError = output
        process.standardInput = FileHandle.nullDevice
        try process.run()
        return (process, output)
    }

    private func finish(_ started: (Process, Pipe)) -> (status: Int32, text: String) {
        let data = started.1.fileHandleForReading.readDataToEndOfFile()
        try? started.0.waitForExit()
        return (started.0.terminationStatus, String(decoding: data, as: UTF8.self))
    }

    private func bridgeExecutableURL() throws -> URL {
        let candidate = Bundle(for: BrowserHostKeyTests.self).bundleURL.deletingLastPathComponent()
            .appendingPathComponent("PlainpostBrowserBridge")
        guard FileManager.default.isExecutableFile(atPath: candidate.path) else { throw CocoaError(.fileNoSuchFile) }
        return candidate
    }
}

private final class LockedStrings: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [String] = []
    var values: [String] { lock.withLock { stored } }
    func append(_ value: String) { lock.withLock { stored.append(value) } }
}
