import Foundation
import XCTest
import PlainpostAI
import PlainpostCore
import PlainpostOperations
@testable import PlainpostUI
import Combine

@MainActor
final class WritingStyleCoordinatorTests: XCTestCase {
    /// A store and a job queue in memory. A job runs through the progress steps given, one per
    /// poll, then completes (saving `learnedText`) unless it was cancelled.
    final class Fake {
        var style: WritingStyle?
        var state = WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil)
        var steps: [(Int, Int)] = [(5, 10), (10, 10)]
        var learnedText = "Learned."
        var jobs: [String: PlainpostDurableJob] = [:]
        var polls: [String: Int] = [:]
        var enqueued = 0
        var enqueueCalls = 0
        var cancelled: [String] = []
        var attempts: [Date] = []
        var syncRequests = 0
        var holdForever = false

        func job(id: String, state: PlainpostOperationState, progress: PlainpostOperationProgress? = nil) -> PlainpostDurableJob {
            PlainpostDurableJob(id: id, kind: .aiOperation, payloadJSON: "{}", state: state, idempotencyKey: id, progress: progress)
        }

        func advance(_ id: String) -> PlainpostDurableJob? {
            guard let current = jobs[id] else { return nil }
            guard current.state == .queued || current.state == .running else { return current }
            if cancelled.contains(id) {
                state = WritingStyleState(autoLearnDisabled: state.autoLearnDisabled, lastAutomaticAttemptAt: state.lastAutomaticAttemptAt, nodeChecked: state.nodeChecked, lastFailure: .interrupted)
                jobs[id] = job(id: id, state: .cancelled)
                return jobs[id]
            }
            let poll = polls[id, default: 0]
            polls[id] = poll + 1
            if poll < steps.count || holdForever {
                let step = steps[min(poll, steps.count - 1)]
                jobs[id] = job(id: id, state: .running, progress: .init(current: step.0, total: step.1, phase: "reading", label: "Reading"))
            } else {
                style = WritingStyle(text: learnedText, origin: .learned, learnedAt: Date(), sampleCount: 10, updatedAt: Date())
                jobs[id] = job(id: id, state: .completed)
            }
            return jobs[id]
        }
    }

    private var fake = Fake()
    private var expiry: (@MainActor @Sendable () -> Void)?
    private var endedTasks: [Int] = []

    private func makeCoordinator(platform: WritingStylePlatform = .mac, providerID: String = "openrouter") -> WritingStyleCoordinator {
        let fake = self.fake
        return WritingStyleCoordinator(dependencies: .init(
            loadStyle: { fake.style },
            loadState: { fake.state },
            saveStyle: { fake.style = try $0.validated() },
            clearStyle: { fake.style = nil },
            recordAutomaticAttempt: { fake.attempts.append($0) },
            recordFailure: { failure in
                fake.state = WritingStyleState(autoLearnDisabled: fake.state.autoLearnDisabled, lastAutomaticAttemptAt: fake.state.lastAutomaticAttemptAt, nodeChecked: fake.state.nodeChecked, lastFailure: failure)
            },
            enqueue: {
                // Idempotent, like the real one: a run still going is returned, not doubled.
                fake.enqueueCalls += 1
                if let active = fake.jobs.values.first(where: { $0.state == .queued || $0.state == .running }) { return active.id }
                fake.enqueued += 1
                let id = "job_\(fake.enqueued)"
                fake.jobs[id] = fake.job(id: id, state: .queued)
                return id
            },
            activeJob: { fake.jobs.values.first { $0.state == .queued || $0.state == .running } },
            job: { fake.advance($0) },
            cancelJob: { fake.cancelled.append($0) },
            providerID: { providerID },
            providerName: { "OpenRouter" },
            isNodeUser: { false },
            platform: platform,
            now: { Date(timeIntervalSince1970: 1_000_000) },
            backgroundTask: AgentTurnBackgroundTask(
                begin: { [weak self] _, expiry in self?.expiry = expiry; return 7 },
                end: { [weak self] id in self?.endedTasks.append(id) }
            ),
            pollInterval: .milliseconds(10),
            didChangeStyle: { fake.syncRequests += 1 }
        ))
    }

    func testLearnPublishesProgressThenTheLearnedStyle() async throws {
        let coordinator = makeCoordinator()
        var seen: [WritingStyleLearningProgress] = []
        let observation = coordinator.$progress.sink { if let value = $0 { seen.append(value) } }
        await coordinator.learn()
        observation.cancel()
        XCTAssertEqual(seen.map(\.read), [5, 10])
        XCTAssertEqual(coordinator.style?.text, "Learned.")
        XCTAssertFalse(coordinator.isLearning)
        XCTAssertNil(coordinator.progress)
        XCTAssertNil(coordinator.lastError)
        XCTAssertEqual(fake.syncRequests, 1, "a learned style is offered to your server")
    }

    func testLearnWhileAnAutomaticRunIsActiveFollowsThatRun() async throws {
        fake.jobs["job_auto"] = fake.job(id: "job_auto", state: .running)
        let coordinator = makeCoordinator()
        await coordinator.learn()
        XCTAssertEqual(fake.enqueued, 0, "no second run")
        XCTAssertEqual(fake.enqueueCalls, 1, "asked through enqueue, so a run a killed app left behind starts again")
        XCTAssertEqual(coordinator.style?.text, "Learned.")
    }

    /// At launch, a run already going (in the service, or left by a killed app) is shown and
    /// followed: Settings shows its progress, and it isn't counted as a new automatic attempt.
    func testAutomaticLearningAttachesToARunAlreadyGoing() async throws {
        fake.jobs["job_auto"] = fake.job(id: "job_auto", state: .running)
        let coordinator = makeCoordinator()
        coordinator.considerAutomaticLearning()
        for _ in 0..<200 where fake.style == nil { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(coordinator.style?.text, "Learned.")
        XCTAssertEqual(fake.enqueueCalls, 1)
        XCTAssertTrue(fake.attempts.isEmpty)
    }

    func testBackgroundExpiryCancelsAndSaysInterrupted() async throws {
        fake.holdForever = true
        let coordinator = makeCoordinator(platform: .iPhone)
        let run = Task { await coordinator.learn() }
        while expiry == nil { try await Task.sleep(for: .milliseconds(5)) }
        expiry?()
        XCTAssertEqual(endedTasks, [7], "the assertion ends inside the expiry handler, or iOS ends the app")
        await run.value
        XCTAssertEqual(fake.cancelled, ["job_1"])
        XCTAssertEqual(coordinator.lastError, "Learning was interrupted, try again.")
        XCTAssertNil(coordinator.style)
        XCTAssertEqual(endedTasks, [7])
    }

    func testSavingByHandMarksTheStyleEdited() throws {
        fake.style = WritingStyle(text: "Learned.", origin: .learned, learnedAt: Date(), sampleCount: 3, updatedAt: Date())
        let coordinator = makeCoordinator()
        try coordinator.save(text: "  My own words.  ")
        XCTAssertEqual(fake.style?.origin, .edited)
        XCTAssertEqual(fake.style?.text, "My own words.")
        XCTAssertNil(fake.style?.sampleCount)
        XCTAssertEqual(coordinator.style?.origin, .edited)
        XCTAssertEqual(fake.syncRequests, 1)
    }

    func testAutomaticLearningRecordsItsAttempt() async throws {
        let coordinator = makeCoordinator()
        coordinator.considerAutomaticLearning()
        for _ in 0..<200 where fake.style == nil { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(fake.attempts, [Date(timeIntervalSince1970: 1_000_000)])
        XCTAssertEqual(fake.enqueued, 1)
        XCTAssertEqual(coordinator.style?.text, "Learned.")
    }

    func testNoAutomaticLearningOnTheIPhoneWithTheOnDeviceModel() async throws {
        let coordinator = makeCoordinator(platform: .iPhone, providerID: "foundation")
        coordinator.considerAutomaticLearning()
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(fake.enqueued, 0)
    }

    func testAFailedRunShowsWhyAndKeepsThePreviousStyle() async throws {
        fake.style = WritingStyle(text: "Old.", origin: .edited, updatedAt: Date())
        fake.state = WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: .notEnoughMail)
        let coordinator = makeCoordinator()
        XCTAssertEqual(coordinator.lastError, "There isn't enough sent mail to learn from yet.")
        XCTAssertEqual(coordinator.style?.text, "Old.")
    }
}
