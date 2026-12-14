import Foundation
@testable import PlainpostCoreBridge
import PlainpostCore
import PlainpostProtocolTypes
import XCTest

/// FFI-2: the router's buffer between the core and `events`' one consumer. A slow consumer loses nothing that
/// matters: MailboxChanged and SyncState coalesce per account and mailbox, StoreReset is a barrier, the rare kinds
/// are kept in order, and only log and CallResult copies past their bound are dropped (counted).
final class CoreEventBufferTests: XCTestCase {
    private func event(_ json: String, seq: Int) -> Data {
        Data(#"{"seq":\#(seq),"event":\#(json)}"#.utf8)
    }

    private func mailboxChanged(_ seq: Int, account: String = "acc", mailbox: String = "INBOX") -> String {
        #"{"kind":"MailboxChanged","accountID":"\#(account)","mailbox":"\#(mailbox)","seq":\#(seq)}"#
    }

    /// Feeds raw events through the router while nothing consumes, then drains what waits.
    private func routed(_ raw: [Data]) async -> (events: [CoreEvent], dropped: Int) {
        let diagnostics = CoreDiagnostics(dataDirectory: FileManager.default.temporaryDirectory, role: .reader)
        let buffer = CoreEventBuffer(onDrop: { diagnostics.noteDroppedEvent() })
        let (stream, sink) = AsyncStream<Data>.makeStream(bufferingPolicy: .unbounded)
        for data in raw { sink.yield(data) }
        sink.finish()
        await PlainpostCore.route(stream, session: CoreSession(), diagnostics: diagnostics, into: buffer)
        var events: [CoreEvent] = []
        for await event in buffer.stream() { events.append(event) }
        return (events, diagnostics.droppedEventCount)
    }

    func testAFloodOfMailboxChangedAroundOneNewMailKeepsTheNewMail() async {
        var raw: [Data] = []
        for seq in 1...2500 { raw.append(event(mailboxChanged(seq), seq: seq)) }
        raw.append(event(#"{"kind":"NewMail","accountID":"acc","ids":["m1"],"suppressed":[]}"#, seq: 2501))
        for seq in 2501...5000 { raw.append(event(mailboxChanged(seq), seq: seq + 1)) }
        let (events, dropped) = await routed(raw)
        let newMail = events.compactMap { if case .newMail(let mail) = $0.event { mail } else { nil } }
        XCTAssertEqual(newMail.map(\.ids), [["m1"]], "the NewMail arrives")
        let changed = events.compactMap { if case .mailboxChanged(let changed) = $0.event { changed.seq } else { nil } }
        XCTAssertEqual(changed, [5000], "5000 MailboxChanged for one mailbox wait as one, with the highest seq")
        XCTAssertEqual(events.count, 2)
        XCTAssertEqual(dropped, 0)
        // The coalesced entry keeps its first place: the NewMail comes after it.
        guard case .mailboxChanged = events.first?.event else { return XCTFail("\(events)") }
    }

    func testCoalescingIsPerMailboxAndSyncStateKeepsTheLatest() async {
        let raw = [
            event(mailboxChanged(1, mailbox: "INBOX"), seq: 1),
            event(mailboxChanged(2, mailbox: "Archive"), seq: 2),
            event(#"{"kind":"SyncState","accountID":"acc","mailbox":"INBOX","phase":"syncing","completed":1,"total":9}"#, seq: 3),
            event(mailboxChanged(3, mailbox: "INBOX"), seq: 4),
            event(#"{"kind":"SyncState","accountID":"acc","mailbox":"INBOX","phase":"done"}"#, seq: 5),
            event(mailboxChanged(4, account: "other"), seq: 6),
        ]
        let (events, _) = await routed(raw)
        let summary = events.map { envelope -> String in
            switch envelope.event {
            case .mailboxChanged(let changed): "\(changed.accountID)/\(changed.mailbox ?? "")@\(changed.seq)"
            case .syncState(let state): "sync \(state.phase.rawValue)"
            default: "other"
            }
        }
        XCTAssertEqual(summary, ["acc/INBOX@3", "acc/Archive@2", "sync done", "other/INBOX@4"])
    }

    func testStoreResetIsABarrierAndRareKindsKeepTheirOrder() async {
        let raw = [
            event(mailboxChanged(900), seq: 1),
            event(#"{"kind":"AccountState","accountID":"acc","state":"needsSignIn"}"#, seq: 2),
            event(#"{"kind":"StoreReset"}"#, seq: 3),
            // The change log starts over after a reset: seq 2 is newer than 900 now, and must not merge into it.
            event(mailboxChanged(2), seq: 4),
            event(#"{"kind":"StoreReset"}"#, seq: 5),
        ]
        let (events, _) = await routed(raw)
        let summary = events.map { envelope -> String in
            switch envelope.event {
            case .mailboxChanged(let changed): "changed \(changed.seq)"
            case .accountState: "account"
            case .storeReset: "reset"
            default: "other"
            }
        }
        XCTAssertEqual(summary, ["changed 900", "account", "reset", "changed 2", "reset"])
    }

    func testLogsPastTheirBoundAreDroppedAndCounted() async {
        var raw: [Data] = []
        let total = CoreEventBuffer.logLimit + 44
        for index in 0..<total {
            raw.append(event(#"{"kind":"Log","level":"debug","message":"line \#(index)"}"#, seq: index + 1))
        }
        raw.append(event(#"{"kind":"AccountsChanged","accountIDs":[]}"#, seq: total + 1))
        let (events, dropped) = await routed(raw)
        let logs = events.compactMap { if case .log(let log) = $0.event { log.message } else { nil } }
        XCTAssertEqual(logs.count, CoreEventBuffer.logLimit)
        XCTAssertEqual(logs.first, "line 44", "the oldest logs went")
        XCTAssertEqual(dropped, 44)
        guard case .accountsChanged = events.last?.event else { return XCTFail("the rare kind was lost") }
    }

    func testAWaitingConsumerGetsEachEventAndACancelledOneEnds() async throws {
        let buffer = CoreEventBuffer()
        let consumer = Task { () -> [CoreEvent] in
            var events: [CoreEvent] = []
            for await event in buffer.stream() { events.append(event) }
            return events
        }
        try await Task.sleep(for: .milliseconds(20))
        buffer.append(CoreEvent(seq: 1, event: .storeReset(.init())))
        buffer.append(CoreEvent(seq: 2, event: .accountsChanged(.init(accountIDs: []))))
        try await Task.sleep(for: .milliseconds(20))
        buffer.finish()
        let events = await consumer.value
        XCTAssertEqual(events.map(\.seq), [1, 2])

        let idle = CoreEventBuffer()
        let cancelled = Task { () -> Int in
            var count = 0
            for await _ in idle.stream() { count += 1 }
            return count
        }
        try await Task.sleep(for: .milliseconds(20))
        cancelled.cancel()
        let count = await cancelled.value
        XCTAssertEqual(count, 0, "a cancelled consumer's stream ends")
    }

    /// FFI-4: the callback context is freed only after a failed open no goroutine can call back from.
    func testOnlyAPanickedOpenKeepsTheCallbackContext() {
        for code: Int64 in [-1, -2, -3, -4] { XCTAssertTrue(PlainpostCore.openFailureReleasesContext(code), "\(code)") }
        XCTAssertFalse(PlainpostCore.openFailureReleasesContext(-99))
    }

    /// FFI-3: the CLI's reader core (crashFileTag "cli") has crash and fault files of its own on the app's directory.
    func testATaggedReaderKeepsTheAppReadersFiles() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("tagged-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let appTrace = "goroutine 1 [running]: the app's reader\n"
        try appTrace.write(to: directory.appendingPathComponent("core-crash-reader.txt"), atomically: true, encoding: .utf8)
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader, crashFileTag: "cli"))
        XCTAssertNil(core.previousCrashReport, "the CLI doesn't collect the app reader's crash")
        XCTAssertEqual(core.diagnostics.faultLogURL.lastPathComponent, "core-faults-cli.log")
        core.close()
        XCTAssertEqual(try String(contentsOf: directory.appendingPathComponent("core-crash-reader.txt"), encoding: .utf8), appTrace)
        XCTAssertTrue(FileManager.default.fileExists(atPath: directory.appendingPathComponent("core-crash-cli.txt").path))
    }
}

/// FFI-3: the crash and fault files' names, rotation and export (`CoreDiagnosticFiles`, shared by the bridge and
/// Settings › Advanced › Mail Engine).
final class CoreDiagnosticFilesTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("diagnostics-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: directory)
    }

    func testEachOpenerHasItsOwnFiles() {
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: false).crashFileName, "core-crash.txt")
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: true).crashFileName, "core-crash-reader.txt")
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: true, tag: "cli").crashFileName, "core-crash-cli.txt")
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: true, tag: "cli").faultLogName, "core-faults-cli.log")
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: false).previousCrashName(0), "core-crash-previous.txt")
        XCTAssertEqual(CoreDiagnosticFiles.Opener(isReader: false).previousCrashName(1), "core-crash-previous-2.txt")
        for tag in ["reader", "previous", "CLI", "", "a-b", "1cli", "abcdefghijklmnopq"] {
            XCTAssertFalse(CoreDiagnosticFiles.isValidTag(tag), tag)
        }
        XCTAssertTrue(CoreDiagnosticFiles.isValidTag("cli"))
    }

    func testCollectingKeepsTheLastFiveCrashes() throws {
        let writer = CoreDiagnosticFiles.Opener(isReader: false)
        for crash in 1...7 {
            try "crash \(crash)\n".write(to: directory.appendingPathComponent(writer.crashFileName), atomically: true, encoding: .utf8)
            XCTAssertEqual(CoreDiagnosticFiles.collectCrash(in: directory, opener: writer), "crash \(crash)\n")
        }
        XCTAssertNil(CoreDiagnosticFiles.collectCrash(in: directory, opener: writer), "reported once")
        let kept = try (0..<5).map {
            try String(contentsOf: directory.appendingPathComponent(writer.previousCrashName($0)), encoding: .utf8)
        }
        XCTAssertEqual(kept, ["crash 7\n", "crash 6\n", "crash 5\n", "crash 4\n", "crash 3\n"])
        XCTAssertFalse(FileManager.default.fileExists(atPath: directory.appendingPathComponent("core-crash-previous-6.txt").path))
    }

    func testTheReportListsEveryOpenersFilesAndExportsThem() throws {
        let files = ["core-crash-previous.txt", "core-crash-reader-previous-2.txt", "core-faults.log", "core-faults-reader.log.1"]
        for (index, name) in files.enumerated() {
            try "\(name) line\nsecond line\n".write(to: directory.appendingPathComponent(name), atomically: true, encoding: .utf8)
            try FileManager.default.setAttributes(
                [.modificationDate: Date(timeIntervalSince1970: 1_000_000 + Double(index))],
                ofItemAtPath: directory.appendingPathComponent(name).path)
        }
        // Not reports: the live crash file, the store.
        try "".write(to: directory.appendingPathComponent("core-crash.txt"), atomically: true, encoding: .utf8)
        try "".write(to: directory.appendingPathComponent("core-mail.sqlite"), atomically: true, encoding: .utf8)
        let report = CoreDiagnosticFiles.report(in: directory)
        XCTAssertEqual(report.crashes.map(\.url.lastPathComponent), ["core-crash-reader-previous-2.txt", "core-crash-previous.txt"])
        XCTAssertEqual(report.latestCrash, Date(timeIntervalSince1970: 1_000_001))
        XCTAssertEqual(report.faultLogs.map(\.lastPathComponent), ["core-faults-reader.log.1", "core-faults.log"])
        XCTAssertEqual(report.faultCount, 4)

        let exportDirectory = directory.appendingPathComponent("export", isDirectory: true)
        let archive = try CoreDiagnosticFiles.archive(report, in: exportDirectory, now: Date(timeIntervalSince1970: 0))
        XCTAssertEqual(archive.pathExtension, "zip")
        let bytes = try Data(contentsOf: archive)
        XCTAssertEqual(Array(bytes.prefix(2)), [0x50, 0x4B], "a zip")
        XCTAssertTrue(CoreDiagnosticFiles.report(in: directory.appendingPathComponent("missing")).isEmpty)
    }
}
