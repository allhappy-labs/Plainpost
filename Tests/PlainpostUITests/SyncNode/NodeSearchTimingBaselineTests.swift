#if DEBUG
import Foundation
import PlainpostCore
import XCTest
@testable import PlainpostUI

/// TEMPORARY (phase 6): N5, the first page of the Node search phase. P6-0 measured the Swift phase
/// (`DeviceNodeProviderSearch`) on the pinned build; since P6-n2 it is `CoreNodeSearchPhase`, the core's `NodeSearch`
/// over a real writer core whose lane (custody signing included) is routed to an in-process Node answering
/// `/v1/search` with a 50-hit page (`CoreNodeSearchFixture`). `held`: every hit is already on the device; `mirrored`:
/// none is, so the core mirrors each first (coordinates, then each message read from the Node, one page commit), where
/// the pinned Swift test's bridge committed each hit in process. N1–N4 are `NodeClientTimingBaselineTests`; same env
/// knobs and line format (`PLAINPOST_NODE_TIMING=1`, `PLAINPOST_NODE_TIMING_SAMPLES`, `PLAINPOST_NODE_TIMING_OUT`).
final class NodeSearchTimingBaselineTests: XCTestCase {
    func testN5NodeSearchFirstPage() async throws {
        let environment = ProcessInfo.processInfo.environment
        guard environment["PLAINPOST_NODE_TIMING"] == "1" else { throw XCTSkip("set PLAINPOST_NODE_TIMING=1 to run the N5 timing") }
        let samples = max(1, Int(environment["PLAINPOST_NODE_TIMING_SAMPLES"] ?? "") ?? 200)
        let fixture = try await CoreNodeSearchFixture()
        defer { fixture.close() }
        addTeardownBlock { [directory = fixture.directory] in CoreNodeSearchFixture.removeFiles(at: directory) }
        let phase = fixture.phase()
        let heldIDs = (0..<50).map { "held-\($0)" }

        func run(_ label: String, ids: @escaping @Sendable (Int) -> [String]) async throws {
            await fixture.node.answerEveryPage(ids)
            var wall: [Double] = []
            for _ in 0..<samples {
                let start = ContinuousClock.now
                let page = try await phase.page(MailSearchRequest(query: "lighthouse"))
                let elapsed = start.duration(to: .now)
                wall.append(Double(elapsed.components.seconds) * 1_000 + Double(elapsed.components.attoseconds) / 1e15)
                XCTAssertEqual(page.hits.count, 50, label)
            }
            let sorted = wall.sorted()
            func p(_ q: Double) -> Double { sorted[min(sorted.count - 1, max(0, Int((q * Double(sorted.count)).rounded(.up)) - 1))] }
            let values = ["n": Double(samples), "p50_ms": p(0.5), "p95_ms": p(0.95), "max_ms": sorted.last ?? 0]
            print("NODE_TIMING N5.\(label) " + values.keys.sorted().map { "\($0)=\(String(format: "%.3f", values[$0]!))" }.joined(separator: " "))
            var object: [String: Any] = values
            object["metric"] = "N5.\(label)"
            if let path = environment["PLAINPOST_NODE_TIMING_OUT"], !path.isEmpty,
               var line = try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys]) {
                line.append(0x0A)
                if let handle = FileHandle(forWritingAtPath: path) { handle.seekToEndOfFile(); handle.write(line); try? handle.close() }
                else { FileManager.default.createFile(atPath: path, contents: line) }
            }
        }
        // The held hits are mirrored once first (untimed), as the pinned test committed them before timing.
        await fixture.node.answerEveryPage { _ in heldIDs }
        let warm = try await phase.page(MailSearchRequest(query: "lighthouse"))
        XCTAssertEqual(warm.hits.count, 50)
        try await run("held") { _ in heldIDs }
        try await run("mirrored") { sample in (0..<50).map { "fresh-\(sample)-\($0)" } }
    }
}
#endif
