import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostServiceIPC
@testable import PlainpostUI
import PlainpostNodeTransport

@MainActor
final class PlainpostSyncRecoveryKeyTests: XCTestCase {
    private final class Runner: PlainpostNodeTrustPerforming, @unchecked Sendable {
        var commands: [PlainpostNodeTrustCommand] = []
        var refuseAdd = false
        var refuseRemove = false
        var sawContentWhenAdding: (@Sendable () -> Void)?
        var origin: String? = "https://node.example.ts.net:8443"
        var state = PlainpostNodeAccountState(membership: .member, hasSession: true)
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            commands.append(command)
            let state = self.state
            switch command {
            case .recoveryKeyBinding:
                return PlainpostNodeTrustReply(state: state, outcome: .recoveryKeyBinding(accountID: "70000000-0000-4000-8000-000000000001", personID: "70000000-0000-4000-8000-000000000003", role: "admin", nodeID: "70000000-0000-4000-8000-000000000002", nodeSigningKeyDigest: Data(repeating: 3, count: 32), origin: origin))
            case .addRecoveryKey:
                sawContentWhenAdding?()
                return refuseAdd ? PlainpostNodeTrustReply(state: state, outcome: .none, failure: .refused) : PlainpostNodeTrustReply(state: state, outcome: .recoveryKeyAdded)
            case .removeRecoveryKey:
                return refuseRemove ? PlainpostNodeTrustReply(state: state, outcome: .none, failure: .refused) : PlainpostNodeTrustReply(state: state, outcome: .recoveryKeyRemoved)
            default:
                return PlainpostNodeTrustReply(state: state, outcome: .none)
            }
        }
    }

    private struct Authenticator: LocalApprovalAuthenticating {
        let allow: Bool
        let order: (@Sendable () -> Void)?
        func authenticate(reason: String) async throws {
            order?()
            if !allow { throw CancellationError() }
        }
    }

    private struct NoProfiles: SyncNodeBootstrapProfileStoring {
        func load() throws -> SyncNodeBootstrapProfile? { nil }
        func importProfile(_ profile: SyncNodeBootstrapProfile) throws {}
        func retire(expectedCapabilityID: Data) throws {}
    }

    private func model(_ runner: Runner, allow: Bool = true, order: (@Sendable () -> Void)? = nil) -> PlainpostSyncRecoveryKeyModel {
        let page = NodeAccountPageModel(dependencies: .init(performer: runner, authenticator: Authenticator(allow: allow, order: order), deviceLabel: "Phone", profileStore: NoProfiles()))
        retained.append(page)
        return page.recoveryKey
    }

    private var retained: [NodeAccountPageModel] = []
    private let knownSeed = Data((0 ..< 32).map { UInt8($0) })

    func testKeyIsShownOnlyAfterTheNodeAccepts() async throws {
        let runner = Runner()
        runner.refuseAdd = true
        let key = model(runner)
        await key.save()
        XCTAssertNil(key.content)
        guard case .failed = key.activity else { return XCTFail("no failure shown") }
        runner.refuseAdd = false
        await key.save()
        XCTAssertEqual(key.content?.words.count, 24)
        XCTAssertEqual(key.activity, .idle)
    }

    func testOnlyThePublicHalfLeavesTheApp() async throws {
        let runner = Runner()
        let key = model(runner)
        let seed = knownSeed
        key.generate = { try RecoveryKey(seed: seed) }
        await key.save()
        let known = try RecoveryKey(seed: seed)
        let scalars = try known.derivedScalarsForTests()
        for command in runner.commands {
            guard case .addRecoveryKey(let evidence, let authenticated) = command else { continue }
            XCTAssertTrue(authenticated)
            for secret in [seed, scalars.signing, scalars.agreement] {
                XCTAssertNil(evidence.range(of: secret))
                XCTAssertNil(evidence.range(of: Data(AccountWireCodec.encodeBase64URL(secret).utf8)))
            }
            for word in Set(known.words) where word.count > 6 {
                XCTAssertFalse(String(decoding: evidence, as: UTF8.self).contains(word))
            }
            XCTAssertFalse(command.description.contains(AccountWireCodec.encodeBase64URL(seed)))
        }
        XCTAssertFalse(String(describing: key.content as Any).contains(known.words[0]))
    }

    func testNotNowLeavesNoMember() async throws {
        // The turn-on flow's Not now never asks the model for a key: nothing is sent.
        let runner = Runner()
        _ = model(runner)
        XCTAssertTrue(runner.commands.isEmpty)
    }

    func testReplaceRemovesThenAdds() async throws {
        let runner = Runner()
        let key = model(runner)
        await key.save(replacing: true)
        let names = runner.commands.map(\.description)
        XCTAssertEqual(names.first, "removeRecoveryKey(authenticated: true)")
        XCTAssertEqual(names.last, "addRecoveryKey(authenticated: true)")
        XCTAssertNotNil(key.content)
    }

    func testAFailedRemoveAddsNothing() async throws {
        let runner = Runner()
        runner.refuseRemove = true
        let key = model(runner)
        await key.save(replacing: true)
        XCTAssertNil(key.content)
        XCTAssertFalse(runner.commands.contains { if case .addRecoveryKey = $0 { true } else { false } })
    }

    func testLocalAuthenticationPrecedesAdd() async throws {
        let runner = Runner()
        await model(runner, allow: false).save()
        XCTAssertTrue(runner.commands.isEmpty, "\(runner.commands)")
        await model(runner, allow: false).remove()
        XCTAssertTrue(runner.commands.isEmpty)
    }

    func testPageContainsWordsQRAndAddress() async throws {
        let runner = Runner()
        let key = model(runner)
        let seed = knownSeed
        key.generate = { try RecoveryKey(seed: seed) }
        await key.save()
        let own = try XCTUnwrap(key.content)
        XCTAssertEqual(own.words, try RecoveryKey(seed: seed).words)
        XCTAssertEqual(own.address, "https://node.example.ts.net:8443")
        let parsed = try RecoveryKey.parseCode(own.code)
        XCTAssertEqual(parsed.origin?.url.absoluteString, own.address)
        XCTAssertNotNil(NodeJoinQRCode.image(for: own.code))
        let pdf = try XCTUnwrap(RecoveryKeyPrinting.pdfData(own))
        XCTAssertTrue(pdf.starts(with: Data("%PDF".utf8)))
        XCTAssertGreaterThan(pdf.count, 1000)
    }

    func testSeedLeavesMemoryWhenTheScreenCloses() async throws {
        let runner = Runner()
        let key = model(runner)
        await key.save()
        XCTAssertNotNil(key.content)
        key.closePage()
        XCTAssertNil(key.content)
        XCTAssertTrue(key.leftUnsaved, "offers to replace a key left without a copy")
        await key.save()
        key.markSaved()
        key.closePage()
        XCTAssertFalse(key.leftUnsaved)
    }

    func testNoticesSayWhatToDoAboutTheKey() {
        let used = PlainpostSyncCopy.recoveryKeyUsedNotice(platform: "iPhone or iPad", chosenName: "Olha's iPhone", date: Date(timeIntervalSince1970: 1_800_000_000))
        XCTAssertTrue(used.contains("calls itself “Olha's iPhone”"), used)
        XCTAssertTrue(used.contains("replace your recovery key"), used)
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyAddedNotice(by: "Mac", date: nil).contains("replace the key"))
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyRemovedNotice(by: "Mac", date: nil).contains("save a new key"))
    }

    func testRemovingADeviceSaysToReplaceTheKey() async throws {
        let runner = Runner()
        runner.state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [.init(id: "70000000-0000-4000-8000-000000000009", platform: "ios", label: "Lost", isThisDevice: false)], hasRecoveryKey: true)
        let key = model(runner)
        let page = try XCTUnwrap(retained.last)
        await page.refresh()
        await page.remove(try XCTUnwrap(page.state?.devices.first))
        XCTAssertEqual(page.deviceMessage, PlainpostSyncCopy.recoveryKeyReplaceAfterRemoval)
        _ = key
    }

    func testTheBannerShowsWhatADeviceMustBeTold() {
        typealias Content = PlainpostSyncSecurityBannerContent
        XCTAssertNil(Content(state: PlainpostNodeAccountState(membership: .member), pendingRecovery: false, replaceDismissed: false))
        XCTAssertEqual(Content(state: nil, pendingRecovery: true, replaceDismissed: false)?.kind, .finishRecovery)
        let used = PlainpostNodeAccountState.Notice(kind: .addedByRecoveryKey, deviceLabel: "Finder's", platform: "ios", date: Date())
        let told = Content(state: PlainpostNodeAccountState(membership: .member, notices: [used]), pendingRecovery: false, replaceDismissed: false)
        XCTAssertEqual(told?.kind, .notices)
        XCTAssertTrue(told?.lines.first?.contains("replace your recovery key") == true)
        var flagged = PlainpostNodeAccountState(membership: .member)
        flagged.recoveryKeyMadeByRemovedDevice = true
        XCTAssertEqual(Content(state: flagged, pendingRecovery: false, replaceDismissed: false)?.kind, .replaceKey)
        XCTAssertNil(Content(state: flagged, pendingRecovery: false, replaceDismissed: true))
    }

    func testANewNoticeRaisesTheSystemAlertOnce() async throws {
        final class Alerts: @unchecked Sendable { var texts: [String] = [] }
        let alerts = Alerts()
        let runner = Runner()
        let used = PlainpostNodeAccountState.Notice(kind: .addedByRecoveryKey, deviceLabel: "New", platform: "ios", date: Date())
        runner.state = PlainpostNodeAccountState(membership: .member, hasSession: true, notices: [used])
        let page = NodeAccountPageModel(dependencies: .init(performer: runner, authenticator: Authenticator(allow: true, order: nil), deviceLabel: "Phone", profileStore: NoProfiles(), securityAlert: { alerts.texts.append($0) }))
        retained.append(page)
        await page.refresh()
        await page.refresh()
        XCTAssertEqual(alerts.texts.count, 1)
        XCTAssertTrue(alerts.texts[0].contains("recovery key"))
    }

    /// A kill while the page shows, or a lost answer, leaves a key in the chain nobody has a copy of.
    func testAKeyNeverSavedIsSaidToHaveNoCopyAfterARestart() async throws {
        let runner = Runner()
        let key = model(runner)
        let seed = knownSeed
        key.generate = { try RecoveryKey(seed: seed) }
        let store = RecoveryKeyCopyMemory()
        key.copies = store
        runner.refuseAdd = true // the answer is lost; the Node may have taken it
        await key.save()
        var state = PlainpostNodeAccountState(membership: .member)
        state.hasRecoveryKey = true
        state.recoveryKeyID = try RecoveryKey(seed: seed).deviceID.rawValue
        XCTAssertTrue(key.hasNoCopy(state), "not confirmed saved")
        let restarted = model(runner)
        restarted.copies = store
        XCTAssertTrue(restarted.hasNoCopy(state), "it stays across a restart")
        // Saved: told no longer.
        runner.refuseAdd = false
        runner.state.hasRecoveryKey = true
        key.generate = { try RecoveryKey(seed: seed) }
        await key.save()
        key.markSaved()
        XCTAssertFalse(key.hasNoCopy(state))
    }

    /// Settings' status: not saved is a warning, saved says when, a key made here and never kept is an error.
    func testTheSettingsStatusSaysWhetherAKeyIsSaved() throws {
        let runner = Runner()
        let key = model(runner)
        key.copies = RecoveryKeyCopyMemory()
        var state = PlainpostNodeAccountState(membership: .member)
        XCTAssertEqual(key.settingsStatus(state).kind, .attention)
        XCTAssertEqual(key.settingsStatus(state).text, "Not saved")
        state.hasRecoveryKey = true
        XCTAssertEqual(key.settingsStatus(state).kind, .ok)
        XCTAssertEqual(key.settingsStatus(nil).kind, .attention)
        state.recoveryKeyID = "k-1"
        key.copies.unconfirmedKeyID = "k-1"
        XCTAssertEqual(key.settingsStatus(state).kind, .error)
        XCTAssertEqual(key.settingsStatus(state).text, PlainpostSyncCopy.recoveryKeyLeftUnsaved)
    }

    /// Save again when a key exists replaces it: the add alone would be refused.
    func testASaveRetryWhenAKeyExistsReplacesIt() async throws {
        let runner = Runner()
        runner.state.hasRecoveryKey = true
        let key = model(runner)
        let page = try XCTUnwrap(retained.last)
        await page.refresh()
        await key.save()
        let names = runner.commands.map(\.description)
        XCTAssertTrue(names.contains("removeRecoveryKey(authenticated: true)"), "\(names)")
        XCTAssertNotNil(key.content)
    }

    func testAFailedReplaceSaysThereIsNoKeyNow() async throws {
        let runner = Runner()
        runner.refuseAdd = true
        let key = model(runner)
        await key.save(replacing: true)
        XCTAssertEqual(key.activity, .failed(PlainpostSyncCopy.recoveryKeyReplaceLeftNone))
    }

    func testACancelledPrintDoesntCountAsSaved() async throws {
        let runner = Runner()
        let key = model(runner)
        await key.save()
        key.printFinished(completed: false)
        XCTAssertFalse(key.savedACopy)
        key.printFinished(completed: true)
        XCTAssertTrue(key.savedACopy)
    }

    func testTheSavedPDFSaysItIsntEncrypted() {
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyPDFWarning.contains("isn’t encrypted"))
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyPDFWarning.contains("iCloud Drive"))
    }

    func testStepNamesAndCopyHaveNoJargon() {
        for text in [PlainpostSyncCopy.recoveryKeyExplain(hosted: true), PlainpostSyncCopy.recoveryKeyExplain(hosted: false), PlainpostSyncCopy.recoveryKeyPageWarning(hosted: true)] {
            for jargon in ["BIP39", "seed", "member", "P-256", "Node", "commit"] {
                XCTAssertFalse(text.contains(jargon), text)
            }
        }
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyExplain(hosted: false).contains("your own server"))
        XCTAssertTrue(PlainpostSyncCopy.recoveryKeyExplain(hosted: true).contains("Plainpost Sync"))
    }
}
