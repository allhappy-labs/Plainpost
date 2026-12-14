import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI
import UniformTypeIdentifiers

/// Saving a recovery key (spec §6.6), on Plainpost Sync and on your own server. The key is made and
/// held here, in the app: only its public half and signature go to the session's runner, and the
/// page shows only after the Node accepted them. Closing the page drops it: nothing stores the words.
@MainActor
public final class PlainpostSyncRecoveryKeyModel: ObservableObject {
    public enum Activity: Equatable {
        case idle, working
        case failed(String)
    }

    @Published public private(set) var activity: Activity = .idle
    /// The key's page, between the Node's acceptance and closing it.
    @Published public private(set) var content: RecoveryKeyPageContent?
    /// Which key was made here with no copy confirmed yet. It outlives the app: a kill while the page
    /// shows, or a lost answer, leaves a key in the chain that nobody can use.
    var copies: any RecoveryKeyCopyStoring = RecoveryKeyCopyDefaults()
    /// The page has been printed or saved at least once.
    @Published public private(set) var savedACopy = false
    /// The person left the page without a copy: that key can't help them.
    @Published public private(set) var leftUnsaved = false

    private unowned let page: NodeAccountPageModel
    /// The key maker; tests give a known key.
    var generate: @Sendable () throws -> RecoveryKey = { try RecoveryKey.generate() }
    var now: @Sendable () -> Date = Date.init

    init(page: NodeAccountPageModel) {
        self.page = page
    }

    private var hosted: Bool { NodeWording.current.isHosted }

    /// Saves a new key: local authentication, the Node accepts it, and only then the page.
    public func save(replacing asked: Bool = false) async {
        guard activity != .working, content == nil else { return }
        // A key already there would make the add refused: save again means replace.
        let replacing = asked || page.state?.hasRecoveryKey == true
        do {
            try await page.dependencies.authenticator.authenticate(reason: PlainpostSyncCopy.recoveryKeyAddReason(hosted: hosted))
        } catch {
            activity = .failed(NodeAccountCopy.message(for: .notAuthenticated))
            return
        }
        activity = .working
        leftUnsaved = false
        savedACopy = false
        if replacing {
            // Between these two the account has no key, the same as never having saved one.
            guard let removed = await page.run(.removeRecoveryKey(authenticated: true)), removed.failure == nil else {
                activity = .failed(PlainpostSyncCopy.recoveryKeyFailed)
                return
            }
        }
        guard let reply = await page.run(.recoveryKeyBinding), case .recoveryKeyBinding(let accountID, let personID, let role, let nodeID, let digest, let origin) = reply.outcome else {
            activity = .failed(PlainpostSyncCopy.recoveryKeyFailed)
            return
        }
        do {
            let key = try generate()
            // Written before the Node hears of it: whatever happens next, this key has no copy yet.
            copies.unconfirmedKeyID = key.deviceID.rawValue
            let evidence = try key.memberEvidence(binding: .init(accountID: accountID, personID: personID, role: role, nodeID: nodeID, nodeSigningKeyDigest: digest), issuedAt: now())
            guard let added = await page.run(.addRecoveryKey(evidence: evidence.wire, authenticated: true)), added.failure == nil, case .recoveryKeyAdded = added.outcome else {
                activity = .failed(replacing ? PlainpostSyncCopy.recoveryKeyReplaceLeftNone : PlainpostSyncCopy.recoveryKeyFailed)
                return
            }
            let endpoint = hosted ? nil : origin.flatMap { try? NodeEndpointURL($0) }
            content = RecoveryKeyPageContent(words: key.words, code: key.code(origin: endpoint), address: endpoint?.url.absoluteString, hosted: hosted)
            activity = .idle
        } catch {
            activity = .failed(PlainpostSyncCopy.recoveryKeyFailed)
        }
    }

    /// The page was printed or saved.
    public func markSaved() {
        savedACopy = true
        copies.unconfirmedKeyID = nil
    }

    /// The print panel closed: only a print that went counts as a copy.
    public func printFinished(completed: Bool) {
        if completed { markSaved() }
    }

    /// The account's key was made here and never confirmed saved.
    public func hasNoCopy(_ state: PlainpostNodeAccountState?) -> Bool {
        guard let id = state?.recoveryKeyID, state?.hasRecoveryKey == true else { return false }
        return content == nil && copies.unconfirmedKeyID == id
    }

    /// Closes the page. The words go with it.
    public func closePage() {
        leftUnsaved = content != nil && !savedACopy
        content = nil
    }

    public func remove() async {
        guard activity != .working else { return }
        do {
            try await page.dependencies.authenticator.authenticate(reason: PlainpostSyncCopy.recoveryKeyRemoveReason(hosted: hosted))
        } catch {
            activity = .failed(NodeAccountCopy.message(for: .notAuthenticated))
            return
        }
        activity = .working
        guard let reply = await page.run(.removeRecoveryKey(authenticated: true)), reply.failure == nil else {
            activity = .failed(PlainpostSyncCopy.recoveryKeyFailed)
            return
        }
        leftUnsaved = false
        activity = .idle
    }
}

extension PlainpostSyncRecoveryKeyModel {
    /// What the Settings row says of the account's key: saved (when), not saved (a warning), or
    /// made here and never kept (an error: replace it).
    struct SettingsStatus: Equatable {
        let kind: FormStatusKind
        let text: String
        let identifier: String
    }

    func settingsStatus(_ state: PlainpostNodeAccountState?) -> SettingsStatus {
        if activity == .working {
            return .init(kind: .working, text: PlainpostSyncCopy.recoveryKeyWorking, identifier: "plainpost-sync.settings.recovery-key.working")
        }
        if leftUnsaved || hasNoCopy(state) {
            return .init(kind: .error, text: PlainpostSyncCopy.recoveryKeyLeftUnsaved, identifier: "plainpost-sync.settings.recovery-key.unsaved")
        }
        if state?.hasRecoveryKey == true {
            return .init(kind: .ok, text: PlainpostSyncCopy.recoveryKeySavedStatus(state?.recoveryKeySavedAt),
                         identifier: "plainpost-sync.settings.recovery-key.saved")
        }
        return .init(kind: .attention, text: PlainpostSyncCopy.recoveryKeyNotSaved, identifier: "plainpost-sync.settings.recovery-key.none")
    }
}

/// Where a key with no confirmed copy is remembered. It holds an ID, nothing secret.
protocol RecoveryKeyCopyStoring: AnyObject {
    var unconfirmedKeyID: String? { get set }
}

final class RecoveryKeyCopyDefaults: RecoveryKeyCopyStoring {
    private static let key = "plainpost.recoveryKey.unconfirmed.v1"
    var unconfirmedKeyID: String? {
        get { UserDefaults.standard.string(forKey: Self.key) }
        set { UserDefaults.standard.set(newValue, forKey: Self.key) }
    }
}

final class RecoveryKeyCopyMemory: RecoveryKeyCopyStoring {
    var unconfirmedKeyID: String?
}

/// Covers the 24 words in the app switcher's snapshot, and off the Mac's screen sharing.
enum RecoveryKeyCover {
    static func covers(_ phase: ScenePhase) -> Bool { phase != .active }
}

struct RecoveryKeyCoverModifier: ViewModifier {
    @Environment(\.scenePhase) private var phase

    func body(content: Content) -> some View {
        content
            .overlay {
                if RecoveryKeyCover.covers(phase) {
                    Rectangle().fill(.background).ignoresSafeArea()
                        .overlay(Image(systemName: "lock.fill").font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.hero)).foregroundStyle(.secondary))
                        .accessibilityIdentifier("plainpost-sync.recovery-key.cover")
                }
            }
            #if os(macOS)
            .background(RecoveryKeyHiddenWindow())
            #endif
    }
}

#if os(macOS)
/// Keeps the window showing a key out of screenshots, screen sharing and window previews.
private struct RecoveryKeyHiddenWindow: NSViewRepresentable {
    func makeNSView(context: Context) -> NSView {
        let view = NSView()
        DispatchQueue.main.async { view.window?.sharingType = .none }
        return view
    }

    func updateNSView(_ view: NSView, context: Context) {}

    static func dismantleNSView(_ view: NSView, coordinator: ()) {
        view.window?.sharingType = .readOnly
    }
}
#endif

/// The turn-on flow's offer: Save a recovery key, or Not now.
struct PlainpostSyncRecoveryKeyScreen: View {
    @ObservedObject var model: PlainpostSyncRecoveryKeyModel
    let hosted: Bool
    let done: @MainActor () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: PlainpostSyncCopy.recoveryKeySave)
            Text(PlainpostSyncCopy.recoveryKeyExplain(hosted: hosted))
            if case .failed(let message) = model.activity {
                StatusMessage(.error, message)
                    .accessibilityIdentifier("plainpost-sync.recovery-key.message")
            }
            ActionButtonRow {
                Button(PlainpostSyncCopy.notNow, action: done)
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.recovery-key.not-now")
            } primary: {
                // The spinner stays beside Save, stacked or not.
                HStack {
                    if model.activity == .working { ProgressView().controlSize(.small) }
                    Button(PlainpostSyncCopy.recoveryKeySave) { Task { await model.save() } }
                        .buttonStyle(.plainpost(.primary))
                        .disabled(model.activity == .working)
                        .accessibilityIdentifier("plainpost-sync.recovery-key.save")
                }
            }
        }
        .sheet(item: Binding(get: { model.content }, set: { if $0 == nil { model.closePage(); done() } })) { content in
            RecoveryKeySheet(model: model, content: content) { model.closePage(); done() }
        }
    }
}

/// Settings: "Recovery key saved on <date>" with Replace and Remove, or Save.
struct PlainpostSyncRecoveryKeySection: View {
    @ObservedObject var model: PlainpostSyncRecoveryKeyModel
    let state: PlainpostNodeAccountState?
    let hosted: Bool
    @State private var confirmingRemove = false
    @State private var confirmingReplace = false

    var body: some View {
        let status = model.settingsStatus(state)
        // The key's status leads its actions; the header names it.
        FormSection(PlainpostSyncCopy.recoveryKeyTitle, footer: PlainpostSyncCopy.recoveryKeyExplain(hosted: hosted)) {
            FormActionRow {
                FormStatus(status.kind, status.text)
                    .accessibilityIdentifier(status.identifier)
            } secondary: {
                if state?.hasRecoveryKey == true {
                    FormButton(PlainpostSyncCopy.recoveryKeyRemoveButton, role: .destructive,
                               identifier: "plainpost-sync.settings.recovery-key.remove") { confirmingRemove = true }
                }
            } primary: {
                if state?.hasRecoveryKey == true {
                    FormButton(PlainpostSyncCopy.recoveryKeyReplaceButton,
                               role: model.hasNoCopy(state) || model.leftUnsaved ? .primary : .secondary,
                               identifier: "plainpost-sync.settings.recovery-key.replace") { confirmingReplace = true }
                } else {
                    FormButton(PlainpostSyncCopy.recoveryKeySaveButton, role: .primary,
                               identifier: "plainpost-sync.settings.recovery-key.save") { Task { await model.save() } }
                }
            }
            .disabled(model.activity == .working)
            if state?.recoveryKeyMadeByRemovedDevice == true {
                FormStatus(.attention, PlainpostSyncCopy.recoveryKeyMadeByRemovedDevice)
                    .accessibilityIdentifier("plainpost-sync.settings.recovery-key.removed-device")
            }
            if case .failed(let message) = model.activity {
                FormStatus(.error, message)
                    .accessibilityIdentifier("plainpost-sync.settings.recovery-key.message")
            }
        }
        .syncNodeSettingsGroup("plainpost-sync.settings.recovery-key")
        .confirmationDialog(PlainpostSyncCopy.recoveryKeyRemoveTitle, isPresented: $confirmingRemove, titleVisibility: .visible) {
            Button(PlainpostSyncCopy.recoveryKeyRemove, role: .destructive) { Task { await model.remove() } }
        } message: { Text(PlainpostSyncCopy.recoveryKeyRemoveMessage) }
        .confirmationDialog(PlainpostSyncCopy.recoveryKeyReplace, isPresented: $confirmingReplace, titleVisibility: .visible) {
            Button(PlainpostSyncCopy.recoveryKeyReplace, role: .destructive) { Task { await model.save(replacing: true) } }
        } message: { Text(PlainpostSyncCopy.recoveryKeyReplaceMessage) }
        .sheet(item: Binding(get: { model.content }, set: { if $0 == nil { model.closePage() } })) { content in
            RecoveryKeySheet(model: model, content: content) { model.closePage() }
        }
    }
}

/// The page once the Node accepted the key: Print, Save as PDF, Done.
struct RecoveryKeySheet: View {
    @ObservedObject var model: PlainpostSyncRecoveryKeyModel
    let content: RecoveryKeyPageContent
    let close: @MainActor () -> Void
    @State private var exporting = false
    @State private var confirmingLeave = false

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
            SheetHeader(title: PlainpostSyncCopy.recoveryKeyReady(hosted: content.hosted), subtitle: PlainpostSyncCopy.recoveryKeyPDFWarning)
            // The page fits the sheet's width, so the header and buttons keep theirs; a short
            // screen scrolls it rather than shrinking it further.
            ScrollView {
                RecoveryKeyPagePreview(content: content)
                    .privacySensitive()
            }
            .scrollBounceBehavior(.basedOnSize)
            ActionButtonRow {
                Button(PlainpostSyncCopy.recoveryKeyPrint) {
                    RecoveryKeyPrinting.printPage(content) { model.printFinished(completed: $0) }
                }
                .buttonStyle(.plainpost(.secondary))
                .accessibilityIdentifier("plainpost-sync.recovery-key.print")
                Button(PlainpostSyncCopy.recoveryKeySavePDF) { exporting = true }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.recovery-key.save-pdf")
            } primary: {
                Button(PlainpostSyncCopy.done) {
                    if model.savedACopy { close() } else { confirmingLeave = true }
                }
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("plainpost-sync.recovery-key.done")
            }
        }
        .padding(PlainpostTokens.Spacing.xl)
        #if os(macOS)
        .frame(width: 560, height: 680)
        #endif
        .interactiveDismissDisabled()
        .modifier(RecoveryKeyCoverModifier())
        .fileExporter(isPresented: $exporting, document: RecoveryKeyPDFDocument(content: content), contentType: .pdf, defaultFilename: PlainpostSyncCopy.recoveryKeyPDFName) { result in
            if case .success = result { model.markSaved() }
        }
        .confirmationDialog(PlainpostSyncCopy.recoveryKeyLeaveTitle, isPresented: $confirmingLeave, titleVisibility: .visible) {
            Button(PlainpostSyncCopy.recoveryKeyLeave, role: .destructive, action: close)
            Button(PlainpostSyncCopy.recoveryKeyStay, role: .cancel) {}
        } message: { Text(PlainpostSyncCopy.recoveryKeyLeaveMessage) }
    }
}
