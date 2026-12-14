import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport

/// The JSON caches and ledgers at the switch to the core (phase 7 plan, decision 12; P7-u1). Nothing a user chose or
/// started is lost:
/// - every account's `settings.json` is read once into the device-wide `view-settings.json` (zone and declined from
///   the newest file, the visible calendars as the union), then deleted;
/// - every pending create and response is handed to the core (`CalendarFollowOperation`) one by one, and leaves its
///   JSON file only once the core has durably taken it: a crash in between hands it over again, and the core takes a
///   repeat as a no-op;
/// - a create whose last-used choices and email link weren't recorded yet joins the effects ledger first, so they are
///   recorded once it is confirmed (`CalendarCreateEffects`' sweep);
/// - the window snapshots and `connections.json` are caches and go.
/// The per-account directories were keyed by the Node membership's account; their operations go to the calendar's
/// first account (the Node's representative).
@MainActor
enum CalendarSwitchImport {
    struct Outcome: Equatable {
        var followed = 0
        /// Left on disk for the next launch: the core didn't take them.
        var kept = 0
    }

    static func run(appDataRoot: URL, calendar: any AccountCalendar, effects: CalendarCreateEffects) async -> Outcome {
        let device = CalendarDeviceFiles(appDataRoot: appDataRoot)
        let legacy = legacyDirectories(device)
        mergeViewSettings(device, legacy: legacy, accountID: calendar.accountID)
        var outcome = Outcome()
        for directory in legacy {
            dropCaches(directory)
            await importCreates(directory, calendar: calendar, effects: effects, outcome: &outcome)
            await importResponses(directory, calendar: calendar, outcome: &outcome)
        }
        return outcome
    }

    /// Whether anything is left to import (a launch only builds the calendar for it when there is).
    static func hasPendingIntents(appDataRoot: URL) -> Bool {
        legacyDirectories(CalendarDeviceFiles(appDataRoot: appDataRoot)).contains { directory in
            (((try? directory.loadCreateIntents()) ?? nil)?.isEmpty == false) || (((try? directory.loadResponseIntents()) ?? nil)?.isEmpty == false)
        }
    }

    /// The per-account directories (`<appData>/Calendar/<sha256(account)>/`).
    static func legacyDirectories(_ device: CalendarDeviceFiles) -> [CalendarSnapshotCache] {
        let urls = (try? FileManager.default.contentsOfDirectory(at: device.root, includingPropertiesForKeys: [.isDirectoryKey])) ?? []
        return urls.filter { (try? $0.resourceValues(forKeys: [.isDirectoryKey]).isDirectory) == true }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
            .map { CalendarSnapshotCache(directory: $0) }
    }

    /// The device's view settings, from the per-account ones, once.
    static func mergeViewSettings(_ device: CalendarDeviceFiles, legacy: [CalendarSnapshotCache], accountID: String) {
        // Once the device's file holds them, the per-account files go (P7-d).
        defer {
            if device.loadViewSettings() != nil {
                for directory in legacy { try? FileManager.default.removeItem(at: directory.directory.appendingPathComponent("settings.json")) }
            }
        }
        guard device.loadViewSettings() == nil else { return }
        var newest: (settings: CalendarAccountSettings, at: Date)?
        var visible: Set<CalendarKey> = []
        var known: Set<CalendarKey> = []
        for directory in legacy {
            guard let settings = (try? directory.loadSettings()) ?? nil else { continue }
            let at = (try? directory.directory.appendingPathComponent("settings.json").resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate) ?? .distantPast
            if newest == nil || at > newest!.at { newest = (settings, at) }
            visible.formUnion(settings.visibleCalendarIDs.map { CalendarKey(accountID: accountID, calendarID: $0) })
            known.formUnion((settings.knownCalendarIDs ?? settings.visibleCalendarIDs).map { CalendarKey(accountID: accountID, calendarID: $0) })
        }
        guard let newest else { return }
        try? device.saveViewSettings(.init(timezoneID: newest.settings.timezoneID, showDeclined: newest.settings.showDeclined, visible: visible, known: known.union(visible)))
    }

    /// The window snapshots and `connections.json`: the core's cache replaces them.
    static func dropCaches(_ directory: CalendarSnapshotCache) {
        let kept: Set<String> = ["settings.json", "response-intents.json", "create-intents.json", "availability.json"]
        let files = (try? FileManager.default.contentsOfDirectory(at: directory.directory, includingPropertiesForKeys: nil)) ?? []
        for file in files where file.pathExtension == "json" && !kept.contains(file.lastPathComponent) {
            try? FileManager.default.removeItem(at: file)
        }
    }

    private static func importCreates(
        _ directory: CalendarSnapshotCache, calendar: any AccountCalendar, effects: CalendarCreateEffects, outcome: inout Outcome
    ) async {
        guard var intents = (try? directory.loadCreateIntents()) ?? nil, !intents.isEmpty else { return }
        for intent in intents {
            let id = intent.command.operationID
            if !intent.remembered, !intent.isAutomatic {
                // Durable before the core takes it: a create confirmed meanwhile still records its choices.
                guard effects.add(CalendarCreateEffect(operationID: id, accountID: calendar.accountID, draft: intent.draft, typedZoomLink: nil, addedAt: Date())) else {
                    outcome.kept += 1
                    continue
                }
            }
            do {
                _ = try await calendar.followOperation(intent.command, operation: .create)
            } catch {
                outcome.kept += 1
                continue
            }
            outcome.followed += 1
            intents.removeAll { $0.command.operationID == id }
            if intents.isEmpty { try? FileManager.default.removeItem(at: directory.directory.appendingPathComponent("create-intents.json")) }
            else { try? directory.saveCreateIntents(intents) }
        }
    }

    private static func importResponses(_ directory: CalendarSnapshotCache, calendar: any AccountCalendar, outcome: inout Outcome) async {
        guard var intents = (try? directory.loadResponseIntents()) ?? nil, !intents.isEmpty else { return }
        for (invitationID, intent) in intents.sorted(by: { $0.key < $1.key }) {
            // Settled history has nothing left to follow.
            if let receipt = intent.receipt, ThreadInvitationViewModel.isTerminal(receipt) {
                intents[invitationID] = nil
            } else {
                do {
                    _ = try await calendar.followOperation(intent.command, operation: .response)
                } catch {
                    outcome.kept += 1
                    continue
                }
                outcome.followed += 1
                intents[invitationID] = nil
            }
            if intents.isEmpty { try? FileManager.default.removeItem(at: directory.directory.appendingPathComponent("response-intents.json")) }
            else { try? directory.saveResponseIntents(intents) }
        }
    }
}
