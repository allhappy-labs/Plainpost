import Foundation
import Synchronization

/// What the apps call this device's Node, in one value: the feature is "Plainpost Sync" either
/// way, and the Node itself is "your own server" for your own, or "Plainpost Sync" when it is
/// Plainpost's (it lists `hosted.v1`). Hosted words never say "server" as yours, use "Node" as a
/// product noun or give Tailscale or server instructions; your own server's words stay accurate
/// about what you run.
///
/// It lives here, below the apps, so the words made under the views (the Node mail authority's
/// errors, account moves) use the same phrases. The apps know it as `NodeWording`.
public enum PlainpostNodeWording: Equatable, Sendable {
    case selfHost
    case hosted

    public var isHosted: Bool { self == .hosted }

    /// A title or a name in a label: "Plainpost Sync", either way.
    public var productName: String { "Plainpost Sync" }
    /// Mid-sentence: "your own server" / "Plainpost Sync".
    public var yourName: String { isHosted ? productName : "your own server" }
    /// Starting a sentence: "Your own server" / "Plainpost Sync".
    public var yourNameCapitalized: String { isHosted ? productName : "Your own server" }
    /// Whose: "your own server’s" / "Plainpost Sync’s".
    public var yourNamePossessive: String { "\(yourName)’s" }
    /// Starting a sentence, whose: "Your own server’s" / "Plainpost Sync’s".
    public var yourNamePossessiveCapitalized: String { "\(yourNameCapitalized)’s" }
    /// "your server" / "Plainpost Sync".
    public var theName: String { isHosted ? productName : "your server" }
    /// Starting a sentence: "Your server" / "Plainpost Sync".
    public var theNameCapitalized: String { isHosted ? productName : "Your server" }
    /// "your own server" / "Plainpost Sync".
    public var aName: String { isHosted ? productName : "your own server" }
    /// The Node serves only a newer app (the version handshake's `client_update_required`): the one line both apps
    /// show, in the status line and in errors.
    public var updateAppMessage: String { "Update Plainpost to keep syncing with \(theName)." }

    /// The wording of words made in this process below the apps' views. The app sets it with its
    /// own (`NodeWording.current`); where nothing sets it (the Mac's service, tests) it is
    /// `.selfHost`.
    public static var process: PlainpostNodeWording {
        get { processValue.withLock { $0 } }
        set { processValue.withLock { $0 = newValue } }
    }

    private static let processValue = Mutex(PlainpostNodeWording.selfHost)
}
