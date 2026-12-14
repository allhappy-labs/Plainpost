import Foundation
import PlainpostProtocolTypes
import Synchronization

/// The Swift side of the core's host-request registry (P6-a; the Go side is P6-a0's `registerHostRequest`):
/// the process core's host handler routes each host request to the family that owns its kind. A family is
/// declared once with the kinds it answers and what to say while nothing answers them; a component then
/// installs (or uninstalls, with nil) its answerer. The credential vault's secrets (`CoreSecretHost`) are
/// one family; the Node host ports (`CoreNodeSessionHost`, in PlainpostCoreNodeStore)
/// are others. Families answer in the bridge's host executor, one request at a time.
public enum CoreHostRequests {
    /// Answers one host request of the family's kinds.
    public typealias Answer = @Sendable (CoreAPIV1.HostRequest) async throws -> CoreAPIV1.HostResult

    /// A family of host-request kinds.
    public struct Family: Sendable {
        public let name: String
        /// Whether `request` is one of the family's kinds.
        public let owns: @Sendable (CoreAPIV1.HostRequest) -> Bool
        /// The error message while no answerer is installed.
        public let unavailable: String
        /// Runs when a writer core of the process closes or resets its store (`writerCoreStopped`): state a
        /// family keeps for that core's work (the Node lane's custody leases) ends with it.
        public let writerCoreStopped: (@Sendable () -> Void)?
        /// How long a request waits for the family's answerer while none is installed yet, before it is answered
        /// unavailable. The secrets family's (CR-6): a writer core resumes the account deletions a crash left as soon
        /// as it opens, and their `SecretDelete` reaches the process before the composition could install the vault
        /// (it needs the store, which needs the core's file): a short wait lets them finish at this open.
        public var waitsForInstall: Duration?
        #if DEBUG
        /// DEBUG only: answered beside the host executor's queue, not in it. A request that stands for the
        /// network (the debug fixture Node's wire, with its simulated latency) mustn't hold up every other host
        /// request, as a real Node's requests, made by the core itself, never do. A release family can't opt in.
        public let answersConcurrently: Bool
        #endif

        public init(name: String, unavailable: String, writerCoreStopped: (@Sendable () -> Void)? = nil,
                    owns: @escaping @Sendable (CoreAPIV1.HostRequest) -> Bool) {
            self.name = name; self.owns = owns; self.unavailable = unavailable; self.writerCoreStopped = writerCoreStopped
            #if DEBUG
            self.answersConcurrently = false
            #endif
        }

        #if DEBUG
        /// A DEBUG family that may answer beside the executor's queue (`answersConcurrently`).
        public init(name: String, unavailable: String, writerCoreStopped: (@Sendable () -> Void)? = nil,
                    answersConcurrently: Bool,
                    owns: @escaping @Sendable (CoreAPIV1.HostRequest) -> Bool) {
            self.name = name; self.owns = owns; self.unavailable = unavailable; self.writerCoreStopped = writerCoreStopped
            self.answersConcurrently = answersConcurrently
        }
        #endif
    }

    public struct Unavailable: Error, CustomStringConvertible {
        public let description: String

        public init(description: String) {
            self.description = description
        }
    }

    private struct Entry {
        let family: Family
        var answer: Answer?
    }

    private static let entries = Mutex<[Entry]>([Entry(family: CoreSecretHost.family, answer: nil)])

    #if DEBUG
    /// Whether any declared family answers concurrently: until one does, the executor never decodes a request to ask.
    private static let anyConcurrent = Atomic<Bool>(false)
    #endif

    /// Installs `answer` for `family` (declaring the family the first time), or uninstalls it with nil.
    public static func install(_ family: Family, _ answer: Answer?) {
        #if DEBUG
        if family.answersConcurrently { anyConcurrent.store(true, ordering: .releasing) }
        #endif
        entries.withLock { entries in
            if let index = entries.firstIndex(where: { $0.family.name == family.name }) {
                entries[index].answer = answer
            } else {
                entries.append(Entry(family: family, answer: answer))
            }
        }
    }

    /// Declares `family` without touching its answerer (installed or not), so its `writerCoreStopped` runs.
    public static func declare(_ family: Family) {
        #if DEBUG
        if family.answersConcurrently { anyConcurrent.store(true, ordering: .releasing) }
        #endif
        entries.withLock { entries in
            if !entries.contains(where: { $0.family.name == family.name }) { entries.append(Entry(family: family, answer: nil)) }
        }
    }

    /// A writer core closed or is resetting its store: each declared family's `writerCoreStopped` runs
    /// (installed or not), outside the registry's lock.
    public static func writerCoreStopped() {
        let hooks = entries.withLock { entries in entries.compactMap(\.family.writerCoreStopped) }
        for hook in hooks { hook() }
    }

    #if DEBUG
    /// Whether a DEBUG family declared to answer concurrently (`answersConcurrently`) exists at all.
    public static var hasConcurrentFamilies: Bool { anyConcurrent.load(ordering: .acquiring) }

    /// Whether the family that owns `request`'s kind answers beside the executor's queue (`answersConcurrently`).
    public static func answersConcurrently(_ request: CoreAPIV1.HostRequest) -> Bool {
        entries.withLock { entries in entries.first { $0.family.owns(request) }?.family.answersConcurrently ?? false }
    }
    #endif

    /// When the process's writer core opened (`writerCoreOpened`): a family's `waitsForInstall` applies only in the
    /// minute after it, while the composition is still installing the answerers.
    private static let writerOpenedAt = Mutex<ContinuousClock.Instant?>(nil)

    /// The process's writer core opened (`PlainpostCoreRuntime.start`).
    public static func writerCoreOpened() {
        writerOpenedAt.withLock { $0 = .now }
    }

    static var inWriterStartup: Bool {
        guard let opened = writerOpenedAt.withLock({ $0 }) else { return false }
        return ContinuousClock.now < opened + .seconds(60)
    }

    /// The answer of the family that owns `request`'s kind.
    public static func answer(_ request: CoreAPIV1.HostRequest) async throws -> CoreAPIV1.HostResult {
        var entry = entries.withLock { entries in entries.first { $0.family.owns(request) } }
        guard let found = entry else { throw Unavailable(description: "this host answers no such request") }
        if found.answer == nil, let wait = found.family.waitsForInstall, Self.inWriterStartup {
            let deadline = ContinuousClock.now + wait
            while entry?.answer == nil, ContinuousClock.now < deadline {
                try await Task.sleep(for: .milliseconds(25))
                entry = entries.withLock { entries in entries.first { $0.family.owns(request) } }
            }
        }
        guard let answer = entry?.answer else { throw Unavailable(description: found.family.unavailable) }
        return try await answer(request)
    }
}
