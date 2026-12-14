import Foundation

/// Whether the Turn on entry points of Plainpost Sync are offered in this build.
/// The gate hides only Turn on: Settings › Plainpost Sync stays reachable on a Node that lists hosted
/// support, so erase and export keep working.
public enum PlainpostSyncAvailability {
    public static let infoKey = "PlainpostHostedSyncBeta"
    public static let environmentKey = "PLAINPOST_HOSTED_SYNC_BETA"

    /// Bool true or the string "YES"; in DEBUG also PLAINPOST_HOSTED_SYNC_BETA=1.
    public static func isTurnOnOffered(
        info: [String: Any]? = Bundle.main.infoDictionary,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> Bool {
        if let flag = info?[infoKey] {
            if let bool = flag as? Bool, bool { return true }
            if let text = flag as? String, text.uppercased() == "YES" { return true }
        }
        #if DEBUG
        if environment[environmentKey] == "1" { return true }
        #endif
        return false
    }
}
