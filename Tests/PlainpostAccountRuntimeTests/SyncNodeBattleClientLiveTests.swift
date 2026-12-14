import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostCore
@testable import PlainpostNodeTransport

// The battle-test client (Scripts/test-sync-node-battle.sh). It sets up a
// Node account on one real Node from the stack's v3 Server Setup file,
// exactly as the app does (no Central is involved), then serves the
// harness one command at a time over a private control directory: each
// `requests/NNNN.json` is answered with `responses/NNNN.json`. Every Node call
// goes through the app's own NodeSyncClient and Node-account session, so the
// harness sees what the app would see: the decoded result, or the error the
// app receives plus the raw HTTP status and problem body behind it.
//
// Skipped unless PLAINPOST_SYNC_NODE_BATTLE_CONTROL_ROOT is set.
final class SyncNodeBattleClientLiveTests: XCTestCase {
    @MainActor
    func testBattleClientServesHarnessCommands() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard let root = environment["PLAINPOST_SYNC_NODE_BATTLE_CONTROL_ROOT"], !root.isEmpty else {
            throw XCTSkip("battle harness only")
        }
        let client = try BattleClient(environment: environment, controlRoot: URL(fileURLWithPath: root, isDirectory: true))
        try await client.run()
    }
}

private let battleRequestTimeoutSeconds = 120

/// Appends one line to the client's diagnostic log (no credentials or bodies).
private func battleDiagnostic(_ line: String, root: URL) {
    let url = root.appendingPathComponent("client.log")
    let stamped = Data((ISO8601DateFormatter().string(from: Date()) + " " + line + "\n").utf8)
    if let handle = try? FileHandle(forWritingTo: url) {
        handle.seekToEndOfFile(); handle.write(stamped); try? handle.close()
    } else {
        FileManager.default.createFile(atPath: url.path, contents: stamped, attributes: [.posixPermissions: 0o600])
    }
}

private final class BattleLastResponse: @unchecked Sendable {
    private let lock = NSLock()
    private var value: (path: String, status: Int, body: String)?
    func record(path: String, status: Int, body: Data) {
        let text = String(decoding: body.prefix(2_048), as: UTF8.self)
        lock.lock(); value = (path, status, text); lock.unlock()
    }
    func reset() { lock.lock(); value = nil; lock.unlock() }
    func snapshot() -> (path: String, status: Int, body: String)? { lock.lock(); defer { lock.unlock() }; return value }
}

private struct BattleCurlWire: Sendable {
    struct Response { let status: Int; let headers: [String: String]; let body: Data }
    let caFile: String
    let connectRules: [String]
    let temporaryRoot: URL
    let diagnosticRoot: URL

    func send(_ request: URLRequest, maximumResponseBytes: Int) throws -> Response {
        guard let url = request.url, url.scheme == "https" else { throw AccountRuntimeError.transportFailure }
        let stem = UUID().uuidString
        let body = temporaryRoot.appendingPathComponent(stem + ".body")
        let headers = temporaryRoot.appendingPathComponent(stem + ".headers")
        let requestBody = temporaryRoot.appendingPathComponent(stem + ".request")
        let config = temporaryRoot.appendingPathComponent(stem + ".curl-config")
        defer { for path in [body, headers, requestBody, config] { try? FileManager.default.removeItem(at: path) } }
        var configText = ""
        for (name, value) in (request.allHTTPHeaderFields ?? [:]).sorted(by: { $0.key < $1.key }) {
            let escaped = "\(name): \(value)".replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
            configText += "header = \"\(escaped)\"\n"
        }
        guard FileManager.default.createFile(atPath: config.path, contents: Data(configText.utf8), attributes: [.posixPermissions: 0o600]),
              FileManager.default.createFile(atPath: requestBody.path, contents: request.httpBody ?? Data(), attributes: [.posixPermissions: 0o600])
        else { throw AccountRuntimeError.transportFailure }
        var arguments = ["--silent", "--show-error", "--noproxy", "*", "--connect-timeout", "10", "--max-time", String(battleRequestTimeoutSeconds),
                         "--max-filesize", String(maximumResponseBytes), "--cacert", caFile, "--request", request.httpMethod ?? "GET",
                         "--dump-header", headers.path, "--output", body.path, "--write-out", "%{http_code}", "--config", config.path]
        for rule in connectRules { arguments += ["--connect-to", rule] }
        if !(request.httpBody ?? Data()).isEmpty { arguments += ["--data-binary", "@\(requestBody.path)"] }
        arguments.append(url.absoluteString)
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/curl")
        process.arguments = arguments
        let output = Pipe(), errors = Pipe()
        process.standardOutput = output
        process.standardError = errors
        try process.run()
        let statusData = output.fileHandleForReading.readDataToEndOfFile()
        let errorData = errors.fileHandleForReading.readDataToEndOfFile()
        try process.waitForExit()
        guard process.terminationStatus == 0, let status = Int(String(decoding: statusData, as: UTF8.self)), status > 0 else {
            battleDiagnostic("curl-failure \(request.httpMethod ?? "GET") \(url.path) exit=\(process.terminationStatus) \(String(decoding: errorData.prefix(300), as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines))", root: diagnosticRoot)
            throw AccountRuntimeError.transportFailure
        }
        let responseBody = (try? Data(contentsOf: body)) ?? Data()
        var parsed: [String: String] = [:]
        let raw = (try? String(contentsOf: headers, encoding: .utf8)) ?? ""
        for line in raw.components(separatedBy: "\r\n") {
            guard let separator = line.firstIndex(of: ":") else { continue }
            parsed[String(line[..<separator])] = String(line[line.index(after: separator)...]).trimmingCharacters(in: .whitespaces)
        }
        return Response(status: status, headers: parsed, body: responseBody)
    }
}

private struct BattleNodeTransport: NodeHTTPTransport {
    let wire: BattleCurlWire
    let last: BattleLastResponse
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        guard let url = request.url else { throw NodeSessionError.transportFailure }
        let response: BattleCurlWire.Response
        do {
            response = try wire.send(request, maximumResponseBytes: maximumResponseBytes)
        } catch {
            last.record(path: url.path, status: 0, body: Data("transport".utf8))
            throw NodeSessionError.transportFailure
        }
        last.record(path: url.path, status: response.status, body: response.status >= 400 ? response.body : Data())
        return NodeHTTPResponse(statusCode: response.status, url: url, headers: response.headers, body: response.body)
    }
}

@MainActor
private struct BattleClient {
    private let controlRoot: URL
    private let profilePath: String
    private let wire: BattleCurlWire
    private let last = BattleLastResponse()

    init(environment: [String: String], controlRoot: URL) throws {
        func required(_ name: String) throws -> String {
            guard let value = environment[name], !value.isEmpty else { throw AccountRuntimeError.transportFailure }
            return value
        }
        self.controlRoot = controlRoot
        profilePath = try required("PLAINPOST_SYNC_NODE_BATTLE_BOOTSTRAP_PROFILE")
        let scratch = controlRoot.appendingPathComponent("curl", isDirectory: true)
        try FileManager.default.createDirectory(at: scratch, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        wire = BattleCurlWire(
            caFile: try required("PLAINPOST_SYNC_NODE_BATTLE_CA_FILE"),
            connectRules: [try required("PLAINPOST_SYNC_NODE_BATTLE_NODE_RESOLVE")],
            temporaryRoot: scratch,
            diagnosticRoot: controlRoot
        )
    }

    func run() async throws {
        stage("setup-begin")
        let nodeClient = NodeTLSClient(transport: BattleNodeTransport(wire: wire, last: last))
        let secrets = InMemoryAccountSecretStore()
        let trustStore = AccountTrustStore(secretStore: secrets, service: "test.battle.trust", operationFence: NodeAccountTestFence())
        let credentials = AccountCredentialStore(secretStore: secrets, service: "test.battle", secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: trustStore)
        let nodeAccounts = credentials.makeNodeAccountStore()
        let endpointStore = try SyncNodeEndpointStore(secretStore: secrets, service: "test.battle.session")
        let profileStore = SyncNodeBootstrapProfileStore(secretStore: secrets, accessGroup: nil)

        var document = try Data(contentsOf: URL(fileURLWithPath: profilePath))
        let profile = try SyncNodeBootstrapProfile.decode(document)
        document.resetBytes(in: document.startIndex ..< document.endIndex)
        let genesis = NodeAccountGenesis(credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: endpointStore, profileStore: profileStore, platform: .macos, bootstrap: NodeAccountBootstrapClient(client: nodeClient))
        // The Node was just started: retry until it answers. A genesis whose
        // answer was lost is journaled, and setUp finishes that same one.
        var membership: NodeAccountMembership?
        for attempt in 1...240 {
            do {
                membership = try await genesis.setUp(profile: profile, label: "Battle Mac")
                break
            } catch let error as NodeAccountGenesis.Failure {
                battleDiagnostic("setup-failed \(error)", root: controlRoot)
                throw error
            } catch {
                if attempt == 240 { battleDiagnostic("setup-failed \(describe(error))", root: controlRoot); throw error }
                try await Task.sleep(for: .milliseconds(500))
            }
        }
        let installed = try XCTUnwrap(membership)
        stage("setup-installed")

        let endpoint = profile.canonicalOrigin
        var ready = false
        for _ in 1...480 {
            if let response = try? await nodeClient.send(NodeHTTPRequest(endpoint: endpoint, method: "GET", path: "/readyz", body: Data())), response.statusCode == 200 {
                ready = true
                break
            }
            try await Task.sleep(for: .milliseconds(250))
        }
        guard ready else { throw AccountRuntimeError.transportFailure }
        let sender = try NodeAccountSession.restore(membership: installed, identity: XCTUnwrap(credentials.loadExistingDeviceIdentity()), store: endpointStore, client: nodeClient)
        let client = NodeSyncClient(sender: sender)
        _ = try await client.status()
        stage("ready")
        try await serve(client: client, endpoint: endpoint, nodeClient: nodeClient)
    }

    // MARK: command loop

    private func serve(client: NodeSyncClient, endpoint: NodeEndpointURL, nodeClient: NodeTLSClient) async throws {
        let requests = controlRoot.appendingPathComponent("requests", isDirectory: true)
        let responses = controlRoot.appendingPathComponent("responses", isDirectory: true)
        try FileManager.default.createDirectory(at: requests, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try FileManager.default.createDirectory(at: responses, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        while true {
            let names = ((try? FileManager.default.contentsOfDirectory(atPath: requests.path)) ?? []).filter { $0.hasSuffix(".json") && !$0.hasPrefix(".") }.sorted()
            if names.isEmpty {
                if !FileManager.default.fileExists(atPath: controlRoot.path) { return }
                try await Task.sleep(for: .milliseconds(100))
                continue
            }
            for name in names {
                let url = requests.appendingPathComponent(name)
                guard let data = try? Data(contentsOf: url), let command = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { continue }
                try? FileManager.default.removeItem(at: url)
                let op = command["op"] as? String ?? ""
                if op == "shutdown" {
                    try write(["ok": true], to: responses.appendingPathComponent(name))
                    return
                }
                last.reset()
                let started = Date()
                battleDiagnostic("command-begin \(name) op=\(op)", root: controlRoot)
                var result: [String: Any]
                do {
                    result = try await execute(op: op, command: command, client: client, endpoint: endpoint, nodeClient: nodeClient)
                    result["ok"] = true
                } catch {
                    result = ["ok": false, "error": describe(error)]
                    if let response = last.snapshot() {
                        result["http_status"] = response.status
                        result["http_body"] = response.body
                        result["http_path"] = response.path
                    }
                }
                result["elapsed_ms"] = Int(Date().timeIntervalSince(started) * 1000)
                battleDiagnostic("command-end \(name) op=\(op) ok=\(result["ok"] ?? false) elapsed_ms=\(result["elapsed_ms"] ?? 0) \(result["error"] ?? "")", root: controlRoot)
                try write(result, to: responses.appendingPathComponent(name))
            }
        }
    }

    private func execute(op: String, command: [String: Any], client: NodeSyncClient, endpoint: NodeEndpointURL, nodeClient: NodeTLSClient) async throws -> [String: Any] {
        switch op {
        case "readyz":
            let response = try await nodeClient.send(NodeHTTPRequest(endpoint: endpoint, method: "GET", path: "/readyz", body: Data()))
            return ["status": response.statusCode]
        case "status":
            let status = try await client.status()
            return ["state": status.state, "reachability": status.reachability, "sync_lag": status.syncLag, "storage": status.storage]
        case "capabilities":
            let capabilities = try await client.mailCapabilities()
            return ["imap_import": capabilities.imapImport, "multi_account": capabilities.multiAccount]
        case "accounts":
            let result = try await client.mailAccounts()
            return ["primary_state": result.primaryState.rawValue, "accounts": result.accounts.map { account in
                ["identity": account.providerIdentity, "state": account.state.rawValue, "kind": account.providerKind,
                 "logical_hex": account.logicalMailboxID.rawValue.map { String(format: "%02x", $0) }.joined(),
                 "assignments": account.assignments.map { ["role": $0.role, "name": $0.displayName] }] as [String: Any]
            }]
        case "import":
            func string(_ key: String) throws -> String { guard let value = command[key] as? String else { throw NodeSyncError.invalidValue }; return value }
            func port(_ key: String) throws -> UInt16 { guard let value = command[key] as? Int, let port = UInt16(exactly: value) else { throw NodeSyncError.invalidValue }; return port }
            let password = try String(contentsOfFile: try string("password_file"), encoding: .utf8).trimmingCharacters(in: .newlines)
            let roles = command["roles"] as? [String: String] ?? [:]
            let logical: LogicalMailboxID
            if let hex = command["logical_hex"] as? String, let data = Data(battleHex: hex), let value = LogicalMailboxID(rawValue: data) {
                logical = value
            } else {
                logical = LogicalMailboxID(rawValue: try AccountRandom.secure(32))!
            }
            let request = try NodeSyncIMAPProviderImportRequest(
                expectedProviderIdentity: try string("identity"),
                imap: try NodeSyncMailEndpoint(host: try string("imap_host"), port: try port("imap_port"), security: try string("imap_security")),
                logicalMailboxID: logical,
                password: password,
                roles: try NodeSyncMailboxRolePaths(archive: roles["archive"], drafts: roles["drafts"] ?? "Drafts", inbox: roles["inbox"] ?? "INBOX", sent: roles["sent"] ?? "Sent", trash: roles["trash"] ?? "Trash"),
                smtp: try NodeSyncMailEndpoint(host: try string("smtp_host"), port: try port("smtp_port"), security: try string("smtp_security")),
                username: try string("username")
            )
            let result = try await client.importIMAPProvider(request)
            return ["state": result.state.rawValue, "identity": result.providerIdentity,
                    "logical_hex": result.logicalMailboxID.rawValue.map { String(format: "%02x", $0) }.joined(),
                    "assignments": result.assignments.map { ["role": $0.role, "name": $0.displayName] }]
        case "snapshot-count":
            guard let hex = command["logical_hex"] as? String, let data = Data(battleHex: hex), let logical = LogicalMailboxID(rawValue: data) else { throw NodeSyncError.invalidValue }
            let maxPages = command["max_pages"] as? Int ?? 1_000
            var cursor = "", count = 0, pages = 0, subjects: [String] = []
            let wanted = command["subjects_containing"] as? String
            repeat {
                let page = try await client.mailSnapshot(try NodeSyncAccountSnapshotRequest(after: cursor, limit: 200, logicalMailboxID: logical))
                count += page.messages.count
                if let wanted { subjects += page.messages.map(\.subject).filter { $0.contains(wanted) } }
                cursor = page.nextCursor
                pages += 1
            } while !cursor.isEmpty && pages < maxPages
            return ["count": count, "pages": pages, "complete": cursor.isEmpty, "matching_subjects": subjects]
        case "provider-sync":
            try await client.requestProviderSync()
            return [:]
        default:
            throw NodeSyncError.invalidValue
        }
    }

    private func describe(_ error: Error) -> String {
        switch error {
        case let error as NodeSyncClientError:
            if case .problem(let problem, _) = error { return "problem:\(problem.rawValue)" }
            return "client:\(error)"
        case let error as NodeSessionError: return "session:\(error)"
        case let error as AccountRuntimeError: return "account:\(error)"
        case let error as NodeAccountGenesis.Failure: return "genesis:\(error)"
        case let error as NodeTrustClientError: return "trust:\(error)"
        case let error as NodeSyncError: return "sync:\(error)"
        default: return "other:\(type(of: error))"
        }
    }

    private func write(_ value: [String: Any], to url: URL) throws {
        let data = try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
        let temporary = url.appendingPathExtension("tmp")
        guard FileManager.default.createFile(atPath: temporary.path, contents: data, attributes: [.posixPermissions: 0o600]) else { throw AccountRuntimeError.transportFailure }
        _ = try FileManager.default.replaceItemAt(url, withItemAt: temporary)
    }

    private func stage(_ name: String) {
        FileManager.default.createFile(atPath: controlRoot.appendingPathComponent("stage-" + name).path, contents: Data(), attributes: [.posixPermissions: 0o600])
        battleDiagnostic("stage=\(name)", root: controlRoot)
    }
}

private extension Data {
    init?(battleHex: String) {
        guard battleHex.count % 2 == 0 else { return nil }
        var bytes = [UInt8]()
        var index = battleHex.startIndex
        while index < battleHex.endIndex {
            let next = battleHex.index(index, offsetBy: 2)
            guard let byte = UInt8(battleHex[index..<next], radix: 16) else { return nil }
            bytes.append(byte)
            index = next
        }
        self.init(bytes)
    }
}
