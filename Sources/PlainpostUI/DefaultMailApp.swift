import Foundation
#if os(macOS)
import AppKit
#endif

/// Whether Plainpost opens `mailto:` links, and making it so. A system change: tests and the
/// seeded Debug app use a stand-in (`DefaultMailApp.current`), never the real handler.
@MainActor
public protocol DefaultMailAppSetting: AnyObject {
    var isDefault: Bool { get }
    func makeDefault() async throws
}

@MainActor
public enum DefaultMailApp {
    /// The Mac's Launch Services setting; the seeded Debug app swaps in `InMemoryDefaultMailApp`.
    public static var current: any DefaultMailAppSetting = {
        #if os(macOS)
        WorkspaceDefaultMailApp()
        #else
        InMemoryDefaultMailApp()
        #endif
    }()
}

/// A setting that changes nothing outside the process (the seeded Debug app, iOS).
@MainActor
public final class InMemoryDefaultMailApp: DefaultMailAppSetting {
    public private(set) var isDefault = false
    public init() {}
    public func makeDefault() async throws { isDefault = true }
}

#if os(macOS)
/// Launch Services: Plainpost is the default when `mailto:` opens this app's bundle.
@MainActor
final class WorkspaceDefaultMailApp: DefaultMailAppSetting {
    private let appURL: URL
    private let handler: @MainActor () -> URL?
    private let setHandler: @MainActor (URL, String) async throws -> Void

    init(
        appURL: URL = Bundle.main.bundleURL,
        handler: @escaping @MainActor () -> URL? = {
            URL(string: "mailto:").flatMap { NSWorkspace.shared.urlForApplication(toOpen: $0) }
        },
        setHandler: @escaping @MainActor (URL, String) async throws -> Void = { app, scheme in
            try await NSWorkspace.shared.setDefaultApplication(at: app, toOpenURLsWithScheme: scheme)
        }
    ) {
        self.appURL = appURL
        self.handler = handler
        self.setHandler = setHandler
    }

    var isDefault: Bool {
        guard let current = handler() else { return false }
        return current.standardizedFileURL.resolvingSymlinksInPath().path
            == appURL.standardizedFileURL.resolvingSymlinksInPath().path
    }

    func makeDefault() async throws {
        try await setHandler(appURL, "mailto")
    }
}
#endif
