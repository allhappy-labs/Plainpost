import Foundation

/// A draft save the core refused by its revision (#37; conversation-state design §3.5): nothing was written.
/// Thrown by the core bridge for a core-api `draft_conflict` that names a `draftConflict`, and by a Node save whose
/// dispatch carries one (`NodeClientDispatch.draftConflict`). A plain `draft_conflict` (an `expectedHash` mismatch)
/// stays `DraftOptimisticUpdateError.conflict`.
public struct DraftRevisionConflict: Error, Equatable, Sendable, LocalizedError {
    public enum Location: String, Equatable, Sendable {
        /// Another writer on this device (a second window, an agent, the CLI) saved the draft since it was opened.
        case local
        /// A newer copy of the draft is in the account's Drafts folder, or its copy is gone (`current` 0).
        case server
        /// The Sync Node's draft moved on since this device's last save of it (`current` 0: unknown or gone).
        case node
    }

    public let location: Location
    /// The revision the save found instead of its base: what "keep my version" replaces.
    public let current: Int64

    public init(location: Location, current: Int64) {
        self.location = location
        self.current = current
    }

    /// For the CLI and logs; compose words the choice itself (`ComposeDraftConflict`).
    public var errorDescription: String? {
        switch location {
        case .local: "The draft changed here since it was opened (revision \(current)). Reload it."
        case .server where current == 0, .node where current == 0:
            "The draft's saved copy is gone: it was sent, discarded or taken over elsewhere."
        case .server, .node: "The draft changed on another device (revision \(current))."
        }
    }
}
