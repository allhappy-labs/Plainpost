import CoreFoundation
import Foundation
import os

/// The hot interactions' signposts (client-runtime design §7.1; #36's budgets), one interval each, in both apps.
///
/// An interval begins where the input lands in shared code and ends after the main thread has committed the frame
/// that shows its result (`afterCommit`: the run loop's last observer before it sleeps, after Core Animation's
/// commit), so it covers the model work, SwiftUI's or AppKit's update and layout, but not the render server.
/// The end carries the duration (`ms=`), also logged as an info line (`interaction <name> ms=… outcome=…`) that
/// `Scripts/measure-interaction-budgets.sh` reads from the unified log; Instruments shows the same intervals
/// (subsystem `com.plainpost.performance`, category `interaction`).
///
/// | Interval | Begins | Ends (after the commit) |
/// |---|---|---|
/// | `ActionFeedback` | a list action (archive, trash, move, flag, read) | its row gone or restyled |
/// | `UndoFeedback` | Undo inside the undo window | the row back |
/// | `SearchResults` | a keystroke in search | that query's first results shown |
/// | `ConversationOpen` | a conversation opened | its messages in the reader (HTML bodies render after) |
/// | `LoadMorePage` | load more | the page's rows shown (`page=`) |
/// | `ScrollStep` | one scroll step (the measuring probe's) | the rows it brings in laid out |
/// | `RemoteChangePatched` | a change committed elsewhere (`core_changes.created`) | its row patched; lands with B2/B3 |
@MainActor
enum InteractionSignposts {
    enum Interaction: String, CaseIterable, Sendable {
        case actionFeedback = "ActionFeedback"
        case undoFeedback = "UndoFeedback"
        case searchResults = "SearchResults"
        case conversationOpen = "ConversationOpen"
        case loadMorePage = "LoadMorePage"
        case scrollStep = "ScrollStep"
        case remoteChangePatched = "RemoteChangePatched"
    }

    nonisolated static let subsystem = "com.plainpost.performance"
    nonisolated static let category = "interaction"
    private static let signposter = OSSignposter(subsystem: subsystem, category: category)
    /// The same ends as plain log lines (`interaction <name> ms=… outcome=…`): what the harness reads.
    private static let logger = Logger(subsystem: subsystem, category: category)
    /// Past this an interval that never saw its result ends as `timeout`, so a lost one can't pile up.
    static let timeout: Duration = .seconds(10)

    /// One running interval.
    struct Token {
        fileprivate let id: UInt64
    }

    private struct Running {
        let id: UInt64
        let interaction: Interaction
        let state: OSSignpostIntervalState
        let start: ContinuousClock.Instant
        let detail: String
        /// The model shows the result: the interval ends after the next commit.
        let until: ((InboxViewModel) -> Bool)?
    }

    private static var running: [Running] = []
    private static var nextID: UInt64 = 0
    /// The newest mailbox model a snapshot store published, so an interval whose result already shows ends at once.
    private static var currentModel: (() -> InboxViewModel?)?

    /// Begins `interaction`. With `until`, it ends by itself after the first commit where the published model
    /// satisfies it (checked now and on every `modelPublished`); without, the caller ends it.
    @discardableResult
    static func begin(_ interaction: Interaction, _ detail: String = "", until: ((InboxViewModel) -> Bool)? = nil) -> Token {
        dropTimedOut()
        nextID &+= 1
        let state: OSSignpostIntervalState = switch interaction {
        case .actionFeedback: signposter.beginInterval("ActionFeedback", "\(detail, privacy: .public)")
        case .undoFeedback: signposter.beginInterval("UndoFeedback", "\(detail, privacy: .public)")
        case .searchResults: signposter.beginInterval("SearchResults", "\(detail, privacy: .public)")
        case .conversationOpen: signposter.beginInterval("ConversationOpen", "\(detail, privacy: .public)")
        case .loadMorePage: signposter.beginInterval("LoadMorePage", "\(detail, privacy: .public)")
        case .scrollStep: signposter.beginInterval("ScrollStep", "\(detail, privacy: .public)")
        case .remoteChangePatched: signposter.beginInterval("RemoteChangePatched", "\(detail, privacy: .public)")
        }
        let entry = Running(id: nextID, interaction: interaction, state: state, start: .now, detail: detail, until: until)
        running.append(entry)
        if let until, let model = currentModel?(), until(model) { endAfterCommit(Token(id: entry.id)) }
        return Token(id: entry.id)
    }

    /// Ends the interval after the main thread commits the frame now being built.
    static func endAfterCommit(_ token: Token, _ detail: String? = nil) {
        guard let index = running.firstIndex(where: { $0.id == token.id }) else { return }
        let entry = running.remove(at: index)
        afterCommit { finish(entry, outcome: "shown", detail: detail) }
    }

    /// Ends the interval now, as superseded or abandoned: not a measurement of its budget.
    static func cancel(_ token: Token?, _ outcome: String = "superseded") {
        guard let token, let index = running.firstIndex(where: { $0.id == token.id }) else { return }
        finish(running.remove(at: index), outcome: outcome, detail: nil)
    }

    /// A snapshot store published `model`: intervals waiting for what it shows end after this frame commits.
    static func modelPublished(_ model: InboxViewModel, source: @escaping () -> InboxViewModel?) {
        currentModel = source
        guard !running.isEmpty else { return }
        dropTimedOut()
        let shown = running.filter { $0.until?(model) == true }
        guard !shown.isEmpty else { return }
        running.removeAll { entry in shown.contains { $0.id == entry.id } }
        afterCommit { for entry in shown { finish(entry, outcome: "shown", detail: nil) } }
    }

    /// Runs `body` once, after the main run loop's current pass has committed its frame: the last observer before
    /// the run loop sleeps (Core Animation commits in an earlier one), in every mode, so scroll tracking too.
    static func afterCommit(_ body: @escaping @MainActor () -> Void) {
        let observer = CFRunLoopObserverCreateWithHandler(
            kCFAllocatorDefault, CFRunLoopActivity.beforeWaiting.rawValue, false, CFIndex.max
        ) { _, _ in
            MainActor.assumeIsolated { body() }
        }
        CFRunLoopAddObserver(CFRunLoopGetMain(), observer, .commonModes)
        // Wake the run loop in case nothing else is about to: the frame being built is then committed now.
        CFRunLoopWakeUp(CFRunLoopGetMain())
    }

    private static func dropTimedOut() {
        let now = ContinuousClock.now
        let expired = running.filter { now - $0.start > timeout }
        guard !expired.isEmpty else { return }
        running.removeAll { now - $0.start > timeout }
        for entry in expired { finish(entry, outcome: "timeout", detail: nil) }
    }

    private static func finish(_ entry: Running, outcome: String, detail: String?) {
        let elapsed = ContinuousClock.now - entry.start
        // A result that took past the timeout is a lost interval (a field left with a query, a read that stalled),
        // not a measurement of its budget.
        let outcome = outcome == "shown" && elapsed > timeout ? "timeout" : outcome
        let milliseconds = Double(elapsed.components.seconds) * 1000 + Double(elapsed.components.attoseconds) / 1e15
        let message = String(format: "ms=%.2f outcome=%@", milliseconds, outcome)
            + [entry.detail, detail ?? ""].filter { !$0.isEmpty }.map { " " + $0 }.joined()
        switch entry.interaction {
        case .actionFeedback: signposter.endInterval("ActionFeedback", entry.state, "\(message, privacy: .public)")
        case .undoFeedback: signposter.endInterval("UndoFeedback", entry.state, "\(message, privacy: .public)")
        case .searchResults: signposter.endInterval("SearchResults", entry.state, "\(message, privacy: .public)")
        case .conversationOpen: signposter.endInterval("ConversationOpen", entry.state, "\(message, privacy: .public)")
        case .loadMorePage: signposter.endInterval("LoadMorePage", entry.state, "\(message, privacy: .public)")
        case .scrollStep: signposter.endInterval("ScrollStep", entry.state, "\(message, privacy: .public)")
        case .remoteChangePatched: signposter.endInterval("RemoteChangePatched", entry.state, "\(message, privacy: .public)")
        }
        logger.info("interaction \(entry.interaction.rawValue, privacy: .public) \(message, privacy: .public)")
        finished?(entry.interaction, milliseconds, outcome)
    }

    /// Tests: each ended interval, with its duration and outcome.
    static var finished: ((Interaction, Double, String) -> Void)?

    /// Tests: forgets every running interval (another test's) without ending it.
    static func resetForTesting() {
        running.removeAll()
        currentModel = nil
    }
}

extension InboxMailAction {
    /// The action's kind for a signpost: never a folder path, which is the user's.
    var signpostName: String {
        switch self {
        case .markRead: "markRead"
        case .markUnread: "markUnread"
        case .archive: "archive"
        case .delete: "trash"
        case .deletePermanently: "deletePermanently"
        case .flag: "flag"
        case .unflag: "unflag"
        case .move: "move"
        case .markAsJunk: "junk"
        case .markNotJunk: "notJunk"
        }
    }
}
