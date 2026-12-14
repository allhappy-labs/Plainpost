import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The cut-over of the pending switches from Swift's store to the core's (phase 6 plan, decision 9; P6-sw): once
/// per store, before the core's first pass, the entries Swift kept in the defaults (`NodePendingSwitchStore`) go
/// to the writer core (`ImportNodePendingSwitches`), and the defaults key goes only after the core said ok. A
/// failed import keeps the key and runs again on the next launch; a repeat adds nothing (the core's own entry for
/// an account wins).
///
/// The store to read is the host's: the Mac service's `UserDefaults.standard` under the membership's account ID
/// (or `device` without one), the iPhone app's `UserDefaults.standard` under `device`.
public enum NodePendingSwitchImport {
    /// The request for `entries`: Unix-second times; a stopped switch's problem code (`""` when it had none to
    /// report: the core keeps it stopped, unreported); a waiting one sends no code.
    public static func request(plainpostAccountID: String, entries: [NodePendingSwitch]) -> CoreAPIV1.ImportNodePendingSwitches {
        .init(plainpostAccountID: plainpostAccountID, entries: entries.map { entry in
            .init(accountID: entry.accountID.rawValue,
                  recordedAt: entry.recordedAt.timeIntervalSince1970,
                  failingSince: entry.failingSince?.timeIntervalSince1970,
                  problemCode: entry.problem.map { $0.code ?? "" })
        })
    }

    /// Imports the store's entries into the core and removes the defaults key once it answered ok. Answers how
    /// many entries the core took (0 with nothing stored: nothing is sent). Throws the submit's error, or
    /// `Unexpected` for an answer of another kind; the key stays either way.
    @discardableResult
    public static func run(
        store: NodePendingSwitchStore,
        plainpostAccountID: String,
        submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    ) async throws -> Int {
        let entries = store.load()
        guard !entries.isEmpty else { return 0 }
        let answer = try await submit(.importNodePendingSwitches(request(plainpostAccountID: plainpostAccountID, entries: entries)))
        guard case .importNodePendingSwitchesResult(let result) = answer else { throw Unexpected() }
        store.removeAll(ifStill: entries)
        return result.imported
    }

    public struct Unexpected: Error, Equatable {}
}
