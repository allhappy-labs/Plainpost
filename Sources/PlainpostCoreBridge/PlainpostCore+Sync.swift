import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import Synchronization

/// The device sync engine's requests (phase 4 plan, P4-c), as the apps call them from P4-f1 on:
/// `SyncNow`, `HistoricalSync` and `RunFor` are submits (they wait on the network). The sync reads the
/// core's own mail rules (CR-9: no push). A pass's failure throws `CoreError.failed` (`provider_failure`, `closed` for a
/// checkpoint or close, the account errors).
extension PlainpostCore {
    /// One pass for `accountID` (nil: every registered account). `background` is the periodic
    /// monitor's or a BGTask's pass, which raises `NewMail`; otherwise the user's refresh.
    public func syncNow(accountID: AccountID?, background: Bool) async throws {
        let result = try await submit(.syncNow(.init(accountID: accountID?.rawValue, background: background ? true : nil)))
        guard case .accepted = result else { throw Self.unexpected(result) }
    }

    /// The account's whole history (`mailbox`: one mailbox; nil: every synced one).
    public func historicalSync(accountID: AccountID, mailbox: String? = nil) async throws {
        let result = try await submit(.historicalSync(.init(accountID: accountID.rawValue, mailbox: mailbox)))
        guard case .accepted = result else { throw Self.unexpected(result) }
    }

    /// A background window: every registered account's pass, ended at `deadline` from now.
    public func runFor(deadline: Duration) async throws {
        let milliseconds = Int(deadline.components.seconds) * 1_000 + Int(deadline.components.attoseconds / 1_000_000_000_000_000)
        let clamped = min(max(milliseconds, CoreAPIV1.runForDeadlineMsMinimum), CoreAPIV1.runForDeadlineMsMaximum)
        let result = try await submit(.runFor(.init(deadlineMs: clamped)))
        guard case .accepted = result else { throw Self.unexpected(result) }
    }

    /// `Checkpoint`: stops IDLE, the mail job runner and every sync pass (as `lifecycle(.suspending)`)
    /// and waits up to `wait` (at most 10 s) for them to stop; true when they did. The user's sends
    /// and actions are neither stopped nor waited for. Resume with `lifecycle(.foreground)`.
    public func checkpoint(wait: Duration) async throws -> Bool {
        let milliseconds = Int(wait.components.seconds) * 1_000 + Int(wait.components.attoseconds / 1_000_000_000_000_000)
        let clamped = min(max(milliseconds, CoreAPIV1.checkpointWaitMsMinimum), CoreAPIV1.checkpointWaitMsMaximum)
        let result = try await submit(.checkpoint(.init(waitMs: clamped)))
        guard case .checkpointResult(let answer) = result else { throw Self.unexpected(result) }
        return answer.stopped
    }

    /// What `resetStore()` did: the new store's epoch, and whether an older file's user content waits
    /// beside it (held until `carryOverHeld()`, or aside after a failed carry-over).
    public struct StoreResetOutcome: Equatable, Sendable {
        public let epoch: String
        public let carryOverPending: Bool
    }

    /// `ResetStore` (Reset Mail Storage, writer only): the core stops its sync, holds its store aside
    /// (`core-mail.sqlite.held-<ts>`, never deleted), starts a new, empty one, and sends `StoreReset`;
    /// caches resync. The held file's drafts, outbox, labels and sources come over at `carryOverHeld()`,
    /// once the host's own storage is ready (`MailStorageReset`). Requests running meanwhile may fail `closed`.
    /// Calendar writes still under way past the core's bound answer `calendar_busy` (thrown as
    /// `MailStorageCalendarBusy`; nothing changed); `force` ("Reset anyway") carries them over as uncertain.
    /// A submit (FFI-6): it stops the sync and the job runner and waits for them, and for the calendar's
    /// bounded quiesce (up to 15 s), so it never runs on the caller's thread.
    @discardableResult
    public func resetStore(force: Bool = false) async throws -> StoreResetOutcome {
        // The reset stops the writer core's work: what the host keeps for it ends first (P6-a: the Node
        // lane's custody leases; the lane takes them again once it runs on the new store).
        if configuration.role == .writer { CoreHostRequests.writerCoreStopped() }
        let request = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .resetStore(.init(force: force ? true : nil))))
        let envelope = try await submitRaw(request)
        if let busy = envelope.error?.calendarBusy { throw MailStorageCalendarBusy(steps: busy.steps) }
        let result = try Self.result(of: envelope)
        guard case .resetStoreResult(let answer) = result else { throw Self.unexpected(result) }
        return StoreResetOutcome(epoch: answer.epoch, carryOverPending: answer.carryOverPending)
    }

    /// What `carryOverHeld()` did: how many held files came over, and whether user content still waits.
    public struct HeldCarryOverOutcome: Equatable, Sendable {
        public let carried: Int
        public let carryOverPending: Bool
    }

    /// `CarryOverHeld` (writer only): copies what Reset Mail Storage held aside into the open store (a held row
    /// wins a key conflict) and deletes each held file that came over; one that can't be copied stays held for
    /// the next call. A no-op without a held file. The host calls it before it reads the store. A submit (FFI-6):
    /// it stops the sync and copies the held file under the store's exclusive lock.
    @discardableResult
    public func carryOverHeld() async throws -> HeldCarryOverOutcome {
        let result = try await submit(.carryOverHeld(.init()))
        guard case .carryOverHeldResult(let answer) = result else { throw Self.unexpected(result) }
        return HeldCarryOverOutcome(carried: answer.carried, carryOverPending: answer.carryOverPending)
    }

    /// Whether Reset Mail Storage left a held file beside the store (`core-mail.sqlite.held-<ts>`) for
    /// `carryOverHeld()`: a directory listing, no core call.
    public nonisolated var holdsStoreAside: Bool {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: configuration.dataDirectory.path)) ?? []
        return names.contains { name in
            name.hasPrefix("core-mail.sqlite.held-") && !["-wal", "-shm", "-journal"].contains { name.hasSuffix($0) }
        }
    }

    /// `carryOverHeld()` for a host's synchronous launch, which must bring a held file over before anything reads
    /// the store (the Mac service's composition, the iPhone's storage update before its first runtime): nil, at
    /// once and without a core call, when nothing is held (every launch but one after an interrupted reset);
    /// otherwise it waits for the submit. Never call it from a task the core's event router or host requests need
    /// to make progress; async code awaits `carryOverHeld()`.
    public nonisolated func carryOverHeldAtLaunch() throws -> HeldCarryOverOutcome? {
        guard holdsStoreAside else { return nil }
        let answer = Mutex<Result<HeldCarryOverOutcome, any Error>?>(nil)
        let done = DispatchSemaphore(value: 0)
        Task.detached(priority: .userInitiated) {
            let result: Result<HeldCarryOverOutcome, any Error>
            do { result = .success(try await self.carryOverHeld()) } catch { result = .failure(error) }
            answer.withLock { $0 = result }
            done.signal()
        }
        done.wait()
        return try answer.withLock { $0 }!.get()
    }
}
