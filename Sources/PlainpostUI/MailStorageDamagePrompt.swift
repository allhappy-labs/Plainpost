import Combine
import Foundation
import PlainpostCore
import SwiftUI

/// The damaged-storage prompt (production-readiness audit STO-5), one model and one look for both apps: when a core
/// answers `store_corrupt` (`MailStorageDamageMonitor`), the app asks to Reset Mail Storage. The core has already
/// stopped writing to the damaged file, so nothing more is lost meanwhile; a reset sets the file aside, starts a new
/// one and carries the drafts, outbox and queued changes over (`MailStorageResetAction`: the iPhone's in process,
/// the Mac's through its service). It asks once per session: Not Now leaves it until the next launch, and a reset
/// re-arms it, so damage to the new file asks again.
@MainActor public final class MailStorageDamagePrompt: ObservableObject {
    public static let title = "Mail storage is damaged"
    public static let resetTitle = "Reset Mail Storage"
    public static let notNowTitle = "Not Now"
    public static let resetIdentifier = "mail-store.damaged.reset"
    public static let resetAnywayIdentifier = "mail-store.damaged.reset-anyway"
    public static let notNowIdentifier = "mail-store.damaged.not-now"
    public static let progressIdentifier = "mail-store.damaged.progress"

    /// What happened, that nothing more is lost, and what a reset keeps (and where, until it is back).
    public static func message(heldLocation: String) -> String {
        "Plainpost found a problem in its mail storage on this device and stopped saving changes to it, so nothing "
            + "more is lost. Reset Mail Storage sets it aside and starts a new one: your mail downloads again from your "
            + "accounts, and your drafts, unsent and queued mail and labels are kept (until they're back, in the old "
            + "file \(heldLocation))."
    }

    @Published public var isPresented = false
    @Published public private(set) var isResetting = false
    /// Why the last reset didn't finish; the prompt shows it in place of its message.
    @Published public private(set) var failure: String?
    /// The last reset found calendar writes under way: the prompt offers Reset Anyway.
    @Published public private(set) var offersResetAnyway = false

    private let action: MailStorageResetAction?
    private let monitor: MailStorageDamageMonitor
    private let afterReset: () -> Void
    private var observation: AnyCancellable?

    /// `action`: the app's Reset Mail Storage (nil: the prompt never shows). `afterReset`: what the app does once the
    /// new storage is in place (the core resyncs it on its own).
    public init(
        action: MailStorageResetAction?, monitor: MailStorageDamageMonitor = .shared, afterReset: @escaping () -> Void = {}
    ) {
        self.action = action
        self.monitor = monitor
        self.afterReset = afterReset
        observation = NotificationCenter.default.publisher(for: MailStorageDamageMonitor.damageReported, object: monitor)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.damageReported() } }
        // Damage reported before the app's view came up (a read at launch).
        if monitor.isDamaged { damageReported() }
    }

    /// The prompt's text: why the last reset failed, else what happened.
    public var displayMessage: String {
        failure ?? Self.message(heldLocation: action?.heldLocation ?? "on this device")
    }

    /// A core answered `store_corrupt`: asks, unless the app already did this session (`claimPrompt()`, whichever
    /// prompt asked) or a reset is running.
    public func damageReported() {
        guard action != nil, !isResetting, monitor.claimPrompt() else { return }
        failure = nil
        offersResetAnyway = false
        isPresented = true
    }

    /// Not Now: the prompt goes, and doesn't ask again this session.
    public func notNow() {
        isPresented = false
        failure = nil
        offersResetAnyway = false
    }

    /// Runs the reset; the returned task is for tests. `force` is Reset Anyway's. A failure asks again with its
    /// reason; success clears the monitor and re-arms the prompt.
    @discardableResult
    public func reset(force: Bool = false) -> Task<Void, Never>? {
        isPresented = false
        guard let action, !isResetting else { return nil }
        isResetting = true
        failure = nil
        offersResetAnyway = false
        return Task { [weak self, monitor] in
            do {
                try await action.run(force)
                monitor.clear()
                guard let self else { return }
                self.isResetting = false
                self.afterReset()
            } catch is MailStorageCalendarBusy {
                guard let self else { return }
                self.isResetting = false
                self.failure = MailStorageResetPrompt.calendarBusyLine
                self.offersResetAnyway = true
                self.isPresented = true
            } catch {
                guard let self else { return }
                self.isResetting = false
                self.failure = MailStorageResetPrompt.failureLine(error)
                self.isPresented = true
            }
        }
    }
}

/// The app's mail with the damaged-storage prompt over it (both apps' shells), owning the prompt's model.
public struct MailStorageDamagePromptHost<Content: View>: View {
    @StateObject private var prompt: MailStorageDamagePrompt
    let content: Content

    public init(
        action: MailStorageResetAction?, afterReset: @escaping () -> Void = {}, @ViewBuilder content: () -> Content
    ) {
        _prompt = StateObject(wrappedValue: MailStorageDamagePrompt(action: action, afterReset: afterReset))
        self.content = content()
    }

    public var body: some View {
        content.mailStorageDamagePrompt(prompt)
    }
}

/// The prompt as an alert over the app's mail, with a strip while the reset runs; both apps attach it to their mail
/// (`mailStorageDamagePrompt(_:)`).
struct MailStorageDamagePromptModifier: ViewModifier {
    @ObservedObject var prompt: MailStorageDamagePrompt

    func body(content: Content) -> some View {
        content
            .safeAreaInset(edge: .top, spacing: 0) {
                if prompt.isResetting {
                    AppShellStatusStrip(
                        .working, message: MailStorageResetPrompt.resettingLine,
                        identifier: MailStorageDamagePrompt.progressIdentifier)
                }
            }
            .alert(MailStorageDamagePrompt.title, isPresented: $prompt.isPresented) {
                Button(MailStorageDamagePrompt.resetTitle, role: .destructive) { prompt.reset() }
                    .accessibilityIdentifier(MailStorageDamagePrompt.resetIdentifier)
                if prompt.offersResetAnyway {
                    Button(MailStorageResetPrompt.resetAnywayTitle) { prompt.reset(force: true) }
                        .accessibilityIdentifier(MailStorageDamagePrompt.resetAnywayIdentifier)
                }
                Button(MailStorageDamagePrompt.notNowTitle, role: .cancel) { prompt.notNow() }
                    .accessibilityIdentifier(MailStorageDamagePrompt.notNowIdentifier)
            } message: {
                Text(prompt.displayMessage)
            }
    }
}

extension View {
    /// Asks to Reset Mail Storage when a core finds the store damaged (STO-5), on both apps.
    public func mailStorageDamagePrompt(_ prompt: MailStorageDamagePrompt) -> some View {
        modifier(MailStorageDamagePromptModifier(prompt: prompt))
    }
}
