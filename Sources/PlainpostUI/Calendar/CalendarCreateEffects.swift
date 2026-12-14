import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport

// The calendar's device-wide files (phase 7 plan, decision 12; P7-u1). The core owns the calendar's state (its window
// cache, its operation journal and intent ledger), so the app keeps only what is its own:
// - `<appData>/Calendar/view-settings.json`: the week's view (zone, declined, which calendars show), one for every
//   account, keyed by (account, calendar);
// - `<appData>/Calendar/create-effects.json`: what a create owes the app once the core confirms it (the last-used
//   calendar and meeting, a typed Zoom link, the link to the email it came from), so it is recorded once even when the
//   create is confirmed after the app quit.

/// One calendar of one account: what visibility keys on (decision 4).
struct CalendarKey: Codable, Hashable, Sendable {
    let accountID: String
    let calendarID: String
}

/// The week's view, for every account at once.
struct CalendarViewSettings: Codable, Equatable, Sendable {
    var timezoneID: String
    var showDeclined: Bool
    var visible: Set<CalendarKey>
    /// The calendars seen so far: one discovered later shows by itself; one the user hid stays hidden.
    var known: Set<CalendarKey>
}

/// The device's calendar directory, `<appData>/Calendar/`.
struct CalendarDeviceFiles: Sendable {
    let root: URL

    init(appDataRoot: URL) {
        root = appDataRoot.appendingPathComponent("Calendar", isDirectory: true)
    }

    private var directory: CalendarSnapshotCache { CalendarSnapshotCache(directory: root) }

    func loadViewSettings() -> CalendarViewSettings? { (try? directory.read("view-settings.json")) ?? nil }
    func saveViewSettings(_ settings: CalendarViewSettings) throws { try directory.write(settings, name: "view-settings.json") }
    func loadEffects() -> [String: CalendarCreateEffect] { ((try? directory.read("create-effects.json")) ?? nil) ?? [:] }
    func loadAppliedEffects() -> Set<String> { ((try? directory.read("create-effects-applied.json")) ?? nil) ?? [] }
    func saveAppliedEffects(_ ids: Set<String>) throws { try directory.write(ids, name: "create-effects-applied.json") }
    func saveEffects(_ effects: [String: CalendarCreateEffect]) throws { try directory.write(effects, name: "create-effects.json") }
}

/// What one create owes the app on confirmation (`rememberConfirmed` before the switch).
struct CalendarCreateEffect: Codable, Equatable, Sendable {
    let operationID: String
    /// The account the create went through.
    let accountID: String
    let draft: CalendarEventDraft
    /// A personal meeting link typed in the form, remembered with the event.
    var typedZoomLink: String?
    let addedAt: Date
}

/// The ledger of `CalendarCreateEffect`s: added before the create is sent, applied once when the core confirms it, dropped
/// when it is refused or never arrived. One per file in the process, so every form and the launch sweep share it.
@MainActor
final class CalendarCreateEffects {
    private static var ledgers: [String: CalendarCreateEffects] = [:]
    private let files: CalendarDeviceFiles?
    private var applied: Set<String>
    private(set) var pending: [String: CalendarCreateEffect]
    /// An entry nobody has been able to settle for this long is given up (the core forgets operations after 30 days).
    static let kept: TimeInterval = 30 * 86_400

    static func shared(_ files: CalendarDeviceFiles) -> CalendarCreateEffects {
        let key = files.root.standardizedFileURL.path
        if let existing = ledgers[key] { return existing }
        let ledger = CalendarCreateEffects(files: files)
        ledgers[key] = ledger
        return ledger
    }

    /// A ledger with no file (previews, tests that don't look at it).
    init(files: CalendarDeviceFiles? = nil) {
        self.files = files
        pending = files?.loadEffects() ?? [:]
        applied = files?.loadAppliedEffects() ?? []
    }

    @discardableResult
    func add(_ effect: CalendarCreateEffect) -> Bool {
        guard !applied.contains(effect.operationID), pending[effect.operationID] == nil else { return true }
        var next = pending
        next[effect.operationID] = effect
        do { try files?.saveEffects(next) } catch { return false }
        pending = next
        return true
    }

    func drop(_ operationID: String) {
        guard pending.removeValue(forKey: operationID) != nil else { return }
        save()
    }

    /// The core confirmed the create: its effects are recorded, once. False when there was nothing (left) to record.
    @discardableResult
    func confirmed(_ operationID: String, eventID: String, stores: CalendarRecordStores, now: Date) -> Bool {
        guard let effect = pending[operationID] else { return false }
        if !applied.contains(operationID) {
            // Writes are idempotent and verified before the durable acknowledgement. A quit or a failed write
            // keeps the entry retryable; an imported JSON intent cannot resurrect an acknowledged effect.
            guard Self.apply(effect, eventID: eventID, stores: stores, now: effect.addedAt) else { return false }
            var next = applied
            next.insert(operationID)
            do { try files?.saveAppliedEffects(next) } catch { return false }
            applied = next
        }
        drop(operationID)
        return true
    }

    /// Reads every pending entry's receipt (launch, and each `calendarChanged{receipts}`): confirmed → recorded and
    /// dropped; refused → dropped; abandoned → dropped after recording a confirmed
    /// calendar write; unknown or still on its way → kept (an old one is given up).
    func sweep(_ calendar: any CalendarServing, stores: CalendarRecordStores, now: Date) async {
        let ids = pending.keys.sorted()
        // Each entry's receipt is read from the account it went through first (a Direct account's own calendar, or
        // the Node's), not from the merged calendar's first account (P7-u2).
        if let merged = calendar as? any AccountCalendar {
            for (account, entries) in Dictionary(grouping: pending.values, by: \.accountID) where !account.isEmpty {
                await merged.rememberOperations(entries.map(\.operationID), accountID: account)
            }
        }
        for start in stride(from: 0, to: ids.count, by: 200) {
            let batch = Array(ids[start..<min(ids.count, start + 200)])
            let receipts: [NodeCalendarReceipt]
            var abandoned: [String] = []
            do {
                let snapshot = try await calendar.receiptSnapshot(operationIDs: batch)
                receipts = snapshot.receipts
                abandoned = snapshot.abandoned
            } catch let error as NodeCalendarError where error == .unknownOperation || error == .deliveryUncertain {
                // Some of the batch are unknown or given up: ask one by one, so the others still settle.
                var known: [NodeCalendarReceipt] = []
                for id in batch {
                    do {
                        let snapshot = try await calendar.receiptSnapshot(operationIDs: [id])
                        known += snapshot.receipts
                        abandoned += snapshot.abandoned
                    } catch NodeCalendarError.deliveryUncertain {
                        drop(id)
                    } catch {}
                }
                receipts = known
            } catch {
                return
            }
            for receipt in receipts {
                switch receipt.calendar {
                case .confirmed: confirmed(receipt.operationID, eventID: receipt.eventID, stores: stores, now: now)
                case .failed: drop(receipt.operationID)
                default: break
                }
            }
            // Confirmation owns its effects even when delivery was abandoned. A failed
            // effect write stays retryable; only unconfirmed give-ups are discarded.
            for id in abandoned where !receipts.contains(where: { $0.operationID == id && $0.calendar == .confirmed }) {
                drop(id)
            }
        }
        let expired = pending.values.filter { now.timeIntervalSince($0.addedAt) > Self.kept }.map(\.operationID)
        if !expired.isEmpty {
            for id in expired { pending[id] = nil }
            save()
        }
    }

    /// The last-used calendar and meeting, a typed Zoom link, and the email link, on the synced records.
    @discardableResult
    static func apply(_ effect: CalendarCreateEffect, eventID: String, stores: CalendarRecordStores, now: Date) -> Bool {
        var saving = stores.preferences.load()
        if saving.updatedAt <= now {
            let previous = saving
            // By (account, calendar): two accounts can name a calendar alike (P7-g2).
            saving.lastCalendarID = CalendarChoiceKey(accountID: effect.accountID, calendarID: effect.draft.calendarID).stored
            saving.lastMeeting = effect.draft.meeting
            if let typed = effect.typedZoomLink { saving.zoomLink = typed }
            saving.updatedAt = now
            if saving != previous { stores.preferences.save(saving) }
            // Verify the choices, not the timestamp: synced records use whole seconds, and the
            // SQLite store keeps the earlier date when these choices did not change. Neither
            // should prevent the confirmed event's email link from being recorded.
            var persisted = stores.preferences.load()
            persisted.updatedAt = saving.updatedAt
            guard persisted == saving else { return false }
        }
        if let source = effect.draft.sourceEmail, !eventID.isEmpty, stores.links.link(eventID: eventID) == nil {
            stores.links.save(CalendarEventLink(
                eventID: eventID, messageID: source.messageID, accountID: source.accountID, subject: source.subject, createdAt: now
            ))
            guard stores.links.link(eventID: eventID) != nil else { return false }
        }
        return true
    }

    private func save() { try? files?.saveEffects(pending) }
}
