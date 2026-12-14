import Foundation
import PlainpostProtocolTypes

/// What each platform's device can do on its own, one row per platform (core-account-registry design §3.1, Q4 b).
/// Both apps open their cores with `current.deviceJobs` (`Config.deviceJobs`), and the shared copy names the device
/// from the same row, so where a job runs and what the copy says never disagree.
///
/// The Mac's service is a LaunchAgent that outlives the app (it starts at login and restarts after a crash), so its
/// writer core runs a Direct account's Send Later and follow-ups. iOS can't keep the writer alive at a due time, so
/// the iPhone declares none and those stay with Plainpost Sync.
public struct PlainpostDevicePlatform: Equatable, Sendable {
    /// The device jobs this platform's core keeps alive (`Config.deviceJobs`).
    public let deviceJobs: [CoreAPIV1.DeviceJobKind]
    /// The device, as copy says it mid-sentence: "this Mac".
    public let thisDevice: String

    public static let mac = PlainpostDevicePlatform(deviceJobs: [.sendLater, .followUp], thisDevice: "this Mac")
    public static let iPhone = PlainpostDevicePlatform(deviceJobs: [], thisDevice: "this iPhone")

    /// The platform this build runs on.
    public static var current: PlainpostDevicePlatform {
        #if os(iOS)
        .iPhone
        #else
        .mac
        #endif
    }

    /// Whether this device runs the job kind itself (a Direct account's, without Plainpost Sync).
    public func runs(_ kind: CoreAPIV1.DeviceJobKind) -> Bool { deviceJobs.contains(kind) }
}
