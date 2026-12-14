#if os(macOS)
import AppKit
import Combine
import SwiftUI

/// Hands a SwiftUI view its `NSWindow` once it's in one (and again if it moves).
struct WindowAccessor: NSViewRepresentable {
    let onWindow: (NSWindow?) -> Void

    func makeNSView(context: Context) -> NSView {
        let view = AccessorView()
        view.onWindow = onWindow
        return view
    }

    func updateNSView(_ view: NSView, context: Context) {
        (view as? AccessorView)?.onWindow = onWindow
        if let window = view.window { onWindow(window) }
    }

    private final class AccessorView: NSView {
        var onWindow: (NSWindow?) -> Void = { _ in }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            onWindow(window)
        }
    }
}

/// A window held weakly, for state that outlives a view update.
final class WeakWindowRef {
    weak var window: NSWindow?
}

/// What closing a compose window does.
enum ComposeWindowCloseDecision: Equatable {
    /// Nothing unsaved: the window closes.
    case close
    /// Save first, then close; ask if the save fails.
    case saveFirst
    /// The draft can't be saved: ask (Try Again / Discard / Keep Editing).
    case ask

    static func decide(hasEditsToSave: Bool, canSave: Bool) -> Self {
        guard hasEditsToSave else { return .close }
        return canSave ? .saveFirst : .ask
    }
}

extension ComposerViewModel {
    /// Closing this composer's window now: close, save first, or ask.
    var windowCloseDecision: ComposeWindowCloseDecision {
        ComposeWindowCloseDecision.decide(
            hasEditsToSave: autosavesDrafts && hasUnsavedChanges && hasEditsSinceOpen && hasDraftContent && !isSendScheduled,
            canSave: canPersistDrafts
        )
    }
}

/// Stands in as a window's delegate to answer `windowShouldClose`, forwarding everything else
/// (and a close it allows) to the delegate SwiftUI installed.
final class ComposeWindowDelegateProxy: NSObject, NSWindowDelegate {
    /// SwiftUI's delegate, which SwiftUI keeps alive; held weakly, as a window holds its
    /// delegate, so the proxy never keeps it (or what it holds) alive. Once it's gone the
    /// proxy answers only `windowShouldClose`.
    weak var original: NSWindowDelegate?
    var shouldClose: (NSWindow) -> Bool = { _ in true }

    init(original: NSWindowDelegate?) {
        self.original = original
    }

    override func responds(to selector: Selector!) -> Bool {
        super.responds(to: selector) || (original?.responds(to: selector) ?? false)
    }

    override func forwardingTarget(for selector: Selector!) -> Any? {
        original?.responds(to: selector) == true ? original : super.forwardingTarget(for: selector)
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        guard shouldClose(sender) else { return false }
        return original?.windowShouldClose?(sender) ?? true
    }
}

/// A compose window's close button: closes when nothing is unsaved, saves first when it can
/// (closing once saved), and otherwise, or when the save fails, asks the composer's Try Again /
/// Discard / Keep Editing question instead of losing the text.
@MainActor
final class ComposeWindowCloseGuard: ObservableObject {
    /// Bumped when the window should ask; the surface shows its question.
    @Published private(set) var askRequests = 0
    private(set) var proxy: ComposeWindowDelegateProxy?
    private weak var window: NSWindow?
    /// Set by the composer's own close (after a save, or Discard), which then goes through.
    var allowsClose = false
    private var isSaving = false

    func install(on window: NSWindow?, composer: ComposerViewModel) {
        guard let window else { return }
        if self.window === window, window.delegate === proxy { return }
        self.window = window
        let proxy = ComposeWindowDelegateProxy(original: window.delegate)
        proxy.shouldClose = { [weak self, weak composer] window in
            guard let self, let composer else { return true }
            return MainActor.assumeIsolated { self.shouldClose(window, composer: composer) }
        }
        self.proxy = proxy
        window.delegate = proxy
    }

    func shouldClose(_ window: NSWindow, composer: ComposerViewModel) -> Bool {
        if allowsClose { return true }
        switch composer.windowCloseDecision {
        case .close:
            return true
        case .ask:
            askRequests += 1
            return false
        case .saveFirst:
            guard !isSaving else { return false }
            isSaving = true
            Task { [weak self, weak window] in
                let saved = await composer.saveBeforeClosing()
                guard let self else { return }
                isSaving = false
                if saved {
                    allowsClose = true
                    window?.performClose(nil)
                } else {
                    askRequests += 1
                }
            }
            return false
        }
    }
}
#endif
