import Combine
import Foundation

/// A page the Settings window should show when it opens or comes forward. Asking here rather
/// than through an app command means one window moves, not every mailbox window.
@MainActor
public final class SettingsSectionRequests: ObservableObject {
    public static let shared = SettingsSectionRequests()

    @Published public private(set) var pending: PlainpostSettingsDestination?

    public init() {}

    public func request(_ section: PlainpostSettingsSection) {
        pending = .section(section)
    }

    /// An account's page, or any other destination.
    public func request(destination: PlainpostSettingsDestination) {
        pending = destination
    }

    /// The page asked for, once.
    public func take() -> PlainpostSettingsDestination? {
        // Clearing only what's there: the Settings window listens and takes on every change.
        guard let destination = pending else { return nil }
        pending = nil
        return destination
    }
}
