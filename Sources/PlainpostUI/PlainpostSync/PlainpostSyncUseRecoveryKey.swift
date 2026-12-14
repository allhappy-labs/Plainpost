import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import SwiftUI
import PlainpostCore

/// Using a recovery key on a fresh device (spec §6.2, §6.6). A typo is caught before any request.
/// The words stay only in this model, in the field, until the flow closes.
@MainActor
public final class PlainpostSyncUseRecoveryKeyModel: ObservableObject {
    public enum Phase: Equatable {
        case entry
        /// Typed words on your own server: their address comes from the page.
        case needsAddress
        case working
        /// At the limit for this kind of device: the user names one.
        case chooseDevice([NodeAccountRecovery.Member])
        /// The Node still lists this device's own keys (its membership here was lost): no key is
        /// needed, it reconnects instead.
        case reconnectInstead
        case done
    }

    @Published public private(set) var phase: Phase = .entry
    @Published public private(set) var message: String?
    @Published public var words = ""
    @Published public var address = ""

    /// Plainpost Sync: where its status says this account lives, and its Node. Nil: your own server.
    var hostedOrigin: (@MainActor () async throws -> (origin: String, nodeID: String?)?)?

    private unowned let page: NodeAccountPageModel
    /// What a scan gave. Typed words and a typed address are read afresh on every try, so a retry
    /// uses what the person corrected them to.
    private var scannedKey: RecoveryKey?
    private var scannedOrigin: NodeEndpointURL?
    private var key: RecoveryKey?
    private var origin: NodeEndpointURL?
    private var expectedNodeID: AccountDeviceID?
    /// The account the Node at the given address still lists this device in: Reconnect goes there, no other chain.
    private var reconnectAccountID: String?

    var heldForTests: (Bool, Bool) { (key != nil || scannedKey != nil, origin != nil || scannedOrigin != nil) }

    init(page: NodeAccountPageModel) {
        self.page = page
    }

    private var hosted: Bool { hostedOrigin != nil }

    /// Continue with the typed words, or the address they then needed.
    public func submit() async {
        guard phase == .entry || phase == .needsAddress else { return }
        message = nil
        if !words.isEmpty || scannedKey == nil {
            do {
                key = try RecoveryKey(words: words)
            } catch {
                key = nil
                message = PlainpostSyncCopy.useRecoveryKeyWrongWords
                phase = .entry
                return
            }
        } else {
            key = scannedKey
        }
        origin = scannedOrigin
        await findOriginAndRecover()
    }

    /// A scanned code holds the key and, on your own server, its address.
    public func scanned(_ text: String) async {
        message = nil
        do {
            let parsed = try RecoveryKey.parseCode(text)
            scannedKey = parsed.key
            scannedOrigin = parsed.origin
            key = parsed.key
            origin = parsed.origin
        } catch {
            message = PlainpostSyncCopy.useRecoveryKeyWrongCode
            return
        }
        await findOriginAndRecover()
    }

    public func choose(_ member: NodeAccountRecovery.Member) async {
        guard case .chooseDevice = phase else { return }
        await recover(dropping: [member.id])
    }

    /// Everything of the key goes with the flow.
    public func close() {
        key = nil
        origin = nil
        scannedKey = nil
        scannedOrigin = nil
        expectedNodeID = nil
        reconnectAccountID = nil
        words = ""
        address = ""
        message = nil
        phase = .entry
    }

    private func findOriginAndRecover() async {
        if let hostedOrigin {
            phase = .working
            do {
                guard let found = try await hostedOrigin(), let endpoint = Self.endpoint(found.origin) else {
                    fail(PlainpostSyncCopy.useRecoveryKeyFailed)
                    return
                }
                origin = endpoint
                expectedNodeID = found.nodeID.flatMap { try? AccountDeviceID($0) }
            } catch {
                fail(PlainpostSyncCopy.useRecoveryKeyFailed)
                return
            }
        } else if origin == nil {
            let typed = address.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !typed.isEmpty else {
                phase = .needsAddress
                return
            }
            guard let endpoint = Self.endpoint(typed) else {
                phase = .needsAddress
                message = PlainpostSyncCopy.useRecoveryKeyWrongAddress
                return
            }
            origin = endpoint
        }
        await recover(dropping: [])
    }

    /// An address as the Node writes it, with its port, or as a person or a status may write it.
    static func endpoint(_ text: String) -> NodeEndpointURL? {
        // The same reading as Reconnect's.
        NodeEndpointURL.typed(text)
    }

    private func recover(dropping: [AccountDeviceID]) async {
        guard let key, let origin, let recoverDevice = page.dependencies.recoverDevice else {
            fail(PlainpostSyncCopy.useRecoveryKeyFailed)
            return
        }
        phase = .working
        do {
            try page.dependencies.prepareIdentity()
            try await recoverDevice(key, origin, NodeAccountCopy.validLabel(page.dependencies.deviceLabel), dropping, expectedNodeID)
        } catch NodeAccountRecovery.Failure.atDeviceLimit(let members) {
            phase = .chooseDevice(members)
            return
        } catch NodeAccountRecovery.Failure.keyNotAccepted {
            self.key = nil
            self.origin = nil
            scannedKey = nil
            scannedOrigin = nil
            fail(PlainpostSyncCopy.useRecoveryKeyNotAccepted(hosted: hosted))
            return
        } catch NodeAccountRecovery.Failure.alreadyMember {
            fail(PlainpostSyncCopy.useRecoveryKeyAlreadyMember)
            return
        } catch NodeAccountRecovery.Failure.stillInChain(let accountID) {
            reconnectAccountID = accountID.rawValue
            // The key isn't spent: the words go, and Reconnect uses the address already given.
            self.key = nil
            scannedKey = nil
            words = ""
            message = nil
            phase = .reconnectInstead
            return
        } catch {
            fail(PlainpostSyncCopy.useRecoveryKeyFailed)
            return
        }
        self.key = nil
        self.origin = nil
        scannedKey = nil
        scannedOrigin = nil
        words = ""
        await page.recovered()
        phase = .done
    }

    /// Reconnect, from the recovery flow: the address the person gave, so the stored session isn't needed.
    public func reconnectInstead() async {
        guard phase == .reconnectInstead else { return }
        phase = .working
        if await page.reconnectThisDevice(address: origin?.url.absoluteString, accountID: reconnectAccountID) {
            reconnectAccountID = nil
            origin = nil
            scannedOrigin = nil
            phase = .done
        } else {
            if case .failed(let text) = page.reconnecting { message = text }
            phase = .reconnectInstead
        }
    }

    private func fail(_ text: String) {
        message = text
        phase = .entry
    }
}

struct PlainpostSyncUseRecoveryKeySheet: View {
    @ObservedObject var model: PlainpostSyncUseRecoveryKeyModel
    let hosted: Bool
    let finished: @MainActor () -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var isScanning = false
    @State private var showsWords = false
    @FocusState private var wordsFocused: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
            SheetHeader(title: PlainpostSyncCopy.useRecoveryKey)
            content
        }
        .padding(PlainpostTokens.Spacing.xxl)
        // A swipe would leave the words in the model: only Cancel and Continue close this.
        .interactiveDismissDisabled()
        .modifier(RecoveryKeyCoverModifier())
        .onDisappear { model.close() }
        #if os(macOS)
        .frame(width: 460)
        #else
        .presentationDetents([.large])
        #endif
        #if os(iOS) && canImport(VisionKit)
        .sheet(isPresented: $isScanning) {
            NodeJoinCodeScanner { code in
                isScanning = false
                Task { await model.scanned(code) }
            }
            .ignoresSafeArea()
        }
        #endif
    }

    @ViewBuilder
    private var content: some View {
        switch model.phase {
        case .entry:
            Text(PlainpostSyncCopy.useRecoveryKeyPrompt).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            #if os(iOS) && canImport(VisionKit)
            if NodeJoinCodeScanner.isAvailable {
                Button(PlainpostSyncCopy.useRecoveryKeyScan, systemImage: "qrcode.viewfinder") { isScanning = true }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.use-recovery-key.scan")
            }
            #endif
            // A secure field keeps the words off the keyboard's learning and off the screen.
            Group {
                if showsWords {
                    PlainpostTextField(PlainpostSyncCopy.useRecoveryKeyPrompt, text: $model.words, axis: .vertical,
                                       lineLimit: 3 ... 8, focus: $wordsFocused, identifier: "plainpost-sync.use-recovery-key.words")
                } else {
                    PlainpostTextField(PlainpostSyncCopy.useRecoveryKeyPrompt, text: $model.words, kind: .password,
                                       focus: $wordsFocused, identifier: "plainpost-sync.use-recovery-key.words")
                }
            }
            .autocorrectionDisabled()
            #if os(iOS)
            .textInputAutocapitalization(.never)
            .keyboardType(.asciiCapable)
            #endif
            Button(showsWords ? PlainpostSyncCopy.useRecoveryKeyHideWords : PlainpostSyncCopy.useRecoveryKeyShowWords) { showsWords.toggle() }
                .buttonStyle(.plainpost(.link, size: .inline))
                .font(PlainpostTokens.Typography.callout)
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.show-words")
            messageRow
            actions(continueDisabled: model.words.split(whereSeparator: \.isWhitespace).count != 24)
        case .needsAddress:
            Text(PlainpostSyncCopy.useRecoveryKeyAddressPrompt).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            PlainpostTextField(
                PlainpostSyncCopy.useRecoveryKeyAddress, text: $model.address, kind: .url,
                identifier: "plainpost-sync.use-recovery-key.address")
            messageRow
            actions(continueDisabled: model.address.isEmpty)
        case .working:
            LoadingRow(PlainpostSyncCopy.useRecoveryKeyWorking)
            .accessibilityIdentifier("plainpost-sync.use-recovery-key.working")
        case .chooseDevice(let members):
            Text(PlainpostSyncCopy.useRecoveryKeyLimitTitle).font(PlainpostTokens.Typography.headline)
            Text(PlainpostSyncCopy.useRecoveryKeyLimitMessage).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            ForEach(members, id: \.id.rawValue) { member in
                Button(member.label ?? NodeAccountCopy.platformName(member.platform)) { Task { await model.choose(member) } }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.use-recovery-key.device.\(member.id.rawValue)")
            }
        case .reconnectInstead:
            Text(NodeAccountCopy.reconnectInsteadOfRecovery(device: NodeAccountCopy.thisDevice, wording: hosted ? .hosted : .selfHost))
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.reconnect-instead")
            messageRow
            ActionButtonRow {
                Button(PlainpostSyncCopy.cancel) {
                    model.close()
                    dismiss()
                }
                .buttonStyle(.plainpost(.secondary))
            } primary: {
                Button(SyncNodeOverview.Action.reconnectThisDevice.title) { Task { await model.reconnectInstead() } }
                    .buttonStyle(.plainpost(.primary))
                    .accessibilityIdentifier("plainpost-sync.use-recovery-key.reconnect")
            }
        case .done:
            Text(PlainpostSyncCopy.useRecoveryKeyDoneTitle).font(PlainpostTokens.Typography.headline)
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.done-title")
            Text(PlainpostSyncCopy.useRecoveryKeyDoneMessage)
            HStack {
                Spacer()
                Button(PlainpostSyncCopy.continueButton) {
                    model.close()
                    finished()
                }
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.done")
            }
        }
    }

    @ViewBuilder
    private var messageRow: some View {
        if let message = model.message {
            StatusMessage(.error, message)
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.message")
        }
    }

    private func actions(continueDisabled: Bool) -> some View {
        ActionButtonRow {
            Button(PlainpostSyncCopy.cancel) {
                model.close()
                dismiss()
            }
            .buttonStyle(.plainpost(.secondary))
            .accessibilityIdentifier("plainpost-sync.use-recovery-key.cancel")
        } primary: {
            Button(PlainpostSyncCopy.useRecoveryKeyContinue) { Task { await model.submit() } }
                .buttonStyle(.plainpost(.primary))
                .disabled(continueDisabled)
                .accessibilityIdentifier("plainpost-sync.use-recovery-key.continue")
        }
    }
}
