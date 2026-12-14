import Combine
import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostOperations

/// The app's side of the writing style: what Settings shows, learning on request or on its
/// own (`WritingStyleAutoLearnPolicy`), and hand edits. Learning runs as a background job (in
/// the service on the Mac, in this process on the iPhone); this follows the job's row.
@MainActor
final class WritingStyleCoordinator: ObservableObject {
    struct Dependencies {
        var loadStyle: () -> WritingStyle?
        var loadState: () -> WritingStyleState
        var saveStyle: (WritingStyle) throws -> Void
        var clearStyle: () throws -> Void
        var recordAutomaticAttempt: (Date) -> Void
        var recordFailure: (WritingStyleLearningFailure?) -> Void
        var enqueue: () async throws -> String
        var activeJob: () -> PlainpostDurableJob?
        var job: (String) -> PlainpostDurableJob?
        var cancelJob: (String) -> Void
        var providerID: () -> String
        var providerName: () -> String
        var isNodeUser: () -> Bool
        var platform: WritingStylePlatform
        var now: () -> Date
        var backgroundTask: AgentTurnBackgroundTask
        var pollInterval: Duration
        /// The style changed here: offer it to the Sync Node.
        var didChangeStyle: () -> Void
    }

    static let interruptedMessage = "Learning was interrupted, try again."
    static let notEnoughMailMessage = "There isn't enough sent mail to learn from yet."
    static let failedMessage = "Learning didn't finish. Your previous style is kept."

    @Published private(set) var style: WritingStyle?
    @Published private(set) var state: WritingStyleState
    @Published private(set) var progress: WritingStyleLearningProgress?
    @Published private(set) var isLearning = false
    @Published private(set) var lastError: String?

    private let dependencies: Dependencies
    private var runningJobID: String?

    init(dependencies: Dependencies) {
        self.dependencies = dependencies
        style = dependencies.loadStyle()
        state = dependencies.loadState()
        lastError = Self.message(for: state.lastFailure)
    }

    var providerName: String { dependencies.providerName() }
    /// AI is off: nothing is learned, on request or on its own.
    var isAIOff: Bool { dependencies.providerID() == AIProviderSelection.offProviderID }
    static let turnOnAIMessage = "Turn on AI to learn your style"
    var isNodeUser: Bool { dependencies.isNodeUser() }

    func reload() {
        style = dependencies.loadStyle()
        state = dependencies.loadState()
        lastError = Self.message(for: state.lastFailure)
    }

    /// Learns now, or follows a run already going (an automatic one, or one from another window).
    func learn() async {
        await run(automatic: false)
    }

    func cancel() {
        guard let runningJobID else { return }
        dependencies.cancelJob(runningJobID)
    }

    func save(text: String) throws {
        let now = dependencies.now()
        try dependencies.saveStyle(WritingStyle(text: text, origin: .edited, updatedAt: now))
        reload()
        dependencies.didChangeStyle()
    }

    func clear() throws {
        try dependencies.clearStyle()
        reload()
        dependencies.didChangeStyle()
    }

    /// At launch, and after each user-record sync: learn once on its own when the policy says so.
    func considerAutomaticLearning() {
        reload()
        guard !isLearning else { return }
        // A run already going (in the service, or one a killed app left behind) is followed, so
        // Settings shows it and it is driven again; it isn't a new automatic attempt.
        if dependencies.activeJob() != nil {
            Task { await run(automatic: false) }
            return
        }
        let isRunning = false
        guard WritingStyleAutoLearnPolicy.shouldLearn(
            hasStyle: style != nil, state: state, isNodeUser: dependencies.isNodeUser(),
            providerID: dependencies.providerID(), platform: dependencies.platform,
            isRunning: isRunning, now: dependencies.now()
        ) else { return }
        Task { await run(automatic: true) }
    }

    private func run(automatic: Bool) async {
        guard !isLearning, !isAIOff else { return }
        isLearning = true
        lastError = nil
        defer {
            isLearning = false
            progress = nil
            runningJobID = nil
        }
        // Always through the idempotent enqueue: it returns a run still going instead of
        // starting another, and gives a run nobody drives a runner again.
        if automatic, dependencies.activeJob() == nil { dependencies.recordAutomaticAttempt(dependencies.now()) }
        let jobID: String
        do {
            jobID = try await dependencies.enqueue()
        } catch {
            dependencies.recordFailure(.failed)
            reload()
            return
        }
        runningJobID = jobID
        // The iPhone gets a little time to finish in the background. When it runs out, the run is
        // cancelled and the previous style stays.
        // iOS ends an app whose assertion is still held when time runs out, so the expiry
        // handler releases it itself; the run's end then has nothing left to release.
        let assertion = BackgroundAssertion()
        let backgroundTask = dependencies.backgroundTask
        assertion.id = backgroundTask.begin("Learning your writing style") { [weak self, assertion] in
            self?.dependencies.cancelJob(jobID)
            self?.dependencies.recordFailure(.interrupted)
            assertion.end(using: backgroundTask)
        }
        defer { assertion.end(using: backgroundTask) }

        var finished: PlainpostDurableJob?
        while finished == nil {
            guard let job = dependencies.job(jobID) else { break }
            switch job.state {
            case .completed, .failed, .cancelled, .deliveryUncertain:
                finished = job
            default:
                if let current = job.progress, let total = current.total, total > 0 {
                    progress = WritingStyleLearningProgress(read: current.current, total: total)
                }
                try? await Task.sleep(for: dependencies.pollInterval)
            }
        }
        if finished?.state == .cancelled, dependencies.loadState().lastFailure == nil {
            dependencies.recordFailure(.interrupted)
        }
        reload()
        if finished?.state == .completed { dependencies.didChangeStyle() }
    }

    static func message(for failure: WritingStyleLearningFailure?) -> String? {
        switch failure {
        case .interrupted: interruptedMessage
        case .notEnoughMail: notEnoughMailMessage
        case .failed: failedMessage
        case nil: nil
        }
    }
}

/// A background-task assertion that is released once, by whichever comes first: the run's end
/// or the system's expiry handler.
@MainActor
private final class BackgroundAssertion {
    var id: Int?

    func end(using backgroundTask: AgentTurnBackgroundTask) {
        guard let id else { return }
        self.id = nil
        backgroundTask.end(id)
    }
}
