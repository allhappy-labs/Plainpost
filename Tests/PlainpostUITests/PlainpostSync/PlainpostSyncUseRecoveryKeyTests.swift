import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI
@testable import PlainpostUI

@MainActor
final class PlainpostSyncUseRecoveryKeyTests: XCTestCase {
    private struct Performer: PlainpostNodeTrustPerforming {
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            PlainpostNodeTrustReply(state: PlainpostNodeAccountState(membership: .none))
        }
    }

    private struct NoProfiles: SyncNodeBootstrapProfileStoring {
        func load() throws -> SyncNodeBootstrapProfile? { nil }
        func importProfile(_ profile: SyncNodeBootstrapProfile) throws {}
        func retire(expectedCapabilityID: Data) throws {}
    }

    private final class Recorder: @unchecked Sendable {
        var calls: [(origin: String, dropping: [AccountDeviceID], expected: AccountDeviceID?)] = []
        var keys: [AccountDeviceID] = []
        var failure: Error?
    }

    private var retained: [NodeAccountPageModel] = []

    private func model(_ recorder: Recorder) -> PlainpostSyncUseRecoveryKeyModel {
        let page = NodeAccountPageModel(dependencies: .init(
            performer: Performer(), authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Phone", profileStore: NoProfiles(),
            recoverDevice: { key, origin, _, dropping, expected in
                recorder.keys.append(key.deviceID)
                recorder.calls.append((origin.url.absoluteString, dropping, expected))
                if let failure = recorder.failure { recorder.failure = nil; throw failure }
            }
        ))
        retained.append(page)
        return page.useRecoveryKey
    }

    private let key = try! RecoveryKey.generate()
    private let address = "https://node.example.ts.net:8443"

    func testTypoIsCaughtBeforeAnyRequest() async {
        let recorder = Recorder()
        let use = model(recorder)
        // The checksum is 8 bits, so a random key's swap slips through about 1 time in 256. A fixed
        // key and a fixed swap that the checksum refuses make the typo path the same on every run.
        let typoKey = try! RecoveryKey(seed: Data((0..<32).map { UInt8($0) }))
        var words = typoKey.words
        XCTAssertNotEqual(words[2], "abandon")
        words[2] = "abandon"
        XCTAssertThrowsError(try RecoveryKey(words: words.joined(separator: " ")))
        use.words = words.joined(separator: " ")
        use.address = address
        await use.submit()
        XCTAssertEqual(use.message, PlainpostSyncCopy.useRecoveryKeyWrongWords)
        XCTAssertTrue(recorder.calls.isEmpty)
        XCTAssertEqual(use.phase, .entry)
    }

    func testHostedRecoveryFindsTheOriginFromStatus() async {
        let recorder = Recorder()
        let use = model(recorder)
        let nodeID = "70000000-0000-4000-8000-000000000002"
        use.hostedOrigin = { ("https://t1.sync.plainpost.dev", nodeID) }
        use.words = key.words.joined(separator: " ")
        await use.submit()
        XCTAssertEqual(recorder.calls.first?.origin, "https://t1.sync.plainpost.dev:443")
        XCTAssertEqual(recorder.calls.first?.expected?.rawValue, nodeID)
        XCTAssertEqual(use.phase, .done)
        XCTAssertEqual(use.words, "", "the words go as soon as they've worked")
    }

    func testOwnServerRecoveryAsksForTheAddress() async {
        let recorder = Recorder()
        let use = model(recorder)
        use.words = key.words.joined(separator: " ")
        await use.submit()
        XCTAssertEqual(use.phase, .needsAddress)
        XCTAssertTrue(recorder.calls.isEmpty)
        use.address = "not a url"
        await use.submit()
        XCTAssertEqual(use.message, PlainpostSyncCopy.useRecoveryKeyWrongAddress)
        use.address = address
        await use.submit()
        XCTAssertEqual(recorder.calls.first?.origin, address)
        XCTAssertEqual(use.phase, .done)
    }

    func testAScannedCodeCarriesTheAddress() async throws {
        let recorder = Recorder()
        let use = model(recorder)
        await use.scanned(key.code(origin: try NodeEndpointURL(address)))
        XCTAssertEqual(recorder.calls.first?.origin, address)
        XCTAssertEqual(use.phase, .done)
        await model(recorder).scanned("plainpost-join:v1?nope")
        XCTAssertEqual(recorder.calls.count, 1)
    }

    func testAtTheCapAsksWhichDeviceToDrop() async throws {
        let recorder = Recorder()
        let lost = NodeAccountRecovery.Member(id: try AccountDeviceID("70000000-0000-4000-8000-0000000000a1"), platform: "ios", label: "Old phone")
        recorder.failure = NodeAccountRecovery.Failure.atDeviceLimit([lost])
        let use = model(recorder)
        await use.scanned(key.code(origin: try NodeEndpointURL(address)))
        XCTAssertEqual(use.phase, .chooseDevice([lost]))
        XCTAssertEqual(recorder.calls.first?.dropping, [])
        await use.choose(lost)
        XCTAssertEqual(recorder.calls.last?.dropping, [lost.id])
        XCTAssertEqual(use.phase, .done)
    }

    func testAKeyTheNodeDoesntKnowSaysSoPlainly() async throws {
        let recorder = Recorder()
        recorder.failure = NodeAccountRecovery.Failure.keyNotAccepted
        let use = model(recorder)
        await use.scanned(key.code(origin: try NodeEndpointURL(address)))
        XCTAssertEqual(use.message, PlainpostSyncCopy.useRecoveryKeyNotAccepted(hosted: false))
        XCTAssertEqual(use.phase, .entry)
    }

    /// Opening the app never joins by itself: a use left waiting asks, and Cancel drops it.
    func testAWaitingUseAsksAndNeverGoesByItself() async throws {
        final class Journal: @unchecked Sendable { var pending = true; var resumed = 0 }
        let journal = Journal()
        let page = NodeAccountPageModel(dependencies: .init(
            performer: Performer(), authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Phone", profileStore: NoProfiles(),
            pendingRecovery: { journal.pending },
            resumeRecovery: { journal.resumed += 1; journal.pending = false; return true },
            cancelRecovery: { journal.pending = false }
        ))
        retained.append(page)
        await page.refresh()
        await page.load()
        XCTAssertTrue(page.pendingRecoveryPrompt)
        XCTAssertEqual(journal.resumed, 0, "nothing was sent unasked")
        await page.finishPendingRecovery()
        XCTAssertEqual(journal.resumed, 1)
        XCTAssertFalse(page.pendingRecoveryPrompt)
        journal.pending = true
        await page.refresh()
        page.cancelPendingRecovery()
        XCTAssertFalse(journal.pending)
        XCTAssertFalse(page.pendingRecoveryPrompt)
    }

    func testClosingForgetsTheWords() async throws {
        let use = model(Recorder())
        use.words = "abandon"
        use.address = address
        use.close()
        XCTAssertEqual(use.words, "")
        XCTAssertEqual(use.address, "")
        // The key and address held from a scan go too.
        let recorder = Recorder()
        recorder.failure = URLError(.notConnectedToInternet)
        let scanned = model(recorder)
        await scanned.scanned(key.code(origin: try NodeEndpointURL(address)))
        scanned.close()
        XCTAssertEqual(String(describing: scanned.heldForTests), "(false, false)")
    }

    /// A retry uses what's in the field now, not what the last attempt read.
    func testARetryUsesTheCorrectedWordsAndAddress() async throws {
        let recorder = Recorder()
        recorder.failure = URLError(.notConnectedToInternet)
        let use = model(recorder)
        let other = try RecoveryKey.generate()
        use.words = other.words.joined(separator: " ")
        use.address = "https://other.example.ts.net:8443"
        await use.submit()
        XCTAssertEqual(use.phase, .entry)
        use.words = key.words.joined(separator: " ")
        use.address = address
        await use.submit()
        XCTAssertEqual(recorder.keys.last, key.deviceID)
        XCTAssertEqual(recorder.calls.last?.origin, address)
    }

    /// A scan with no address on your own server asks for it, and keeps the scanned key.
    func testAScanThenAnAddressUsesTheScannedKey() async throws {
        let recorder = Recorder()
        let use = model(recorder)
        await use.scanned(key.code(origin: nil))
        XCTAssertEqual(use.phase, .needsAddress)
        use.address = address
        await use.submit()
        XCTAssertEqual(recorder.keys.last, key.deviceID)
    }

    func testTheSnapshotIsCoveredWheneverTheAppIsntActive() {
        XCTAssertFalse(RecoveryKeyCover.covers(.active))
        XCTAssertTrue(RecoveryKeyCover.covers(.inactive))
        XCTAssertTrue(RecoveryKeyCover.covers(.background))
    }
}
