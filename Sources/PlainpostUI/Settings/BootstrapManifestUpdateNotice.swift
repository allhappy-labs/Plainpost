import Combine
import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import SwiftUI

/// "Update Plainpost" for linking devices (#87, design §6): the account bootstrap manifest the core holds is in its
/// last 30 days or has expired (`needsUpdate`), so Central link documents will soon stop, or already can't, verify.
/// One presenter for both apps; the core decides when (`BootstrapManifestStatus`), this only words it.
/// `lastFailure` is for logs and diagnostics, never shown.
public enum BootstrapManifestUpdatePresenter {
    /// The notice for `status`, or nil when there is nothing to say (no core, or no update needed).
    public static func message(
        for status: CoreAPIV1.BootstrapManifestStatusResult?,
        locale: Locale = .current,
        timeZone: TimeZone = .current
    ) -> String? {
        guard let status, status.needsUpdate else { return nil }
        guard status.valid else { return "Update Plainpost to link devices with Plainpost." }
        let expiresAt = Date(timeIntervalSince1970: TimeInterval(status.expiresAt))
        var style = Date.FormatStyle(date: .long, time: .omitted, locale: locale)
        style.timeZone = timeZone
        return "Update Plainpost before \(expiresAt.formatted(style)) to keep linking devices with Plainpost."
    }
}

/// The notice's state for the views that show it: the core's status read on each `refresh()` (a bounded call, one
/// keyed row). The read is injectable for tests.
@MainActor
final class BootstrapManifestUpdateModel: ObservableObject {
    static let shared = BootstrapManifestUpdateModel()

    @Published private(set) var message: String?
    private let read: @Sendable () -> CoreAPIV1.BootstrapManifestStatusResult?

    init(read: @escaping @Sendable () -> CoreAPIV1.BootstrapManifestStatusResult? = { BootstrapManifestStatusRuntime.read() }) {
        self.read = read
    }

    func refresh() {
        let next = BootstrapManifestUpdatePresenter.message(for: read())
        if next != message { message = next }
    }
}

/// The notice as a warning row, where linking devices shows: Plainpost Sync's settings status, a Node account's
/// Notifications and the Turn On flow's first screen, on both apps. Renders nothing when no update is needed; the
/// screen showing it refreshes it (`refreshesBootstrapManifestUpdate()` on a view that is always there).
struct BootstrapManifestUpdateNotice: View {
    @ObservedObject var model: BootstrapManifestUpdateModel = .shared

    var body: some View {
        if let message = model.message {
            FormStatus(.attention, message)
                .accessibilityIdentifier("account.bootstrap-manifest.update")
        }
    }
}

extension View {
    /// Reads the core's manifest status when this view appears, for the `BootstrapManifestUpdateNotice` it shows.
    func refreshesBootstrapManifestUpdate(_ model: BootstrapManifestUpdateModel = .shared) -> some View {
        task { model.refresh() }
    }
}
