import Foundation
import PlainpostCore

/// A device Sync Node bridge that records what reaches it and answers `outcome`.
public actor RecordingDeviceNodeMailBridge: DeviceNodeMailBridging {
    public private(set) var performed: [(MailIntentKind, MessageID)] = []
    public private(set) var performedFolders: [String?] = []
    public private(set) var savedDrafts: [Draft] = []
    public private(set) var sentDrafts: [Draft] = []
    public private(set) var wakes = 0
    public var outcome: DeviceNodeMailOutcome = .confirmed
    public var states: [AccountID: DeviceNodeAccountState] = [:]

    public init() {}

    public func setOutcome(_ outcome: DeviceNodeMailOutcome) { self.outcome = outcome }
    public func setStates(_ states: [AccountID: DeviceNodeAccountState]) { self.states = states }

    public var performedMessageIDs: [MessageID] { performed.map(\.1) }
    public var performedKinds: [MailIntentKind] { performed.map(\.0) }

    public func start() async {}
    public func stop() async {}
    /// Runs on each wake, as a mirror pass would land mail.
    public var onWake: (@Sendable () async -> Void)?
    public func setOnWake(_ hook: @escaping @Sendable () async -> Void) { onWake = hook }

    public func wake() async {
        wakes += 1
        await onWake?()
    }

    /// The runtime's work after a pass that brought mail in; `mirrored(_:)` runs it.
    public private(set) var afterMirroring: (@Sendable ([AccountID]) async -> Void)?
    public func setAfterMirroring(_ work: (@Sendable ([AccountID]) async -> Void)?) { afterMirroring = work }
    /// Stands in for a mirror pass that brought mail in for `accountIDs`.
    public func mirrored(_ accountIDs: [AccountID]) async { await afterMirroring?(accountIDs) }

    /// What `mirrorPasses` answers; nil answers an idle mirror whose every wake ran a pass that has ended (as a real
    /// mirror's woken pass does).
    public var passes: (@Sendable () -> DeviceNodeMirrorPasses)?
    public func setPasses(_ passes: @escaping @Sendable () -> DeviceNodeMirrorPasses) { self.passes = passes }
    public var mirrorPasses: DeviceNodeMirrorPasses { passes?() ?? DeviceNodeMirrorPasses(inFlight: false, finished: mirrorWakes) }

    public private(set) var mirrorWakes = 0
    public func wakeMirror() async {
        mirrorWakes += 1
        await onWake?()
    }

    /// Runs inside each perform, after it is recorded and before it answers: as the Node's
    /// round trip would, it can hold the answer back.
    public var onPerform: (@Sendable () async -> Void)?
    public func setOnPerform(_ hook: @escaping @Sendable () async -> Void) { onPerform = hook }

    public func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> DeviceNodeMailOutcome {
        performed.append((kind, messageID))
        performedFolders.append(folder)
        await onPerform?()
        return outcome
    }

    public func saveDraft(_ draft: Draft) async throws -> DeviceNodeMailOutcome {
        savedDrafts.append(draft)
        return outcome
    }

    public func send(_ draft: Draft) async throws -> DeviceNodeMailOutcome {
        sentDrafts.append(draft)
        return outcome
    }

    public private(set) var completeHistoryRequests: [AccountID] = []
    public func downloadCompleteHistory(for accountID: AccountID) async throws { completeHistoryRequests.append(accountID) }

    public func accountStates() async -> [AccountID: DeviceNodeAccountState] { states }
}
