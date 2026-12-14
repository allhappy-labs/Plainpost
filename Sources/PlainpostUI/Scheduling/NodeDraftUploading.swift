import Foundation
import PlainpostCore

/// What a draft upload to the Sync Node ended as. Scheduling requires `.confirmed`: the
/// Node must hold the draft before a job may name it.
public enum NodeDraftUploadOutcome: Equatable, Sendable {
    /// `pin`: the content the save put on the Node and the revision it leaves the draft at
    /// once filed, which the scheduled send pins (nil when unknown: no pin).
    case confirmed(pin: NodeDraftPin?)
    /// The Node didn't answer, or the account fell back to its provider. A journaled save
    /// may still land later, which leaves the draft in Drafts.
    case nodeUnreachable
    case failed(String)
}

public protocol NodeDraftUploading: Sendable {
    /// `baseRevision`: the Node revision an edit started from, which the save expects.
    /// Nil expects the Node's current revision (a first upload).
    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome
}

/// The iPhone: the device's Node mail bridge saves the draft on the Node.
public struct DeviceNodeDraftUploader: NodeDraftUploading {
    private let bridge: any DeviceNodeMailBridging

    public init(bridge: any DeviceNodeMailBridging) {
        self.bridge = bridge
    }

    public func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        let saved = try await bridge.saveDraftForSchedule(draft, baseRevision: baseRevision)
        return switch saved.outcome {
        case .confirmed: .confirmed(pin: saved.pin)
        case .waitingForNode: .nodeUnreachable
        case .uncertain: .failed("\(NodeWording.current.theNameCapitalized) didn't confirm the draft. Try again.")
        case let .failed(message): .failed(message)
        }
    }
}
