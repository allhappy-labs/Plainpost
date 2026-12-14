import Foundation
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Sends each case of `Protocol/core-api-v1/fixtures/calls.json`, and of every `calls-<domain>.json` beside it (a
/// batch that adds requests adds its own file; P5-r0a/P5-r0b), through the C archive's `pp_core_call` or
/// `pp_core_submit`, and opens a core with each config of `open.json`. The Go twin, through core/ffi, is
/// `Services/PlainpostGo/core/ffi/vectors_test.go` (`TestVectorCoreAPICalls`, `TestVectorCoreAPIOpen`), which
/// lists the files by the same convention.
final class CoreAPICallVectorTests: XCTestCase {
    private struct CallInput: Decodable {
        struct Config: Decodable {
            let role: CoreAPIV1.CoreRole; let debugHooks: Bool?; let allowTestAnchors: Bool?; let maxReplyBytes: Int?
            /// The core's channel (TF-14): the app's person unless the case names another, or none (null).
            let channelActor: CoreAPIV1.ActionActor?
            /// Absent is none, as the Go reader opens it (not this build's platform row, `PlainpostDevicePlatform`).
            let deviceJobs: [CoreAPIV1.DeviceJobKind]?

            private enum CodingKeys: String, CodingKey { case role, debugHooks, allowTestAnchors, maxReplyBytes, channelActor, deviceJobs }

            init(from decoder: Decoder) throws {
                let container = try decoder.container(keyedBy: CodingKeys.self)
                role = try container.decode(CoreAPIV1.CoreRole.self, forKey: .role)
                debugHooks = try container.decodeIfPresent(Bool.self, forKey: .debugHooks)
                allowTestAnchors = try container.decodeIfPresent(Bool.self, forKey: .allowTestAnchors)
                maxReplyBytes = try container.decodeIfPresent(Int.self, forKey: .maxReplyBytes)
                channelActor = container.contains(.channelActor)
                    ? try container.decodeIfPresent(CoreAPIV1.ActionActor.self, forKey: .channelActor)
                    : PlainpostCore.Configuration.appPerson
                deviceJobs = try container.decodeIfPresent([CoreAPIV1.DeviceJobKind].self, forKey: .deviceJobs)
            }
        }
        let config: Config
        let via: String
        /// Requests sent through call first, each of which must answer ok (seeding; client-runtime B1).
        let before: [ProtocolJSON]?
        let request: ProtocolJSON?
        let requestText: String?
    }

    private struct CallExpect: Decodable {
        let ok: Bool
        let result: ProtocolJSON?
        let errorCode: String?
        /// Dotted paths of result members that must be a non-empty string, whatever its value (a random epoch, a run ID).
        let anyStrings: [String]?
        /// Dotted paths of result members that must be a number, whatever its value (a time the core read).
        let anyNumbers: [String]?
        let events: [String]?
    }

    func testCallVectors() async throws {
        let files = try Self.callFixtureFiles(
            in: ProtocolVectors.protocolDirectory.appendingPathComponent("core-api-v1/fixtures", isDirectory: true))
        XCTAssertEqual(files.first, "calls.json")
        var cases: [ProtocolVectorCase] = []
        for file in files {
            var fileCases: [ProtocolVectorCase] = []
            let run = try ProtocolVectors.forEachCase(family: "core-api-v1", file: file) { fileCases.append($0) }
            XCTAssertGreaterThan(run.ran, 0, file)
            cases += fileCases
        }
        // Each case opens a core of its own in a directory of its own, so they run side by side (a few at a time);
        // their failures are reported in fixture order.
        let width = max(2, min(8, ProcessInfo.processInfo.activeProcessorCount))
        var outcomes = [Result<[String], any Error>?](repeating: nil, count: cases.count)
        await withTaskGroup(of: (Int, Result<[String], any Error>).self) { group in
            var next = 0
            func start() {
                guard next < cases.count else { return }
                let index = next, vector = cases[index]
                next += 1
                group.addTask { (index, await Result { try await Self.check(vector) }) }
            }
            for _ in 0..<width { start() }
            for await (index, outcome) in group {
                outcomes[index] = outcome
                start()
            }
        }
        for (vector, outcome) in zip(cases, outcomes) {
            switch outcome {
            case .success(let failures)?: for failure in failures { XCTFail(failure) }
            case .failure(let error)?: XCTFail("\(vector.id): \(error)")
            case nil: XCTFail("\(vector.id): didn't run")
            }
        }
    }

    /// The call fixture files in `directory`: `calls.json` first, then each `calls-<domain>.json` (kebab-case) by
    /// name. A JSON file whose name starts "calls" but breaks the convention is an error, so a misnamed file is
    /// never skipped (as `callFixtureFilesIn` in the Go reader).
    static func callFixtureFiles(in directory: URL) throws -> [String] {
        let names = try FileManager.default.contentsOfDirectory(atPath: directory.path)
        let convention = try NSRegularExpression(pattern: #"^calls(-[a-z0-9]+)*\.json$"#)
        var files: [String] = []
        for name in names where name.hasPrefix("calls") && name.hasSuffix(".json") {
            var isDirectory: ObjCBool = false
            if FileManager.default.fileExists(atPath: directory.appendingPathComponent(name).path, isDirectory: &isDirectory),
               isDirectory.boolValue { continue }
            guard convention.firstMatch(in: name, range: NSRange(name.startIndex..., in: name)) != nil else {
                throw ProtocolVectorError.envelope(
                    location: "core-api-v1/fixtures/\(name)", problem: "a call fixture is calls.json or calls-<domain>.json")
            }
            files.append(name)
        }
        files.sort { ($0 == "calls.json") != ($1 == "calls.json") ? $0 == "calls.json" : $0 < $1 }
        guard files.first == "calls.json" else {
            throw ProtocolVectorError.envelope(location: "core-api-v1/fixtures", problem: "call fixtures \(files): no calls.json")
        }
        return files
    }

    func testCallFixtureFilesFollowTheConvention() throws {
        let directory = try temporaryDirectory()
        defer { try? FileManager.default.removeItem(at: directory) }
        func write(_ names: String...) throws {
            for name in names { try Data("{}".utf8).write(to: directory.appendingPathComponent(name)) }
        }
        try write("calls-triage.json", "calls.json", "calls-search.json", "messages.json", "open.json")
        XCTAssertEqual(try Self.callFixtureFiles(in: directory), ["calls.json", "calls-search.json", "calls-triage.json"])
        try write("calls_rows.json")
        XCTAssertThrowsError(try Self.callFixtureFiles(in: directory), "a misnamed call fixture was skipped")
    }

    /// One case on a core of its own; what didn't hold, in words (a thrown error is the case's failure too).
    private static func check(_ vector: ProtocolVectorCase) async throws -> [String] {
        var failures: [String] = []
        let input = try vector.decodeInput(CallInput.self)
        let expect = try vector.decodeExpect(CallExpect.self)
        let directory = try temporaryDirectory()
        let core = try PlainpostCore(configuration: .init(
            dataDirectory: directory, role: input.config.role, debugHooks: input.config.debugHooks ?? false,
            allowTestAnchors: input.config.allowTestAnchors ?? false, maxReplyBytes: input.config.maxReplyBytes,
            channelActor: input.config.channelActor, deviceJobs: input.config.deviceJobs ?? []
        ))
        let recorder = EventRecorder.recording(core.events)
        // $DATA is the case's data directory (a destination the host names, client-runtime C2), as in open.json.
        func withData(_ json: ProtocolJSON?) throws -> ProtocolJSON? {
            guard let json else { return nil }
            let text = String(decoding: try json.data(), as: UTF8.self).replacingOccurrences(of: "$DATA", with: directory.path)
            return try JSONDecoder().decode(ProtocolJSON.self, from: Data(text.utf8))
        }
        let sentRequest = try withData(input.request)
        for (index, seed) in (input.before ?? []).enumerated() {
            let seeded = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: core.callRaw(seed.data()))
            guard seeded.ok else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "before[\(index)]: \(seeded)")
            }
        }
        if let paged = try PagesRequest(sentRequest, caseID: vector.id) {
            guard input.via == "call" else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "a seeded or paged case is a call")
            }
            defer { core.close(); try? FileManager.default.removeItem(at: directory) }
            let (response, pages) = try paged.run(core, caseID: vector.id)
            if let pages, expect.ok {
                try vector.expectEqual(pages, expect.result ?? .null, "pages")
                return failures
            }
            return try failures + compare(vector, response, expect, sent: .object(["request": .object(paged.request)]))
        }
        let request = try input.requestText.map { Data($0.utf8) } ?? (sentRequest ?? .null).data()
        let response: CoreAPIV1.ResponseEnvelope
        switch input.via {
        case "call": response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: core.callRaw(request))
        case "submit": response = try await core.submitRaw(request)
        default: throw ProtocolVectorError.failed(caseID: vector.id, underlying: "unknown via \(input.via)")
        }
        failures += try compare(vector, response, expect, sent: sentRequest)
        for kind in expect.events ?? [] {
            let seen = await recorder.waitFor { Self.kind($0) == kind }
            if !seen { failures.append("\(vector.id): no \(kind) event") }
        }
        core.close()
        let recorded = await recorder.all()
        let unexpected = recorded.map(Self.kind).filter { $0 != "CallResult" && !(expect.events ?? []).contains($0) }
        if !unexpected.isEmpty { failures.append("\(vector.id): unexpected events \(unexpected): \(recorded)") }
        try? FileManager.default.removeItem(at: directory)
        return failures
    }

    /// The response against the case's `ok`, `result` (with `anyStrings`) or `errorCode`; what didn't hold.
    private static func compare(
        _ vector: ProtocolVectorCase, _ response: CoreAPIV1.ResponseEnvelope, _ expect: CallExpect, sent: ProtocolJSON?
    ) throws -> [String] {
        var failures: [String] = []
        if response.ok != expect.ok { failures.append("\(vector.id): ok \(response.ok), want \(expect.ok): \(response)") }
        if expect.ok, response.ok, let projected = try openProjection(response, sent: sent, want: expect.result) {
            try vector.expectEqual(projected, expect.result ?? .null, "result")
        } else if expect.ok, response.ok {
            var got = try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(response.result))
            let want = expect.result ?? .null
            // A dotted path ("run.runID", #82) names a nested member, as the Go reader's (`checkResponse`).
            for path in expect.anyStrings ?? [] {
                got = try Self.replacing(.string, at: path.split(separator: ".").map(String.init), in: got, with: want, caseID: vector.id)
            }
            for path in expect.anyNumbers ?? [] {
                got = try Self.replacing(.number, at: path.split(separator: ".").map(String.init), in: got, with: want, caseID: vector.id)
            }
            try vector.expectEqual(got, want, "result")
        } else if !expect.ok, response.error?.code.rawValue != expect.errorCode {
            failures.append("\(vector.id): error \(String(describing: response.error?.code.rawValue)), want \(String(describing: expect.errorCode))")
        }
        return failures
    }

    /// calls-pages.json's projection of a C2 result (its description names the members): a ConversationOpenResult's
    /// messageIDs, inlineBodies, bodyRefs (comma-joined), attachmentPartPaths, draftIDs, accountID, sourceGeneration
    /// and threadID (null when absent); a MessageBodyResult's inlineText, byteCount and fileText (the destination's
    /// contents). Issue 91: a MessagesResult whose wanted result names messageIDs as messageIDs, inlineBodies (a
    /// message's plain body unless by reference), bodyRefs (MessagesResult.bodyRefs' parts comma-joined, by message ID)
    /// and hasNext. Only kind and the members `want` names are kept; nil for any other result. The Go reader's twin is
    /// `openProjection` (core/ffi vectors_test.go).
    private static func openProjection(
        _ response: CoreAPIV1.ResponseEnvelope, sent: ProtocolJSON?, want: ProtocolJSON?
    ) throws -> ProtocolJSON? {
        var all: [String: ProtocolJSON] = [:]
        func optional(_ value: String?) -> ProtocolJSON { value.map(ProtocolJSON.string) ?? .null }
        switch response.result {
        case .messagesResult(let result)?:
            guard case .object(let wanted)? = want, wanted.keys.contains("messageIDs") else { return nil }
            var refs: [String: ProtocolJSON] = [:], inline: [String: ProtocolJSON] = [:]
            for ref in result.bodyRefs ?? [] {
                refs[ref.messageID] = .string(ref.parts.map(\.rawValue).joined(separator: ","))
            }
            for message in result.messages {
                guard case .string(let parts)? = refs[message.id], parts.contains("plain") else {
                    inline[message.id] = .string(message.body)
                    continue
                }
            }
            all = ["kind": .string("MessagesResult"), "messageIDs": .array(result.messages.map { .string($0.id) }),
                   "inlineBodies": .object(inline), "bodyRefs": .object(refs), "hasNext": .bool(result.next != nil)]
        case .conversationOpenResult(let open)?:
            var inline: [String: ProtocolJSON] = [:], refs: [String: ProtocolJSON] = [:], parts: [String: ProtocolJSON] = [:]
            for opened in open.messages {
                let id = opened.message.id, names = (opened.bodyRefs ?? []).map(\.rawValue)
                if !names.isEmpty { refs[id] = .string(names.joined(separator: ",")) }
                if !names.contains("plain") { inline[id] = .string(opened.message.body) }
                parts[id] = .array(opened.attachments.map { .string($0.partPath) })
            }
            all = ["kind": .string("ConversationOpenResult"), "messageIDs": .array(open.messages.map { .string($0.message.id) }),
                   "inlineBodies": .object(inline), "bodyRefs": .object(refs), "attachmentPartPaths": .object(parts),
                   "draftIDs": .array(open.drafts.map { .string($0.message.id) }), "accountID": optional(open.accountID),
                   "sourceGeneration": open.sourceGeneration.map { .integer(Int64($0)) } ?? .null,
                   "threadID": optional(open.thread?.id)]
        case .messageBodyResult(let body)?:
            all = ["kind": .string("MessageBodyResult"), "byteCount": .integer(Int64(body.byteCount))]
            if let inline = body.bytes?.inlineBase64, let data = Data(base64Encoded: inline) {
                all["inlineText"] = .string(String(decoding: data, as: UTF8.self))
            }
            if case .object(let envelope)? = sent, case .object(let request)? = envelope["request"],
               case .string(let destination)? = request["destination"] {
                all["fileText"] = .string(String(decoding: try Data(contentsOf: URL(fileURLWithPath: destination)), as: UTF8.self))
            }
        default:
            return nil
        }
        guard case .object(let wanted)? = want else { return .object([:]) }
        return .object(all.filter { wanted.keys.contains($0.key) })
    }

    /// What `anyStrings` and `anyNumbers` let through uncompared: a non-empty string, a number.
    private enum AnyValue {
        case string, number

        func admits(_ value: ProtocolJSON?) -> Bool {
            switch (self, value) {
            case (.string, .string(let text)?): !text.isEmpty
            case (.number, .number?), (.number, .integer?): true
            default: false
            }
        }
    }

    /// `got` with the value at `path` replaced by `want`'s member there; throws when it isn't `kind`.
    private static func replacing(
        _ kind: AnyValue, at path: [String], in got: ProtocolJSON, with want: ProtocolJSON, caseID: String
    ) throws -> ProtocolJSON {
        guard let name = path.first, case .object(var members) = got, case .object(let wanted) = want else {
            throw ProtocolVectorError.failed(caseID: caseID, underlying: "result path \(path) isn't an object member")
        }
        if path.count == 1 {
            guard kind.admits(members[name]) else {
                throw ProtocolVectorError.failed(
                    caseID: caseID, underlying: "result member \(name) isn't \(kind == .string ? "a non-empty string" : "a number")"
                )
            }
            members[name] = wanted[name]
        } else {
            members[name] = try replacing(
                kind, at: Array(path.dropFirst()), in: members[name] ?? .null, with: wanted[name] ?? .null, caseID: caseID
            )
        }
        return .object(members)
    }

    /// calls-pages.json's wrapper of a request (client-runtime C1): the members it adds beside the wire `request`
    /// (the file's description says what each does). The Go reader's twin is `pagesCase` (core/ffi vectors_test.go).
    private struct PagesRequest {
        static let members: Set<String> = ["seed", "pageThrough", "cursorFrom", "writeBetween"]
        let seed: [ProtocolJSON]?
        /// `seed.labelAssignments` (C3, #32): sent as DebugSeedMailbox's member beside the messages.
        let seedLabelAssignments: [ProtocolJSON]?
        /// `seed.olderMail` (scroll past the window, phase 2): sent as DebugSeedMailbox's member beside the messages.
        let seedOlderMail: [ProtocolJSON]?
        /// `seed.conversation` (client-runtime C2): sent as one DebugSeedConversation.
        let seedConversation: [String: ProtocolJSON]?
        var request: [String: ProtocolJSON]
        let pageThrough: Bool
        let cursorFrom: [String: ProtocolJSON]?
        let writeBetween: [ProtocolJSON]?

        /// The wrapper when `json` has one of its members, else nil (a plain request envelope).
        init?(_ json: ProtocolJSON?, caseID: String) throws {
            guard case .object(let members)? = json, !Self.members.isDisjoint(with: members.keys) else { return nil }
            func fail(_ problem: String) -> Error { ProtocolVectorError.failed(caseID: caseID, underlying: "request wrapper: \(problem)") }
            if let unknown = Set(members.keys).subtracting(Self.members.union(["request"])).sorted().first {
                throw fail("unknown member \(unknown)")
            }
            func messages(_ name: String, labels: Bool = false) throws -> [ProtocolJSON]? {
                guard let value = members[name] else { return nil }
                let allowed: Set<String> = labels ? ["messages", "labelAssignments", "olderMail"] : ["messages"]
                guard case .object(let wrapper) = value, wrapper.keys.contains("messages"),
                      Set(wrapper.keys).isSubset(of: allowed),
                      case .array(let messages)? = wrapper["messages"] else { throw fail("\(name) is {\"messages\": [...]}") }
                return messages
            }
            if case .object(let wrapper)? = members["seed"], Set(wrapper.keys) == ["conversation"] {
                guard case .object(let conversation)? = wrapper["conversation"] else { throw fail("seed.conversation is an object") }
                seed = nil
                seedLabelAssignments = nil
                seedOlderMail = nil
                seedConversation = conversation
            } else {
                seed = try messages("seed", labels: true)
                switch members["seed"] {
                case .object(let wrapper)?:
                    switch wrapper["labelAssignments"] {
                    case nil: seedLabelAssignments = nil
                    case .array(let labels)?: seedLabelAssignments = labels
                    default: throw fail("seed.labelAssignments is an array")
                    }
                    switch wrapper["olderMail"] {
                    case nil: seedOlderMail = nil
                    case .array(let older)?: seedOlderMail = older
                    default: throw fail("seed.olderMail is an array")
                    }
                default:
                    seedLabelAssignments = nil
                    seedOlderMail = nil
                }
                seedConversation = nil
            }
            writeBetween = try messages("writeBetween")
            guard case .object(let request)? = members["request"] else { throw fail("no request") }
            self.request = request
            switch members["pageThrough"] {
            case nil: pageThrough = false
            case .bool(let value)?: pageThrough = value
            default: throw fail("pageThrough is a bool")
            }
            switch members["cursorFrom"] {
            case nil: cursorFrom = nil
            case .object(let from)? where Set(from.keys) == ["request"]:
                guard case .object(let request)? = from["request"] else { throw fail("cursorFrom.request is an object") }
                cursorFrom = request
            default: throw fail("cursorFrom is {\"request\": {...}}")
            }
        }

        /// Seeds, runs `cursorFrom`, writes between, then the request; with `pageThrough` it follows `next` and
        /// answers the projection {"pages": [[row IDs]…], "older"?: the last page's older mail} too.
        func run(_ core: PlainpostCore, caseID: String) throws -> (CoreAPIV1.ResponseEnvelope, ProtocolJSON?) {
            func fail(_ problem: String) -> Error { ProtocolVectorError.failed(caseID: caseID, underlying: problem) }
            func call(_ request: [String: ProtocolJSON]) throws
                -> (CoreAPIV1.ResponseEnvelope, rows: [ProtocolJSON], next: String?, older: ProtocolJSON?) {
                let raw = try core.callRaw(ProtocolJSON.object(["request": .object(request)]).data())
                let envelope = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
                guard case .object(let members) = try JSONDecoder().decode(ProtocolJSON.self, from: raw),
                      case .object(let result)? = members["result"] else { return (envelope, [], nil, nil) }
                // A MailboxRowsResult's rows, or a MessagesResult's messages (issue 91: Messages and MessagesQuery pages).
                guard case .array(let rows)? = result["rows"] ?? result["messages"] else { return (envelope, [], nil, nil) }
                guard case .string(let next)? = result["next"] else { return (envelope, rows, nil, result["older"]) }
                return (envelope, rows, next, result["older"])
            }
            func seedMailbox(
                _ messages: [ProtocolJSON], labels: [ProtocolJSON]? = nil, older: [ProtocolJSON]? = nil, _ what: String
            ) throws {
                var seed: [String: ProtocolJSON] = ["kind": .string("DebugSeedMailbox"), "messages": .array(messages)]
                if let labels { seed["labelAssignments"] = .array(labels) }
                if let older { seed["olderMail"] = .array(older) }
                let (seeded, _, _, _) = try call(seed)
                guard seeded.ok else { throw fail("\(what): \(seeded)") }
            }
            if let seed { try seedMailbox(seed, labels: seedLabelAssignments, older: seedOlderMail, "seed") }
            if let seedConversation {
                let (seeded, _, _, _) = try call(["kind": .string("DebugSeedConversation"),
                                               "messages": seedConversation["messages"] ?? .array([]),
                                               "drafts": seedConversation["drafts"] ?? .array([])])
                guard seeded.ok else { throw fail("seed conversation: \(seeded)") }
            }
            var request = self.request
            if let cursorFrom {
                let (first, _, next, _) = try call(cursorFrom)
                guard first.ok, let next else { throw fail("cursorFrom answered no next: \(first)") }
                for (key, value) in request where value == .string("$cursorFrom.next") { request[key] = .string(next) }
            }
            if let writeBetween { try seedMailbox(writeBetween, "writeBetween") }
            guard pageThrough else { return (try call(request).0, nil) }
            var pages: [ProtocolJSON] = []
            while pages.count <= 100 {
                let (response, rows, next, older) = try call(request)
                guard response.ok else { return (response, nil) }
                pages.append(.array(try rows.map { row in
                    guard case .object(let members) = row, case .string(let id)? = members["id"] else { throw fail("a row without an id") }
                    return .string(id)
                }))
                guard let next else {
                    // Scroll past the window: the last page's older mail, when it has some.
                    var projection: [String: ProtocolJSON] = ["pages": .array(pages)]
                    if let older { projection["older"] = older }
                    return (response, .object(projection))
                }
                request["after"] = .string(next)
            }
            throw fail("more than 100 pages")
        }
    }

    func testOpenVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "core-api-v1", file: "open.json") { vector in
            struct Input: Decodable { let config: ProtocolJSON }
            struct Expect: Decodable { let opened: Bool?; let openError: Int64? }
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            let directory = try temporaryDirectory()
            defer { try? FileManager.default.removeItem(at: directory) }
            var text: String
            if case .string(let raw) = input.config {
                text = raw
            } else {
                text = String(decoding: try input.config.data(), as: UTF8.self)
            }
            text = text.replacingOccurrences(of: "$DATA", with: directory.path)
            let handle = PlainpostCore.probeOpen(config: Data(text.utf8))
            if expect.opened == true {
                guard handle > 0 else { throw ProtocolVectorError.failed(caseID: vector.id, underlying: "open = \(handle), want a handle") }
            } else {
                try vector.expectEqual(handle, expect.openError ?? 0, "open")
            }
        }
        XCTAssertGreaterThan(run.ran, 0)
    }

    static func kind(_ event: CoreEvent) -> String {
        switch event.event {
        case .callResult: "CallResult"
        case .coreFault: "CoreFault"
        case .log: "Log"
        case .accountState: "AccountState"
        case .syncState: "SyncState"
        case .mailboxChanged: "MailboxChanged"
        case .newMail: "NewMail"
        case .storeReset: "StoreReset"
        case .calendarChanged: "CalendarChanged"
        case .accountsChanged: "AccountsChanged"
        case .jobLate: "JobLate"
        case .jobFailed: "JobFailed"
        case .jobDue: "JobDue"
        case .jobDone: "JobDone"
        case .nodeClientState: "NodeClientState"
        case .nodeMirrorCommitted: "NodeMirrorCommitted"
        case .nodeTrustSignal: "NodeTrustSignal"
        case .mailIntentEnded: "MailIntentEnded"
        case .sendAndDoneEnded: "SendAndDoneEnded"
        case .remindersChanged: "RemindersChanged"
        }
    }
}

/// Collects a core's events as they arrive.
actor EventRecorder {
    private var events: [CoreEvent] = []
    private var finished = false

    /// Consumes the stream: it's the stream's one consumer, so a test reads events from here.
    static func recording(_ stream: AsyncStream<CoreEvent>) -> EventRecorder {
        let recorder = EventRecorder()
        Task { await recorder.consume(stream) }
        return recorder
    }

    private func consume(_ stream: AsyncStream<CoreEvent>) async {
        for await event in stream { events.append(event) }
        finished = true
    }

    /// Waits up to 10 s for the stream to finish.
    func waitUntilFinished() async -> Bool {
        for _ in 0..<1000 {
            if finished { return true }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return false
    }

    func all() -> [CoreEvent] { events }

    /// Waits up to 10 s for an event that matches.
    func waitFor(_ match: @Sendable (CoreEvent) -> Bool) async -> Bool {
        for _ in 0..<1000 {
            if events.contains(where: match) { return true }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return false
    }
}

func temporaryDirectory() throws -> URL {
    let url = FileManager.default.temporaryDirectory.appendingPathComponent("core-\(UUID().uuidString.prefix(8))", isDirectory: true)
    try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
    return url
}
