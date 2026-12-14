import Foundation
@testable import PlainpostCoreBridge
import PlainpostCore
import PlainpostProtocolTypes
import Synchronization
import XCTest

/// The bridge over the C archive (Spec A, Testing): the ABI round trip, events delivered off the main thread,
/// a panic becoming an error and a CoreFault, the host port's timeout, lifecycle, close, and crash reporting.
/// Reader/writer on one file is phase 4 (the core has no store yet).
final class PlainpostCoreBridgeTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func open(
        role: CoreAPIV1.CoreRole = .writer, debugHooks: Bool = false,
        hostRequestTimeout: Duration = .seconds(5), host: PlainpostCore.HostHandler? = nil
    ) throws -> PlainpostCore {
        let directory = try temporaryDirectory()
        directories.append(directory)
        return try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: role, hostRequestTimeout: hostRequestTimeout, debugHooks: debugHooks),
            hostHandler: host
        )
    }

    func testABIRoundTrip() throws {
        let core = try open(role: .reader)
        defer { core.close() }
        XCTAssertEqual(try core.call(.ping(.init())), .pong(.init(apiVersion: PlainpostCore.apiVersion, role: .reader)))
        let garbage = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: core.callRaw(Data("{nope".utf8)))
        XCTAssertFalse(garbage.ok)
        XCTAssertEqual(garbage.error?.code, .invalidRequest)
    }

    @MainActor
    func testSubmittedResultsArriveAsEventsOffTheMainThread() async throws {
        let core = try open()
        defer { core.close() }
        let recorder = EventRecorder.recording(core.events)
        let before = CallbackStats.onMainThread.load(ordering: .relaxed)
        let callsBefore = CallbackStats.calls.load(ordering: .relaxed)
        // Submitted from the main actor; the answers come back on Go's threads.
        try await withThrowingTaskGroup(of: CoreAPIV1.Result.self) { group in
            for _ in 0..<50 { group.addTask { try await core.submit(.ping(.init())) } }
            for try await result in group { XCTAssertEqual(result, .pong(.init(apiVersion: 1, role: .writer))) }
        }
        // A submit resumes when its CallResult is routed, just before the event is published: wait for the last.
        let seen = await recorder.waitFor { $0.seq == 50 }
        XCTAssertTrue(seen)
        let callResults = await recorder.all().filter { if case .callResult = $0.event { true } else { false } }
        XCTAssertEqual(callResults.count, 50)
        XCTAssertEqual(callResults.map(\.seq), Array(1...50), "events are numbered in delivery order")
        XCTAssertGreaterThanOrEqual(CallbackStats.calls.load(ordering: .relaxed) - callsBefore, 50)
        XCTAssertEqual(CallbackStats.onMainThread.load(ordering: .relaxed), before, "a core callback ran on the main thread")
    }

    func testAPanicIsAnErrorAndACoreFaultWithTheGoStack() async throws {
        let core = try open(debugHooks: true)
        defer { core.close() }
        let recorder = EventRecorder.recording(core.events)
        XCTAssertThrowsError(try core.call(.debugPanic(.init()), traceID: "t-1")) { error in
            guard case PlainpostCore.CoreError.failed(let code, let message) = error else { return XCTFail("\(error)") }
            XCTAssertEqual(code, .panic)
            XCTAssertTrue(message.contains("nil map"), message)
        }
        let faulted = await recorder.waitFor { if case .coreFault = $0.event { true } else { false } }
        XCTAssertTrue(faulted)
        let fault = try XCTUnwrap(core.diagnostics.recentFaults.last)
        XCTAssertEqual(fault.site, "pp_core_call")
        XCTAssertEqual(fault.traceID, "t-1")
        XCTAssertTrue(fault.stack.contains("ffi.debugPanic"), fault.stack)
        let logged = try String(contentsOf: core.diagnostics.faultLogURL, encoding: .utf8)
        XCTAssertTrue(logged.contains("ffi.debugPanic"), "the fault is kept in core-faults.log")
        // A panic in a submitted request answers its CallResult the same way, and the core keeps working.
        do {
            _ = try await core.submit(.debugPanic(.init()))
            XCTFail("a panic answered success")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .panic)
        }
        XCTAssertEqual(try core.call(.ping(.init())), .pong(.init(apiVersion: 1, role: .writer)))
    }

    func testHostRequestsRoundTripAndTimeOutWithoutBlockingTheNextOne() async throws {
        let core = try open(debugHooks: true, hostRequestTimeout: .milliseconds(200)) { request in
            guard case .debugEcho(let echo) = request else { throw CancellationError() }
            if echo.text == "slow" { try? await Task.sleep(for: .seconds(3)) }
            return .debugEchoResult(.init(text: "echo: \(echo.text)"))
        }
        defer { core.close() }
        let echoed = try await core.submit(.debugHostEcho(.init(text: "hi")))
        XCTAssertEqual(echoed, .debugHostEchoResult(.init(text: "echo: hi")))
        let started = ContinuousClock.now
        do {
            _ = try await core.submit(.debugHostEcho(.init(text: "slow")))
            XCTFail("a host request past its timeout answered success")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .hostTimeout)
        }
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(2), "the timeout didn't wait for the slow handler")
        // The serial host executor moved on: the next request answers at once.
        let next = try await core.submit(.debugHostEcho(.init(text: "next")))
        XCTAssertEqual(next, .debugHostEchoResult(.init(text: "echo: next")))
        // pp_core_call never waits on the host.
        XCTAssertThrowsError(try core.call(.debugHostEcho(.init(text: "x")))) { error in
            XCTAssertEqual(error as? PlainpostCore.CoreError, .failed(code: .unsupportedRequest, message: "a host round trip is submit only: pp_core_call never waits on the host"))
        }
    }

    /// A family that answers concurrently (the debug fixture Node's wire, with its simulated latency) is
    /// answered beside the serial executor: a slow one holds up no other host request.
    func testAConcurrentFamilysSlowRequestDoesNotHoldUpTheQueue() async throws {
        CoreHostRequests.declare(.init(name: "test.concurrent-echo", unavailable: "test", answersConcurrently: true) { request in
            if case .debugEcho(let echo) = request { return echo.text.hasPrefix("wire:") }
            return false
        })
        let core = try open(debugHooks: true, hostRequestTimeout: .seconds(5)) { request in
            guard case .debugEcho(let echo) = request else { throw CancellationError() }
            if echo.text.hasPrefix("wire:") { try? await Task.sleep(for: .seconds(2)) }
            return .debugEchoResult(.init(text: "echo: \(echo.text)"))
        }
        defer { core.close() }
        let started = ContinuousClock.now
        async let wire = core.submit(.debugHostEcho(.init(text: "wire:slow")))
        // Give the wire request a head start into the executor.
        try await Task.sleep(for: .milliseconds(100))
        let local = try await core.submit(.debugHostEcho(.init(text: "local")))
        XCTAssertEqual(local, .debugHostEchoResult(.init(text: "echo: local")))
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(1), "the local request waited for the slow wire request")
        let answered = try await wire
        XCTAssertEqual(answered, .debugHostEchoResult(.init(text: "echo: wire:slow")))
        // A request of no concurrent family stays in the serial queue.
        XCTAssertFalse(PlainpostCore.answersConcurrently(try JSONEncoder().encode(CoreAPIV1.HostRequest.debugEcho(.init(text: "local")))))
    }

    func testLifecycleChangesReachTheCore() async throws {
        let core = try open()
        defer { core.close() }
        let recorder = EventRecorder.recording(core.events)
        for state in [PlainpostCore.LifecycleState.background, .suspending, .foreground, .terminating] { core.lifecycle(state) }
        let all = await recorder.waitFor { event in
            if case .log(let log) = event.event { return log.message == "lifecycle: terminating" }
            return false
        }
        XCTAssertTrue(all)
        let messages = await recorder.all().compactMap { event -> String? in
            if case .log(let log) = event.event { return log.message }
            return nil
        }
        XCTAssertEqual(messages, ["lifecycle: background", "lifecycle: suspending", "lifecycle: foreground", "lifecycle: terminating"])
        XCTAssertEqual(try core.call(.ping(.init())), .pong(.init(apiVersion: 1, role: .writer)))
    }

    func testCloseEndsTheEventsAndRefusesCalls() async throws {
        let core = try open()
        let recorder = EventRecorder.recording(core.events)
        _ = try await core.submit(.ping(.init()))
        core.close()
        core.close()
        XCTAssertThrowsError(try core.call(.ping(.init()))) { XCTAssertEqual($0 as? PlainpostCore.CoreError, .closed) }
        do {
            _ = try await core.submit(.ping(.init()))
            XCTFail("a submit after close answered")
        } catch {
            XCTAssertEqual(error as? PlainpostCore.CoreError, .closed)
        }
        // The recorder is the stream's one consumer: its iteration ends when close finishes the stream.
        let finished = await recorder.waitUntilFinished()
        XCTAssertTrue(finished, "close didn't finish the event stream")
        let count = await recorder.all().count
        XCTAssertEqual(count, 1)
    }

    /// A handler past its timeout is answered for at once and cancelled, and the next host request
    /// waits for it to return: host handlers never overlap.
    func testATimedOutHostHandlerIsCancelledAndTheNextWaitsForIt() async throws {
        let running = Atomic<Int>(0)
        let overlapped = Atomic<Bool>(false)
        let sawCancel = Atomic<Bool>(false)
        let core = try open(debugHooks: true, hostRequestTimeout: .milliseconds(100)) { request in
            guard case .debugEcho(let echo) = request else { throw CancellationError() }
            if running.add(1, ordering: .sequentiallyConsistent).newValue > 1 { overlapped.store(true, ordering: .sequentiallyConsistent) }
            defer { running.subtract(1, ordering: .sequentiallyConsistent) }
            if echo.text == "slow" {
                // Cooperative, but slow to notice: it keeps running 400 ms past its cancel.
                do { try await Task.sleep(for: .seconds(5)) } catch {
                    sawCancel.store(true, ordering: .sequentiallyConsistent)
                    usleep(400_000) // ignores cancellation, as a slow handler would
                }
            }
            return .debugEchoResult(.init(text: "echo: \(echo.text)"))
        }
        defer { core.close() }
        do {
            _ = try await core.submit(.debugHostEcho(.init(text: "slow")))
            XCTFail("a host request past its timeout answered success")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .hostTimeout)
        }
        let next = try await core.submit(.debugHostEcho(.init(text: "next")))
        XCTAssertEqual(next, .debugHostEchoResult(.init(text: "echo: next")))
        XCTAssertTrue(sawCancel.load(ordering: .sequentiallyConsistent), "the timed-out handler wasn't cancelled")
        XCTAssertFalse(overlapped.load(ordering: .sequentiallyConsistent), "two host handlers ran at once")
    }

    func testCancellingASubmitEndsItsWait() async throws {
        let core = try open(debugHooks: true, hostRequestTimeout: .seconds(30)) { _ in
            try await Task.sleep(for: .seconds(30))
            return .debugEchoResult(.init(text: "late"))
        }
        defer { core.close() }
        let waiting = Task { try await core.submit(.debugHostEcho(.init(text: "wait"))) }
        try await Task.sleep(for: .milliseconds(100))
        let started = ContinuousClock.now
        waiting.cancel()
        do {
            _ = try await waiting.value
            XCTFail("a cancelled submit answered")
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(2))
        // A submit cancelled before it starts never reaches the core.
        let early = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return try await core.submit(.ping(.init()))
        }
        do {
            _ = try await early.value
            XCTFail("a submit cancelled before it started answered")
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
        XCTAssertEqual(try core.call(.ping(.init())), .pong(.init(apiVersion: 1, role: .writer)))
    }

    /// A raw submit (P5-S2c) answers with its CallResult event's bytes, as the core wrote them, alongside typed
    /// submits; its event isn't republished, theirs are. A raw submit's cancellation is the typed one's.
    func testARawSubmitAnswersWithItsCallResultsBytes() async throws {
        let core = try open()
        defer { core.close() }
        let recorder = EventRecorder.recording(core.events)
        let ping = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .ping(.init())))
        async let typed = core.submit(.ping(.init()))
        let raw = try await core.submitRawEvent(ping)
        let typedAnswer = try await typed
        XCTAssertEqual(typedAnswer, .pong(.init(apiVersion: 1, role: .writer)))
        let callID = try XCTUnwrap(PlainpostCore.leadingCallResultID(in: raw))
        let event = try JSONDecoder().decode(CoreEvent.self, from: raw)
        guard case .callResult(let result) = event.event else { return XCTFail("\(event)") }
        XCTAssertEqual(UInt64(result.callID), callID)
        XCTAssertEqual(result.response.result, .pong(.init(apiVersion: 1, role: .writer)))
        _ = try await core.submit(.ping(.init()))
        let seen = await recorder.waitFor { $0.seq == 3 }
        XCTAssertTrue(seen)
        let republished = await recorder.all().compactMap { event -> UInt64? in
            if case .callResult(let r) = event.event { UInt64(r.callID) } else { nil }
        }
        XCTAssertEqual(republished.count, 2, "the typed submits' results only")
        XCTAssertFalse(republished.contains(callID))

        let cancelled = Task { try await core.submitRawEvent(ping) }
        cancelled.cancel()
        do {
            _ = try await cancelled.value
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
    }

    func testTheLeadingCallResultIDReadsOnlyTheCoresOwnPrefix() {
        XCTAssertEqual(PlainpostCore.leadingCallResultID(in: Data(#"{"seq":3,"event":{"kind":"CallResult","callID":17,"response":{}}}"#.utf8)), 17)
        XCTAssertEqual(PlainpostCore.leadingCallResultID(in: Data(#"{"seq":1,"event":{"kind":"CallResult","callID":0,"#.utf8)), 0)
        XCTAssertNil(PlainpostCore.leadingCallResultID(in: Data(#"{"seq":3,"event":{"kind":"Log","level":"info","message":"x"}}"#.utf8)))
        XCTAssertNil(PlainpostCore.leadingCallResultID(in: Data(#"{"event":{"kind":"CallResult","callID":17},"seq":3}"#.utf8)))
        XCTAssertNil(PlainpostCore.leadingCallResultID(in: Data(#"{"seq":3,"event":{"kind":"CallResult","callID":}"#.utf8)))
        XCTAssertNil(PlainpostCore.leadingCallResultID(in: Data(#"{"seq":3,"event":{"kind":"CallResult","callID":1"#.utf8)))
        XCTAssertNil(PlainpostCore.leadingCallResultID(in: Data()))
    }

    func testAnUnreadableCallResultStillNamesItsCall() {
        let unreadable = Data(#"{"seq":3,"event":{"kind":"CallResult","callID":17,"response":{"ok":"maybe"}}}"#.utf8)
        XCTAssertEqual(PlainpostCore.callResultID(in: unreadable), 17)
        XCTAssertNil(PlainpostCore.callResultID(in: Data(#"{"seq":3,"event":{"kind":"Log","level":"info","message":"x"}}"#.utf8)))
        XCTAssertNil(PlainpostCore.callResultID(in: Data("not json".utf8)))
    }

    /// An event the bridge can't decode is logged by kind and length only: a CallResult can carry OAuth tokens.
    func testAnUndecodableEventIsLoggedWithoutItsBytes() {
        let tokens = Data(#"{"seq":4,"event":{"kind":"CallResult","callID":9,"response":{"ok":{"kind":"OAuthTokens","accessToken":"synthetic-access-secret","refreshToken":"synthetic-refresh-secret"}}}}"#.utf8)
        let summary = PlainpostCore.undecodableEventSummary(tokens)
        XCTAssertEqual(summary, "CallResult, \(tokens.count) bytes")
        XCTAssertFalse(summary.contains("secret"))
        XCTAssertEqual(PlainpostCore.undecodableEventSummary(Data(#"{"event":{"kind":"synthetic-access-secret"}}"#.utf8)), "unknown, 44 bytes")
        XCTAssertEqual(PlainpostCore.undecodableEventSummary(Data("not json".utf8)), "unknown, 8 bytes")
    }

    func testTheHostTimeoutIsClampedToTheSchemasBounds() {
        XCTAssertEqual(PlainpostCore.hostTimeoutMilliseconds(.zero), 1)
        XCTAssertEqual(PlainpostCore.hostTimeoutMilliseconds(.milliseconds(-5)), 1)
        XCTAssertEqual(PlainpostCore.hostTimeoutMilliseconds(.milliseconds(2500)), 2500)
        XCTAssertEqual(PlainpostCore.hostTimeoutMilliseconds(.seconds(99_999_999_999)), CoreAPIV1.configHostTimeoutMsMaximum)
    }

    func testOutOfRangeLimitsStillOpen() throws {
        let directory = try temporaryDirectory()
        directories.append(directory)
        let core = try PlainpostCore(configuration: .init(
            dataDirectory: directory, role: .writer, memoryLimitBytes: -1, coreHostTimeout: .seconds(1_000_000)
        ))
        defer { core.close() }
        XCTAssertEqual(try core.call(.ping(.init())), .pong(.init(apiVersion: 1, role: .writer)))
    }

    /// The reader and the writer share the Mac's core directory, so each appends to its own fault log.
    func testEachRoleHasItsOwnFaultLog() async throws {
        let directory = try temporaryDirectory()
        directories.append(directory)
        for role in [CoreAPIV1.CoreRole.writer, .reader] {
            let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: role, debugHooks: true))
            XCTAssertThrowsError(try core.call(.debugPanic(.init())))
            core.close()
        }
        for name in ["core-faults.log", "core-faults-reader.log"] {
            let url = directory.appendingPathComponent(name)
            for _ in 0..<500 where !FileManager.default.fileExists(atPath: url.path) {
                try await Task.sleep(for: .milliseconds(10)) // the fault is recorded off the callback thread
            }
            let text = try String(contentsOf: url, encoding: .utf8)
            XCTAssertEqual(text.split(separator: "\n").count, 1, name)
            XCTAssertTrue(text.contains("pp_core_call"), name)
        }
    }

    /// A core that can't open (an unusable directory) pauses rules, and says why in the role's
    /// fault log and the unified log; nothing throws past the composition.
    func testAnOpenFailurePausesRulesAndIsRecorded() throws {
        let directory = try temporaryDirectory()
        directories.append(directory)
        let blocker = directory.appendingPathComponent("not-a-directory")
        try Data("x".utf8).write(to: blocker)
        let unusable = blocker.appendingPathComponent("Core", isDirectory: true)
        XCTAssertThrowsError(try PlainpostCore(configuration: .init(dataDirectory: unusable, role: .writer))) { error in
            PlainpostCoreRuntime.pauseRules(afterOpenFailure: error, dataDirectory: directory, role: .writer)
        }
        defer { PlainpostCoreRuntime.startForTesting() }
        guard case .coreDidNotStart = MailRuleEvaluation.availability else {
            return XCTFail("availability = \(MailRuleEvaluation.availability)")
        }
        let line = try String(contentsOf: directory.appendingPathComponent("core-faults.log"), encoding: .utf8)
        XCTAssertTrue(line.contains("pp_core_open"), line)
    }

    /// The per-process test core lives in the test process's folder (removed when the process exits, or by the next
    /// test process if this one died), not in `<temp>/plainpost-core-<pid>/`, which stayed behind after every run.
    func testTheTestCoreLivesInTheTestProcessFolder() {
        let directory = PlainpostCoreRuntime.testDataDirectory.standardizedFileURL
        XCTAssertEqual(directory.deletingLastPathComponent().path, TestProcessFolder.directory.standardizedFileURL.path)
        XCTAssertEqual(
            TestProcessFolder.directory.standardizedFileURL.deletingLastPathComponent().path,
            FileManager.default.temporaryDirectory.appendingPathComponent("ppt").standardizedFileURL.path
        )
    }

    func testOpenReportsTheLastRunsCrashOnce() throws {
        let directory = try temporaryDirectory()
        directories.append(directory)
        let trace = "panic: runtime error: invalid memory address or nil pointer dereference\ngoroutine 9 [running]:\n…ffi.debugFatalError(…)\n"
        try Data(trace.utf8).write(to: directory.appendingPathComponent("core-crash.txt"))
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        XCTAssertEqual(core.previousCrashReport, trace)
        core.close()
        XCTAssertEqual(try String(contentsOf: directory.appendingPathComponent("core-crash-previous.txt"), encoding: .utf8), trace)
        let again = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        XCTAssertNil(again.previousCrashReport, "an empty crash file (this run's) isn't a crash")
        again.close()
    }

    func testOpenFailsForAnotherAPIVersion() {
        let config = Data(#"{"apiVersion":2,"role":"writer","dataDir":"/"}"#.utf8)
        XCTAssertEqual(PlainpostCore.probeOpen(config: config), -2)
    }

    /// A deliberate fatal Go error (Spec A9 symbolication check): with PP_CORE_FATAL_DIR set, this aborts the
    /// test process, and <dir>/core-crash.txt holds the Go traceback. Off by default.
    func testFatalErrorAbortsAndLeavesTheGoTrace() throws {
        guard let path = ProcessInfo.processInfo.environment["PP_CORE_FATAL_DIR"] else {
            throw XCTSkip("set PP_CORE_FATAL_DIR to abort this process with a fatal Go error")
        }
        let core = try PlainpostCore(configuration: .init(dataDirectory: URL(fileURLWithPath: path), role: .writer, debugHooks: true))
        _ = try core.call(.debugFatalError(.init(delayMs: 10)))
        Thread.sleep(forTimeInterval: 5)
        XCTFail("the process survived a fatal Go error")
    }
}
