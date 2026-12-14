import Combine
import Foundation
import PlainpostCore
import SwiftUI

/// `mailto:` links opened with Plainpost as the default mail app, waiting for a mail window.
/// One per app: the first mail window to take a link opens its draft; a link that arrives
/// while the vault is locked or onboarding shows waits until the mail does.
@MainActor
public final class MailtoRequests: ObservableObject {
    @Published public private(set) var pending: [MailtoLink] = []

    public init() {}

    /// A link was opened: a URL that isn't a valid mailto link is ignored. Returns whether it was one.
    @discardableResult
    public func open(_ url: URL) -> Bool {
        guard let link = MailtoLink(url: url) else { return false }
        pending.append(link)
        return true
    }

    /// The waiting links, each handed out once.
    func takeAll() -> [MailtoLink] {
        defer { pending = [] }
        return pending
    }

    /// A link a mail window took: it opens there while that window is still the live one, and
    /// otherwise (a new runtime retired it) waits again, first in line, for the next window.
    func deliver(_ link: MailtoLink, toLiveShell isLive: Bool, open: (MailtoLink) -> Void) {
        if isLive { open(link) } else { pending.insert(link, at: 0) }
    }
}

private struct MailtoRequestsKey: EnvironmentKey {
    static let defaultValue: MailtoRequests? = nil
}

public extension EnvironmentValues {
    var mailtoRequests: MailtoRequests? {
        get { self[MailtoRequestsKey.self] }
        set { self[MailtoRequestsKey.self] = newValue }
    }
}

/// Opens each waiting mailto link as a new draft, in the mail window that sees it first.
struct MailtoRequestHandler: ViewModifier {
    let requests: MailtoRequests?
    /// False while the links must wait (the iPhone's onboarding cover is up).
    var canOpen = true
    let open: @MainActor (MailtoLink) -> Void

    func body(content: Content) -> some View {
        if let requests {
            content.modifier(Observed(requests: requests, canOpen: canOpen, open: open))
        } else {
            content
        }
    }

    private struct Observed: ViewModifier {
        @ObservedObject var requests: MailtoRequests
        let canOpen: Bool
        let open: @MainActor (MailtoLink) -> Void

        func body(content: Content) -> some View {
            content
                .onAppear(perform: drain)
                .onChange(of: requests.pending) { _, _ in drain() }
                .onChange(of: canOpen) { _, _ in drain() }
        }

        private func drain() {
            guard canOpen, !requests.pending.isEmpty else { return }
            requests.takeAll().forEach(open)
        }
    }
}
