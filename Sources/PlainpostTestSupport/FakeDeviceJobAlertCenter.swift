import Foundation
import PlainpostCore

/// A notification center for `DeviceJobAlertPresenter` in tests: what was added, removed and is still pending, and
/// the permission it answers (asked once, then granted or not as `grantsWhenAsked` says).
public final class FakeDeviceJobAlertCenter: DeviceJobAlertPosting, @unchecked Sendable {
    private let lock = NSLock()
    private var _authorization: DeviceJobAlertAuthorization
    private var _grantsWhenAsked: Bool
    private var _requests = 0
    private var _pending: [String: DeviceJobAlert] = [:]
    private var _added: [DeviceJobAlert] = []
    private var _removed: [[String]] = []

    public init(authorization: DeviceJobAlertAuthorization = .authorized, grantsWhenAsked: Bool = true) {
        _authorization = authorization
        _grantsWhenAsked = grantsWhenAsked
    }

    public var pending: [String: DeviceJobAlert] { lock.withLock { _pending } }
    public var added: [DeviceJobAlert] { lock.withLock { _added } }
    public var removed: [[String]] { lock.withLock { _removed } }
    /// How many times permission was asked for.
    public var authorizationRequests: Int { lock.withLock { _requests } }

    public func authorization() async -> DeviceJobAlertAuthorization { lock.withLock { _authorization } }

    public func requestAuthorization() async -> Bool {
        lock.withLock {
            _requests += 1
            _authorization = _grantsWhenAsked ? .authorized : .denied
            return _grantsWhenAsked
        }
    }

    public func add(_ alert: DeviceJobAlert) async throws {
        lock.withLock {
            _added.append(alert)
            // An alert for now is delivered at once, not pending.
            _pending[alert.id] = alert.date == nil ? nil : alert
        }
    }

    public func remove(ids: [String]) async {
        lock.withLock {
            _removed.append(ids)
            for id in ids { _pending[id] = nil }
        }
    }

    public func pendingIDs() async -> [String] { lock.withLock { Array(_pending.keys) } }

    /// A pending alert something else posted (or one left from before a launch).
    public func addPending(_ id: String, tap: DeviceJobAlertTap = .followUp(accountID: AccountID("acc"), draftID: DraftID("drf"))) {
        lock.withLock {
            _pending[id] = DeviceJobAlert(id: id, title: "", body: "", categoryIdentifier: "x", date: Date(), tap: tap, playsSound: false)
        }
    }
}
