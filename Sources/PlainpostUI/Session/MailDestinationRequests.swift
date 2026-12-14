import SwiftUI
import Combine
#if os(macOS)
import AppKit
#endif

/// Destinations another window asked a mail window to show (Settings › Advanced's Agent
/// Approvals and AI Index Status). The request waits here until the mail shell of the window it
/// names is on screen: a window still opening, unlocking or showing onboarding's pages takes it
/// once its shell shows. One window takes each request.
@MainActor
public final class MailDestinationRequests: ObservableObject {
    public struct Request: Equatable, Sendable {
        public let destination: PlainpostDestination
        /// The `NSWindow.windowNumber` brought forward for it; nil: the first mail window to show.
        public let windowNumber: Int?
    }

    @Published public private(set) var pending: Request?

    public init() {}

    /// A newer request replaces one still waiting.
    public func request(_ destination: PlainpostDestination, inWindowNumber windowNumber: Int?) {
        pending = Request(destination: destination, windowNumber: windowNumber)
    }

    /// The waiting destination, if it is addressed to `windowNumber` (or to any window); handed
    /// out once.
    public func take(windowNumber: Int?) -> PlainpostDestination? {
        guard let pending, pending.windowNumber == nil || pending.windowNumber == windowNumber else { return nil }
        self.pending = nil
        return pending.destination
    }
}

private struct MailDestinationRequestsKey: EnvironmentKey {
    static let defaultValue: MailDestinationRequests? = nil
}

public extension EnvironmentValues {
    var mailDestinationRequests: MailDestinationRequests? {
        get { self[MailDestinationRequestsKey.self] }
        set { self[MailDestinationRequestsKey.self] = newValue }
    }
}

/// Shows a waiting destination in this mail window once its shell is on screen.
struct MailDestinationRequestHandler: ViewModifier {
    let requests: MailDestinationRequests?
    let windowNumber: @MainActor () -> Int?
    let show: @MainActor (PlainpostDestination) -> Void

    func body(content: Content) -> some View {
        if let requests {
            content.modifier(Observed(requests: requests, windowNumber: windowNumber, show: show))
        } else {
            content
        }
    }

    private struct Observed: ViewModifier {
        @ObservedObject var requests: MailDestinationRequests
        let windowNumber: @MainActor () -> Int?
        let show: @MainActor (PlainpostDestination) -> Void

        func body(content: Content) -> some View {
            content
                .onAppear(perform: drain)
                .onChange(of: requests.pending) { _, _ in drain() }
                #if os(macOS)
                // The window may attach after the shell appears: try again once it is key.
                .onReceive(NotificationCenter.default.publisher(for: NSWindow.didBecomeKeyNotification)) { _ in drain() }
                #endif
        }

        private func drain() {
            guard requests.pending != nil else { return }
            let number = windowNumber()
            // A request naming a window waits until this window knows its own number.
            if requests.pending?.windowNumber != nil, number == nil { return }
            if let destination = requests.take(windowNumber: number) { show(destination) }
        }
    }
}

/// Which mail window Settings brings forward: the frontmost visible one, else a minimised one
/// (shown again, not a second window opened). Nil: open a new one.
public enum MailWindowTarget {
    public struct Candidate: Equatable, Sendable {
        public let number: Int
        public let isMail: Bool
        public let isVisible: Bool
        public let isMiniaturized: Bool

        public init(number: Int, isMail: Bool, isVisible: Bool, isMiniaturized: Bool) {
            self.number = number
            self.isMail = isMail
            self.isVisible = isVisible
            self.isMiniaturized = isMiniaturized
        }
    }

    /// `windows` front to back.
    public static func choose(_ windows: [Candidate]) -> Candidate? {
        let mail = windows.filter(\.isMail)
        return mail.first { $0.isVisible && !$0.isMiniaturized } ?? mail.first(where: \.isMiniaturized)
    }
}
