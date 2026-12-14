import Foundation
import PlainpostCore

/// The service's Node mirror as the app reads it: its passes and each Node account's state.
/// No credential, address or path: account IDs, two counts and a time.
public struct PlainpostNodeMirrorStatus: Equatable, Sendable, Codable {
    public var inFlight: Bool
    public var finished: Int
    public var lastSucceededAt: Date?
    public var ready: [String]
    public var unreachable: [String]
    public var noLongerOnSyncNode: [String]
    /// The accounts the Node holds but can't serve now. Absent from a service older than this app, which reads as
    /// none.
    public var unavailableOnSyncNode: [String]

    private enum CodingKeys: String, CodingKey {
        case inFlight, finished, lastSucceededAt, ready, unreachable, noLongerOnSyncNode, unavailableOnSyncNode
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        inFlight = try container.decode(Bool.self, forKey: .inFlight)
        finished = try container.decode(Int.self, forKey: .finished)
        lastSucceededAt = try container.decodeIfPresent(Date.self, forKey: .lastSucceededAt)
        ready = try container.decode([String].self, forKey: .ready)
        unreachable = try container.decode([String].self, forKey: .unreachable)
        noLongerOnSyncNode = try container.decode([String].self, forKey: .noLongerOnSyncNode)
        unavailableOnSyncNode = try container.decodeIfPresent([String].self, forKey: .unavailableOnSyncNode) ?? []
    }

    public init(passes: DeviceNodeMirrorPasses, states: [AccountID: DeviceNodeAccountState]) {
        inFlight = passes.inFlight
        finished = passes.finished
        lastSucceededAt = passes.lastSucceededAt
        func ids(_ state: DeviceNodeAccountState) -> [String] {
            states.filter { $0.value == state }.map(\.key.rawValue).sorted()
        }
        ready = ids(.ready)
        unreachable = ids(.unreachable)
        noLongerOnSyncNode = ids(.noLongerOnSyncNode)
        unavailableOnSyncNode = ids(.unavailableOnSyncNode)
    }

    public var passes: DeviceNodeMirrorPasses {
        DeviceNodeMirrorPasses(inFlight: inFlight, finished: finished, lastSucceededAt: lastSucceededAt)
    }

    public var states: [AccountID: DeviceNodeAccountState] {
        var states: [AccountID: DeviceNodeAccountState] = [:]
        for id in ready { states[AccountID(id)] = .ready }
        for id in unreachable { states[AccountID(id)] = .unreachable }
        for id in noLongerOnSyncNode { states[AccountID(id)] = .noLongerOnSyncNode }
        for id in unavailableOnSyncNode { states[AccountID(id)] = .unavailableOnSyncNode }
        return states
    }
}

/// The service's word, to the app, that a Node mirror pass committed mail: the app runs the
/// same post-sync work (Smart Inbox, search upkeep) a Direct sync gets. A hint only, with no
/// payload; the app reads the store.
public enum PlainpostNodeMirrorSignal {
    public static let mailCommittedName = Notification.Name("com.marynavdovenko.Plainpost.nodeMirrorCommitted")

    public static func postMailCommitted() {
#if os(macOS)
        DistributedNotificationCenter.default().postNotificationName(
            mailCommittedName, object: nil, userInfo: nil, deliverImmediately: true
        )
#endif
    }
}

/// The Mac's Sync Node mirror, which its service runs: the app's `DeviceNodeMirrorObserving`
/// over XPC (`PlainpostNodeAccountCommand.wakeMirror` / `.mirrorStatus`), and the service's
/// commit signal for the post-sync work. A service that doesn't answer reads as no mirror.
public actor PlainpostServiceNodeMirror: DeviceNodeMirrorObserving {
    private let client: any PlainpostServiceClientProtocol
    private let notificationCenter: NotificationCenter
    /// Set and cleared on the actor only; `deinit` reads it last.
    nonisolated(unsafe) private var observer: NSObjectProtocol?
    private var afterMirroring: (@Sendable ([AccountID]) async -> Void)?
    private var running = false
    private var pending = false

    /// `notificationCenter` is the distributed center on the Mac; tests pass their own.
    public init(client: any PlainpostServiceClientProtocol, notificationCenter: NotificationCenter? = nil) {
        self.client = client
#if os(macOS)
        self.notificationCenter = notificationCenter ?? DistributedNotificationCenter.default()
#else
        self.notificationCenter = notificationCenter ?? .default
#endif
    }

    deinit {
        if let observer { notificationCenter.removeObserver(observer) }
    }

    public func wakeMirror() async {
        _ = try? await client.performNodeAccountCommand(.wakeMirror)
    }

    public var mirrorPasses: DeviceNodeMirrorPasses {
        get async { await observedMirrorPasses ?? DeviceNodeMirrorPasses(inFlight: false, finished: 0) }
    }

    /// Nil when the service didn't answer: Sync now keeps waiting instead of reading a reset.
    public var observedMirrorPasses: DeviceNodeMirrorPasses? {
        get async { await status()?.passes }
    }

    public func accountStates() async -> [AccountID: DeviceNodeAccountState] {
        await status()?.states ?? [:]
    }

    private func status() async -> PlainpostNodeMirrorStatus? {
        (try? await client.performNodeAccountCommand(.mirrorStatus))?.mirror
    }

    public func setAfterMirroring(_ work: (@Sendable ([AccountID]) async -> Void)?) async {
        afterMirroring = work
        if let observer, work == nil {
            notificationCenter.removeObserver(observer)
            self.observer = nil
        } else if observer == nil, work != nil {
            observer = notificationCenter.addObserver(
                forName: PlainpostNodeMirrorSignal.mailCommittedName, object: nil, queue: nil
            ) { [weak self] _ in
                Task { await self?.mirrorCommitted() }
            }
        }
    }

    /// A burst of commits runs the work once more after the current run, not once each.
    func mirrorCommitted() async {
        guard !running else { pending = true; return }
        running = true
        defer { running = false }
        repeat {
            pending = false
            await afterMirroring?([])
        } while pending
    }
}
