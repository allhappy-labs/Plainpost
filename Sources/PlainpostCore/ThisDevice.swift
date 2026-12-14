import Foundation

/// What the app calls the device it runs on, in user-facing words: "This iPhone keeps
/// showing its mail", "Synced from this Mac".
public enum ThisDevice {
    public static var name: String {
        #if os(macOS)
        "Mac"
        #else
        "iPhone"
        #endif
    }
}
