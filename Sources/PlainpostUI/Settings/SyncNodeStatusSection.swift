import Foundation
import SwiftUI

/// Readable Sync Node status from the snapshot strings the runtime publishes
/// (`PlainpostAppRuntime.makeNodeSettingsViewModel`): reachability is "reachable" from a
/// status response or "Unavailable" when it fails; the lag is "<seconds>s" or "unknown";
/// storage is "<used>/<limit> bytes"; backup is "verified", "uncertain" or "unknown".
enum SyncNodeStatusText {
    static let delayedAfter: TimeInterval = 15 * 60

    /// Fails closed: only a status that says "reachable" counts as connected.
    static func connection(reachability: String, syncLag: String) -> String {
        guard isReachable(reachability) else { return "Needs attention" }
        if isDelayed(syncLag) { return "Sync delayed" }
        return "Connected"
    }

    static func isReachable(_ reachability: String) -> Bool {
        reachability.lowercased() == "reachable"
    }

    static func isDelayed(_ syncLag: String) -> Bool {
        guard let lag = lagSeconds(syncLag) else { return false }
        return lag >= delayedAfter
    }

    /// "1.5 GB of 10 GB". The sizes are spelled in the copy's language (English), so a region
    /// with a decimal comma doesn't put "1,5 GB" inside an English sentence.
    static func storage(_ value: String, locale: Locale = copyLocale) -> String {
        let parts = value.replacingOccurrences(of: " bytes", with: "").split(separator: "/")
        guard parts.count == 2, let used = Int64(parts[0]), let limit = Int64(parts[1]), limit > 0 else { return "Unknown" }
        let style = ByteCountFormatStyle(style: .file, locale: locale)
        return "\(used.formatted(style)) of \(limit.formatted(style))"
    }

    /// The language the page's words are in.
    static let copyLocale = Locale(identifier: "en_US")

    static func backup(_ value: String) -> String {
        switch value.lowercased() {
        case "verified": "Verified"
        case "uncertain": "Not verified"
        default: "Unknown"
        }
    }

    /// "2 hours ago", in the user's locale; nil when the timestamp doesn't parse.
    static func relative(_ iso8601: String?, now: Date = Date()) -> String? {
        guard let iso8601 else { return nil }
        let fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        guard let date = fractional.date(from: iso8601) ?? ISO8601DateFormatter().date(from: iso8601) else { return nil }
        return RelativeDateTimeFormatter().localizedString(for: date, relativeTo: now)
    }

    /// Names the operation that didn't finish.
    static func operationProblem(_ operation: SyncNodeOperationKind?) -> String {
        switch operation {
        case .backup: "Backup didn’t finish. Try again."
        case nil: "The last server action didn’t finish. Try again."
        }
    }

    private static func lagSeconds(_ lag: String) -> TimeInterval? {
        guard let unit = lag.last, let amount = Double(lag.dropLast()) else { return nil }
        switch unit {
        case "s": return amount
        case "m": return amount * 60
        case "h": return amount * 3600
        default: return nil
        }
    }
}

/// Your server: its address, storage, the last backup with Back Up Now, an update that is ready
/// to install, and an operation that didn't finish. Connection status is the page overview's
/// alone.
public struct SyncNodeStatusSection: View {
    @ObservedObject private var model: SyncNodeSettingsViewModel
    /// The page's role check: Back Up Now is admin only.
    private let allowsAdminActions: Bool
    private let address: String?

    public init(model: SyncNodeSettingsViewModel, allowsAdminActions: Bool = true, address: String? = nil) {
        self.model = model
        self.allowsAdminActions = allowsAdminActions
        self.address = address
    }

    private var lastBackup: String {
        SyncNodeStatusText.relative(model.lastVerifiedBackupAt) ?? SyncNodeStatusText.backup(model.snapshot.backup)
    }

    public var body: some View {
        FormSection("Your server", footer: model.canOperate ? model.backupAdminOnlyReason(allowedByRole: allowsAdminActions) : nil) {
            if let address {
                FormValueRow("Address", value: address)
                    .accessibilityIdentifier("sync-node.node-account.address")
            }
            FormValueRow("Storage", value: SyncNodeStatusText.storage(model.snapshot.storage))
            if model.canOperate {
                // Backup is admin only; a member is told why in the footer.
                FormActionRow {
                    HStack(spacing: FormMetrics.rowSpacing) {
                        FormRowLabel("Last backup")
                        Spacer(minLength: 0)
                        Text(lastBackup).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                    .accessibilityElement(children: .combine)
                } secondary: {
                    EmptyView()
                } primary: {
                    FormButton("Back Up Now", identifier: "sync-node.settings.backup") { Task { await model.runBackup() } }
                        .disabled(model.operationPhase == .inFlight || Self.isKnownUnreachable(model)
                                  || !model.canBackUp(allowedByRole: allowsAdminActions))
                }
            }
            if model.upgradeReady {
                FormRow("Update available", subtitle: "Install it on your server.")
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("sync-node.settings.upgrade-ready")
            }
            if model.operationPhase == .failed || model.operationPhase == .uncertain || model.operatorActionRequired {
                FormStatus(.attention, SyncNodeStatusText.operationProblem(model.lastOperation))
                    .accessibilityIdentifier("sync-node.settings.operation-problem")
            }
        }
        .task { await model.refresh() }
    }

    /// A Node whose status was read and isn't reachable can't back up either. Before the
    /// first status read the button stays available.
    @MainActor
    static func isKnownUnreachable(_ model: SyncNodeSettingsViewModel) -> Bool {
        model.hasStatus && !SyncNodeStatusText.isReachable(model.snapshot.reachability)
    }
}
