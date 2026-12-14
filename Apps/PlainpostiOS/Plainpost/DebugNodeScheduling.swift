#if DEBUG
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostUI
import SwiftUI

/// UI-test scheduling: an in-memory stand-in for the core's routed scheduling on a fixture Sync Node, enabled by
/// PLAINPOST_DEBUG_SCHEDULING=1. `onSchedule` runs after each schedule is held, as the Node's own work for that kind
/// would (a snooze moves its conversation into the Snoozed folder).
actor DebugNodeSchedulingClient: ScheduledMailClient {
    private var held: [String: (AccountID, ScheduledMailJob)] = [:]
    private let onSchedule: @Sendable (ScheduledMailContent) async -> Void

    init(onSchedule: @escaping @Sendable (ScheduledMailContent) async -> Void = { _ in }) {
        self.onSchedule = onSchedule
    }

    func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws {
        held[jobID] = (accountID, ScheduledMailJob(jobID: jobID, dueAt: dueAt, content: content, state: "scheduled"))
        await onSchedule(content)
    }

    func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws {
        guard let (owner, job) = held[jobID], owner == accountID else { return }
        held[jobID] = (owner, ScheduledMailJob(jobID: jobID, dueAt: dueAt ?? job.dueAt, content: content ?? job.content, state: job.state))
    }

    func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws {
        guard let (owner, job) = held[jobID], owner == accountID else { return }
        held[jobID] = (owner, ScheduledMailJob(jobID: jobID, dueAt: job.dueAt, content: job.content, state: "cancelled"))
    }

    func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        held.values.filter { $0.0 == accountID && $0.1.kind == kind }.map(\.1).sorted { $0.dueAt < $1.dueAt }
    }
}

/// UI-test held drafts: what a Sync Node holds for each scheduled message. This device's own
/// scheduled drafts are served from its held copy; `seedFromAnotherDevice` adds one this
/// device never had, so the test edits a message scheduled elsewhere.
actor DebugNodeHeldDraftReader: NodeHeldDraftReading {
    private var seeded: [DraftID: NodeHeldDraft] = [:]
    private let localDraft: @MainActor @Sendable (DraftID) -> Draft?

    init(localDraft: @escaping @MainActor @Sendable (DraftID) -> Draft?) {
        self.localDraft = localDraft
    }

    /// Holds "Agenda from iPad" for `accountID` and schedules it on `scheduling`.
    func seedFromAnotherDevice(accountID: AccountID, from: EmailAddress, scheduling: DebugNodeSchedulingClient) async throws {
        let draft = Draft(id: DraftID("drf_from_ipad"), accountID: accountID, from: from, to: [EmailAddress("ada@example.test")],
                          cc: [], bcc: [], subject: "Agenda from iPad", bodyPlain: "Written on the iPad.",
                          bodyMarkdown: "Written on the **iPad**.", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        seeded[draft.id] = try NodeHeldDraft.saved(draft, revision: "3")
        try await scheduling.schedule(jobID: "job-from-ipad", content: .send(ScheduledSendPayload(draft: draft)),
                                      dueAt: Date().addingTimeInterval(86_400), accountID: accountID)
    }

    /// This device's copy wins once it has one (an edit saved here is what the Node holds
    /// now); a message from another device is served as seeded until this device opens it.
    func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft {
        if let draft = await localDraft(draftID) {
            return try NodeHeldDraft.saved(draft, revision: seeded[draftID]?.revision ?? "1")
        }
        if let held = seeded[draftID] { return held }
        throw NodeSchedulingError.rejected
    }
}

/// Shows the subjects of this device's ordinary (not scheduled) drafts, as "drafts: Plans", so
/// a UI test can see a message come back to Drafts: the Node fixture lists no Drafts folder.
struct DebugSchedulingDraftsLog: ViewModifier {
    let runtime: PlainpostAppRuntime?
    @State private var summary = "drafts: none"

    func body(content: Content) -> some View {
        content
            .overlay(alignment: .topLeading) {
                if ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_SCHEDULING"] == "1" {
                    Text(summary)
                        .font(PlainpostTokens.Typography.glyph(1))
                        .allowsHitTesting(false)
                        .accessibilityIdentifier("debug.scheduling.drafts")
                }
            }
            .task(id: runtime.map(ObjectIdentifier.init)) {
                // Only the UI test mode polls the store; an ordinary DEBUG launch runs nothing.
                guard ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_SCHEDULING"] == "1" else { return }
                while !Task.isCancelled {
                    summary = Self.summary(runtime)
                    try? await Task.sleep(for: .milliseconds(300))
                }
            }
    }

    @MainActor
    private static func summary(_ runtime: PlainpostAppRuntime?) -> String {
        guard let runtime else { return "drafts: none" }
        let subjects = runtime.store.accounts.flatMap { account in
            (try? runtime.store.drafts(requiredIDPrefix: "drf_", requiredCreatorID: "local-user", accountID: account.id, limit: 50)) ?? []
        }.filter { $0.scheduledSendAt == nil }.map(\.subject)
        return subjects.isEmpty ? "drafts: none" : "drafts: " + subjects.joined(separator: ", ")
    }
}

/// Every Node-backed account offers Send Later and reminders.
@MainActor
final class DebugSyncNodeFeatureGate: SyncNodeFeatureGating {
    func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability { .available }
}

/// Installs the in-memory scheduler on a session when PLAINPOST_DEBUG_SCHEDULING=1.
@MainActor
enum DebugNodeScheduling {
    /// The device's Node mail bridge, handed over by the launch model that builds it.
    static var deviceNodeMail: (any DeviceNodeMailBridging)?
    /// The fixture Sync Node the bridge mirrors, handed over where the app builds it.
    static var nodeSender: DebugTwoAccountNodeSender?

    /// The session already given the debug scheduler: building it twice would reset the
    /// in-memory Node, so a second call (a view body running again) does nothing.
    private static weak var installedSession: MailSession?

    static func install(on session: MailSession, runtime: PlainpostAppRuntime) -> MailSession {
        guard ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_SCHEDULING"] == "1", let bridge = deviceNodeMail,
              installedSession !== session else {
            return session
        }
        installedSession = session
        let localDrafts = runtime.heldLocalDraftActions()
        let sender = nodeSender
        let scheduling = DebugNodeSchedulingClient { content in
            // As the Node's snooze does: the conversation moves into its folder, and the
            // phone's mirror hears of it.
            guard let snooze = content.snooze else { return }
            try? await sender?.placeForTest(messageID: snooze.messageID, path: "Plainpost/Snoozed")
            await bridge.wake()
        }
        let heldDrafts = DebugNodeHeldDraftReader(localDraft: { localDrafts.localDraft($0) })
        let gate = DebugSyncNodeFeatureGate()
        // A reminder that came back on the first mirrored conversation, for its chip.
        if ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_REMINDER_RETURN"] == "1" {
            Task { @MainActor [weak runtime] in
                for _ in 0..<150 {
                    if let store = runtime?.store, let account = store.accounts.first,
                       let message = ((try? store.messagesWithoutBodies(accountID: account.id)) ?? [])
                           .first(where: { $0.rfcMessageID != nil }),
                       let rfc = message.rfcMessageID {
                        try? store.applyReminderReturn(ReminderReturn(
                            jobID: "debug-return", mailboxID: "", threadID: "", rfcMessageIDs: [rfc],
                            subject: message.subject, sender: message.from.rawValue, returnedAt: Date()
                        ), accountID: account.id)
                        MailStoreChangeSignal.post(scope: .mailbox)
                        return
                    }
                    try? await Task.sleep(for: .milliseconds(100))
                }
            }
        }
        // The Node's accounts reach the store a moment after launch; seed once one is there.
        Task { @MainActor [weak runtime] in
            for _ in 0..<150 {
                if let account = runtime?.store.accounts.first {
                    try? await heldDrafts.seedFromAnotherDevice(accountID: account.id, from: account.email, scheduling: scheduling)
                    return
                }
                try? await Task.sleep(for: .milliseconds(100))
            }
        }
        let scheduledMail = ScheduledMailModel(
            service: ScheduledSendService(scheduling: scheduling, uploader: DeviceNodeDraftUploader(bridge: bridge), heldDrafts: heldDrafts),
            gate: gate,
            accounts: { [weak runtime] in runtime?.store.accounts.map(\.id) ?? [] },
            localDrafts: localDrafts,
            sentMessageID: { _, _ in nil }
        )
        // Remind Me's typed times through the core, as the runtime's own models read them.
        scheduledMail.reminderDateParser = runtime.reminderDateParser
        session.installScheduledMail(scheduledMail, gate: gate)
        let snoozedMail = SnoozedMailModel(
            scheduling: scheduling,
            gate: gate,
            accounts: { [weak runtime] in runtime?.store.accounts.map(\.id) ?? [] },
            target: { [weak runtime, weak session] messageID, accountID in
                // The same Node ID the production session names, and the same refusal when unlinked.
                guard let store = runtime?.store, let message = (try? store.messageSummary(id: messageID)) ?? nil,
                      let nodeID = session?.nodeMessageID(messageID) else { return nil }
                return SnoozeTarget(messageID: nodeID, accountID: accountID, subject: message.subject,
                                    sender: message.fromDisplayName ?? message.from.rawValue)
            }
        )
        snoozedMail.reminderDateParser = runtime.reminderDateParser
        session.installSnoozedMail(snoozedMail, gate: gate)
        return session
    }
}
#endif
