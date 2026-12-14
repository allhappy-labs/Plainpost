import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

/// A fresh device recovering with a recovery key, against the in-memory Node.
final class NodeAccountRecoveryTests: XCTestCase {
    private let origin = try! NodeEndpointURL(FakeAccountNode.origin)

    /// An owner on the Node with a key added, and a fresh device.
    private func world() async throws -> (node: FakeAccountNode, owner: NodeAccountTestDevice, key: RecoveryKey, fresh: NodeAccountTestDevice) {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await owner.genesis()
        let key = try RecoveryKey.generate()
        try await add(key, by: owner)
        return (node, owner, key, try NodeAccountTestDevice(node: node, platform: .ios))
    }

    private func add(_ key: RecoveryKey, by owner: NodeAccountTestDevice) async throws {
        let membership = try XCTUnwrap(try owner.nodeAccounts.loadActiveMembership())
        let identity = try XCTUnwrap(try owner.credentials.loadExistingDeviceIdentity())
        let trust = try owner.credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
        let entry = try await trust.makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true)
        let sync = try owner.sync()
        _ = try await sync.submit(entry)
    }

    private func recovery(_ device: NodeAccountTestDevice) -> NodeAccountRecovery {
        NodeAccountRecovery(credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore, platform: device.platform, transportClient: device.tls, now: { [node = device.node] in node.now })
    }

    private func recoveryAt(_ device: NodeAccountTestDevice, _ date: Date) -> NodeAccountRecovery {
        NodeAccountRecovery(credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore, platform: device.platform, transportClient: device.tls, now: { date })
    }

    func testTypoIsCaughtBeforeAnyRequest() async throws {
        let w = try await world()
        // The checksum is 8 bits, so a random swap slips through about 1 time in 256. A fixed
        // key and a fixed swap make the typo path the same on every run.
        let key = try RecoveryKey(seed: Data((0..<32).map { UInt8($0) }))
        var words = key.words
        XCTAssertNotEqual(words[2], "abandon")
        words[2] = "abandon"
        XCTAssertNoThrow(try RecoveryKey(words: key.words.joined(separator: " ")), "the untouched words read back")
        XCTAssertThrowsError(try RecoveryKey(words: words.joined(separator: " ")))
        XCTAssertEqual(w.node.recoveryRequests, 0)
    }

    func testRecoversAFreshDevice() async throws {
        let w = try await world()
        let membership = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Olha's iPhone")
        XCTAssertEqual(membership.platform, .ios)
        let head = try XCTUnwrap(try w.fresh.credentials.loadCurrentTrustHead(for: membership.accountID))
        XCTAssertFalse(head.members.contains { $0.deviceID == w.key.deviceID }, "the used key is gone")
        XCTAssertTrue(head.members.contains { $0.deviceID == membership.deviceID })
        // This device joins the key's person with the key's role.
        let added = try XCTUnwrap(head.member(membership.deviceID))
        let owner = try XCTUnwrap(head.member(try w.owner.membership().deviceID))
        XCTAssertEqual(added.personID, owner.personID)
        XCTAssertEqual(added.role, "admin")
        XCTAssertEqual(head.transition.kind, "recovery")
        // The owner syncs it, and it verifies for them too.
        _ = try await w.owner.sync().synchronize()
        let ownerHead = try w.owner.credentials.loadCurrentTrustHead(for: membership.accountID)
        XCTAssertEqual(ownerHead, head)
    }

    func testUseSavesMembershipAndEndpointTogether() async throws {
        let w = try await world()
        let membership = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
        XCTAssertEqual(try w.fresh.nodeAccounts.loadActiveMembership(), membership)
        let persisted = try w.fresh.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)
        let identity = try XCTUnwrap(try w.fresh.credentials.loadExistingDeviceIdentity())
        XCTAssertEqual(try w.fresh.endpointStore.loadEndpoint(for: persisted.reference, identity: identity), origin.url)
        XCTAssertNil(try w.fresh.nodeAccounts.loadPendingRecovery())
        // Its session works from sequence 1.
        let trust = NodeTrustClient(sender: try w.fresh.transport(), accountID: membership.accountID, nodeID: membership.nodeID)
        let page = try await trust.chainPage(after: nil, pin: .digest(membership.nodeSigningKeyDigest)).page
        XCTAssertFalse(page.entries.isEmpty)
    }

    func testALostAnswerFinishesFromTheJournalOnceConfirmed() async throws {
        let w = try await world()
        w.node.loseNextRecoveryAnswer = true
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
            XCTFail("the answer was lost")
        } catch {}
        XCTAssertNotNil(try w.fresh.nodeAccounts.loadPendingRecovery(), "journalled before it was sent")
        XCTAssertNil(try w.fresh.nodeAccounts.loadActiveMembership())
        let requests = w.node.recoveryRequests
        // Nothing goes without the person's say-so.
        do {
            _ = try await recovery(w.fresh).resume(confirmed: false)
            XCTFail("resumed unasked")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .needsConfirmation) }
        XCTAssertEqual(w.node.recoveryRequests, requests)
        let membership = try await recovery(w.fresh).resume(confirmed: true)
        XCTAssertEqual(try w.fresh.nodeAccounts.loadActiveMembership(), membership)
        XCTAssertNil(try w.fresh.nodeAccounts.loadPendingRecovery())
    }

    /// An entry that never landed, left behind on a device, doesn't join anyone later.
    func testCancelClearsAPendingRecovery() async throws {
        let w = try await world()
        w.node.unreachable = true
        do { _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone") } catch {}
        w.node.unreachable = false
        // Unreachable before any chain was read: nothing journalled yet.
        XCTAssertFalse(try recovery(w.fresh).hasPending)
        w.node.failNextRecoveryUse = true
        do { _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone") } catch {}
        XCTAssertTrue(try recovery(w.fresh).hasPending)
        try recovery(w.fresh).cancelPending()
        XCTAssertFalse(try recovery(w.fresh).hasPending)
        let result = try await recovery(w.fresh).resume(confirmed: true)
        XCTAssertNil(result)
    }

    func testAStaleJournalIsDropped() async throws {
        let w = try await world()
        w.node.failNextRecoveryUse = true
        do { _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone") } catch {}
        let later = recoveryAt(w.fresh, Date().addingTimeInterval(NodeAccountRecovery.maximumPendingAge + 60))
        do {
            _ = try await later.resume(confirmed: true)
            XCTFail("a stale journal went")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .keyNotAccepted) }
        XCTAssertFalse(try later.hasPending)
    }

    /// Words typed later finish a stuck use rather than meeting it.
    func testRecoverFinishesAPendingUseFirst() async throws {
        let w = try await world()
        w.node.loseNextRecoveryAnswer = true
        do { _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone") } catch {}
        // The key is used, so a fresh try would 404; the journal gets the device in.
        let membership = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
        XCTAssertEqual(try w.fresh.nodeAccounts.loadActiveMembership(), membership)
    }

    /// A crash between chunks of the install: the head is already past the use.
    func testACrashBetweenHistoryChunksStillFinishes() async throws {
        let w = try await world()
        w.node.loseNextRecoveryAnswer = true
        do { _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone") } catch {}
        let pending = try XCTUnwrap(try w.fresh.nodeAccounts.loadPendingRecovery())
        let useDigest = try NodeTrustHistoryEntryV2.decode(pending.entry).commitDigest
        let chain = try w.node.currentEntryWires().map { try NodeTrustHistoryEntryV2.decode($0) }
        XCTAssertEqual(chain.last!.commitDigest, useDigest)
        // A later commit lands, and the install dies having gone past the use.
        _ = try await w.owner.sync().synchronize()
        try await add(try RecoveryKey.generate(), by: w.owner)
        let identity = try XCTUnwrap(try w.fresh.credentials.loadExistingDeviceIdentity())
        let trust = try w.fresh.credentials.makeTrustCoordinator(accountID: pending.membership.accountID, deviceID: pending.membership.deviceID, platform: pending.membership.platform, identity: identity)
        try await trust.acceptHistory(try w.node.currentEntryWires().map { try NodeTrustHistoryEntryV2.decode($0) })
        let membership = try await recovery(w.fresh).resume(confirmed: true)
        XCTAssertEqual(try w.fresh.nodeAccounts.loadActiveMembership(), membership)
    }

    func testTheJournalHoldsNothingOfTheKey() async throws {
        let w = try await world()
        let scalars = try w.key.derivedScalarsForVectors()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
        for record in w.fresh.secrets.records.values {
            for secret in [scalars.signing, scalars.agreement] {
                XCTAssertNil(record.value.range(of: secret))
                XCTAssertNil(record.value.range(of: Data(AccountWireCodec.encodeBase64URL(secret).utf8)))
            }
            for word in Set(w.key.words) where word.count > 7 {
                XCTAssertFalse(String(decoding: record.value, as: UTF8.self).contains(" \(word) "))
            }
        }
    }

    func testAnUnknownKeyIsNotAccepted() async throws {
        let w = try await world()
        do {
            _ = try await recovery(w.fresh).recover(key: try RecoveryKey.generate(), origin: origin, label: "Phone")
            XCTFail("a stranger's key worked")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .keyNotAccepted) }
        XCTAssertNil(try w.fresh.nodeAccounts.loadActiveMembership())
    }

    func testAUsedKeyIsNotAcceptedTwice() async throws {
        let w = try await world()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
        let thief = try NodeAccountTestDevice(node: w.node, platform: .macos)
        do {
            _ = try await recovery(thief).recover(key: w.key, origin: origin, label: "Thief")
            XCTFail("a used key worked")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .keyNotAccepted) }
    }

    /// A chain whose add was never signed by this key is refused, even with the key's public half copied.
    func testForgedChainWithoutTheSelfSignatureIsRefused() async throws {
        let w = try await world()
        var forged = try XCTUnwrap(w.node.currentEntryWires()).map { $0 }
        // Rewrites the add's evidence self-signature to another key's.
        let add = try NodeTrustHistoryEntryV2.decode(forged[forged.count - 1])
        guard case .recoveryMember(let evidence)? = add.evidence else { return XCTFail("no add") }
        let other = try AccountDeviceIdentity.generate()
        let bad = try evidence.signed(other.signature(for: evidence.transcript))
        let wire = String(decoding: forged[forged.count - 1], as: UTF8.self).replacingOccurrences(of: AccountWireCodec.encodeBase64URL(evidence.selfSignature), with: AccountWireCodec.encodeBase64URL(bad.selfSignature))
        forged[forged.count - 1] = Data(wire.utf8)
        w.node.recoveryChainOverride = forged
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
            XCTFail("took a forged chain")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .untrusted) }
        XCTAssertNil(try w.fresh.nodeAccounts.loadPendingRecovery(), "nothing was sent")
    }

    func testAPageNotSignedByTheHeadsNodeIsRefused() async throws {
        let w = try await world()
        w.node.recoveryPageKey = P256.Signing.PrivateKey()
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
            XCTFail("took a page signed by another key")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .untrusted) }
    }

    func testAnotherHostedNodeIsRefused() async throws {
        let w = try await world()
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone", expectedNodeID: AccountDeviceID("70000000-0000-4000-8000-000000000099"))
            XCTFail("followed another Node")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .wrongNode) }
    }

    /// At ten devices of the key's person the user names one to drop; otherwise none goes.
    func testAtTheCapAsksWhichDeviceToDrop() async throws {
        let w = try await world()
        // Fills the person's ten devices through the Node's ordering, as admissions the owner signs.
        var phones: [AccountDeviceID] = []
        for index in 0 ..< 9 {
            let phone = try NodeAccountTestDevice(node: w.node, platform: .ios)
            phones.append(try await w.owner.admit(phone, label: "Phone \(index)"))
        }
        // After adding, the owner must add the key last; here it's already in the head.
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New")
            XCTFail("went over the cap")
        } catch NodeAccountRecovery.Failure.atDeviceLimit(let members) {
            XCTAssertTrue(Set(phones).isSubset(of: Set(members.map(\.id))))
            XCTAssertEqual(members.count, 10, "the person's devices can make room")
        }
        XCTAssertNil(try w.fresh.nodeAccounts.loadPendingRecovery())
        let membership = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New", dropping: [phones[0]])
        let head = try XCTUnwrap(try w.fresh.credentials.loadCurrentTrustHead(for: membership.accountID))
        XCTAssertFalse(head.members.contains { $0.deviceID == phones[0] })
        XCTAssertEqual(head.members.filter { $0.kind == "device" }.count, 10)
    }

    /// A chain that says no: a words-only device refuses one where a server added a device.
    func testWordsOnlyRecoveryRefusesAServerAddedDeviceOnAChainThatSaysNo() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await owner.genesis(noOperatorAdmission: true)
        let key = try RecoveryKey.generate()
        try await add(key, by: owner)
        try node.appendOrdered(try node.operatorAdmission(label: "Server added"))
        let fresh = try NodeAccountTestDevice(node: node, platform: .ios)
        do {
            _ = try await recovery(fresh).recover(key: key, origin: origin, label: "Phone")
            XCTFail("took a chain with a server-added device")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .untrusted) }
    }

    /// A chain with a Node-signed removal of a second device, and the key to read it with words alone.
    private func chainWithServerRemoval(noOperatorAdmission: Bool) async throws -> (node: FakeAccountNode, owner: NodeAccountTestDevice, key: RecoveryKey, removed: AccountDeviceID) {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await owner.genesis(noOperatorAdmission: noOperatorAdmission)
        let other = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.admit(other, label: "Other")
        _ = try await owner.sync().synchronize()
        let key = try RecoveryKey.generate()
        try await add(key, by: owner)
        let removed = try other.membership().deviceID
        try node.appendOrdered(try node.operatorRemoval(of: removed))
        return (node, owner, key, removed)
    }

    func testWordsOnlyRecoveryRefusesAServerRemovalOnAChainThatSaysNo() async throws {
        let w = try await chainWithServerRemoval(noOperatorAdmission: true)
        let fresh = try NodeAccountTestDevice(node: w.node, platform: .ios)
        do {
            _ = try await recovery(fresh).recover(key: w.key, origin: origin, label: "Phone")
            XCTFail("took a chain with a server removal")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .untrusted) }
    }

    func testAMemberRefusesAServerRemovalOnAChainThatSaysNo() async throws {
        let w = try await chainWithServerRemoval(noOperatorAdmission: true)
        do {
            _ = try await w.owner.sync().synchronize()
            XCTFail("a member took it")
        } catch { XCTAssertEqual(error as? NodeAccountTrustSync.Failure, .untrustedChain) }
        let head = try XCTUnwrap(try w.owner.credentials.loadCurrentTrustHead(for: w.owner.membership().accountID))
        XCTAssertNotNil(head.member(w.removed), "the device stays")
    }

    /// The same removal passes on a chain that allows the setup tool, so it's the chain's word that refuses it.
    func testAChainThatAllowsTheSetupToolTakesItsRemoval() async throws {
        let w = try await chainWithServerRemoval(noOperatorAdmission: false)
        let fresh = try NodeAccountTestDevice(node: w.node, platform: .ios)
        _ = try await recovery(fresh).recover(key: w.key, origin: origin, label: "Phone")
        _ = try await w.owner.sync().synchronize()
        let head = try XCTUnwrap(try w.owner.credentials.loadCurrentTrustHead(for: w.owner.membership().accountID))
        XCTAssertFalse(head.members.contains { $0.deviceID == w.removed })
    }

    /// A member refuses it too, and says the chain can't be trusted.
    func testAMemberRefusesAServerAddedDeviceOnAChainThatSaysNo() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await owner.genesis(noOperatorAdmission: true)
        try node.appendOrdered(try node.operatorAdmission(label: "Server added"))
        do {
            _ = try await owner.sync().synchronize()
            XCTFail("a member took it")
        } catch { XCTAssertEqual(error as? NodeAccountTrustSync.Failure, .untrustedChain) }
        let head = try XCTUnwrap(try owner.credentials.loadCurrentTrustHead(for: owner.membership().accountID))
        XCTAssertEqual(head.members.filter { $0.kind == "device" }.count, 1)
    }

    /// The same commit on a chain that allows it is taken.
    func testAMemberTakesAServerAddedDeviceOnAChainThatAllowsIt() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await owner.genesis(noOperatorAdmission: false)
        try node.appendOrdered(try node.operatorAdmission(label: "Server added"))
        _ = try await owner.sync().synchronize()
        let head = try XCTUnwrap(try owner.credentials.loadCurrentTrustHead(for: owner.membership().accountID))
        XCTAssertEqual(head.members.filter { $0.kind == "device" }.count, 2)
    }

    /// A kill after the install but before the notice used to lose it for good.
    func testANoticeSurvivesAKillBetweenInstallAndNotice() async throws {
        let w = try await world()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New")
        // The owner's device installs the chain and dies before anything derives from it.
        let owner = try w.owner.trust()
        try await owner.acceptHistory(try w.node.currentEntryWires().suffix(1).map { try NodeTrustHistoryEntryV2.decode($0) })
        XCTAssertEqual(try w.owner.nodeAccounts.activeNotices().count, 0)
        // The next run finds it, once, from what is installed.
        _ = try await w.owner.sync().synchronize()
        XCTAssertEqual(try w.owner.nodeAccounts.activeNotices().count, 1)
        _ = try await w.owner.sync().synchronize()
        XCTAssertEqual(try w.owner.nodeAccounts.activeNotices().count, 1)
    }

    /// A failed later page used to lose what page one installed: notices came from a local array.
    func testAFailedLaterPageKeepsTheNotice() async throws {
        let w = try await world()
        let behind = try NodeAccountTestDevice(node: w.node, platform: .ios)
        _ = try await w.owner.admit(behind, label: "Behind")
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New")
        // More than a page of later changes, none of which this device has seen.
        let trust = try w.fresh.trust()
        let sync = try w.fresh.sync()
        for _ in 0 ..< 16 {
            let key = try RecoveryKey.generate()
            let add = try await trust.makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true)
            _ = try await sync.submit(add)
            _ = try await sync.submit(try await trust.makeRemovalCandidate(key.deviceID))
        }
        w.node.failChainPagesAfter = 1
        do {
            _ = try await behind.sync().synchronize()
            XCTFail("the second page should fail")
        } catch {}
        XCTAssertTrue(try behind.nodeAccounts.activeNotices().contains { if case .addedByRecoveryKey = $0 { true } else { false } }, "page one held the use")
    }

    /// A device that joins later isn't told about what came before it.
    func testALaterDeviceIsNotToldOfTheOldUse() async throws {
        let w = try await world()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New")
        _ = try await w.owner.sync().synchronize()
        let later = try NodeAccountTestDevice(node: w.node, platform: .ios)
        _ = try await w.owner.admit(later, label: "Later")
        _ = try await later.sync().synchronize()
        XCTAssertEqual(try later.nodeAccounts.activeNotices().count, 0)
    }

    /// A thief recovers and adds their own key: the owner is told, and once the owner removes the
    /// thief's device, told that the key came from it.
    func testAThiefsKeyIsNoticedAndFlaggedAfterTheirDeviceIsRemoved() async throws {
        let w = try await world()
        let thief = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Thief")
        let theirKey = try RecoveryKey.generate()
        try await add(theirKey, by: w.fresh)
        _ = try await w.owner.sync().synchronize()
        let notices = try w.owner.nodeAccounts.activeNotices()
        XCTAssertTrue(notices.contains { if case .addedByRecoveryKey = $0 { true } else { false } })
        XCTAssertTrue(notices.contains { if case .recoveryKeyAdded(let key, let signer, _, _, _) = $0 { key == theirKey.deviceID && signer == thief.deviceID } else { false } }, "\(notices)")
        let accountID = try w.owner.membership().accountID
        XCTAssertEqual(try w.owner.credentials.loadRecoveryKeyStatus(for: accountID)?.madeByRemovedDevice, false)
        // The owner removes the thief. Their key stays in the head: that's what the warning is for.
        let removal = try await w.owner.trust().makeRemovalCandidate(thief.deviceID)
        _ = try await w.owner.sync().submit(removal)
        let status = try XCTUnwrap(try w.owner.credentials.loadRecoveryKeyStatus(for: accountID))
        XCTAssertEqual(status.deviceID, theirKey.deviceID)
        XCTAssertTrue(status.madeByRemovedDevice)
    }

    func testAKeySwappedByAMemberIsNoticed() async throws {
        let w = try await world()
        let other = try NodeAccountTestDevice(node: w.node, platform: .ios)
        _ = try await w.owner.admit(other, label: "Other")
        _ = try await w.owner.sync().synchronize()
        _ = try await other.sync().synchronize()
        // The other device removes the key and adds its own.
        let otherTrust = try other.trust()
        _ = try await other.sync().submit(try await otherTrust.makeRemovalCandidate(w.key.deviceID))
        try await add(try RecoveryKey.generate(), by: other)
        _ = try await w.owner.sync().synchronize()
        let notices = try w.owner.nodeAccounts.activeNotices()
        XCTAssertTrue(notices.contains { if case .recoveryKeyRemoved(let key, _, _, _, _) = $0 { key == w.key.deviceID } else { false } }, "\(notices)")
        XCTAssertTrue(notices.contains { if case .recoveryKeyAdded = $0 { true } else { false } }, "\(notices)")
        // Its own changes tell the device that made them nothing.
        _ = try await other.sync().synchronize()
        XCTAssertEqual(try other.nodeAccounts.activeNotices().count, 0)
    }

    /// When a key was saved is when this device saw it, never a date the signer chose.
    func testAKeysDateIsWhenThisDeviceSawIt() async throws {
        let w = try await world()
        let at = Date(timeIntervalSince1970: 2_000_000_000)
        let sync = try w.owner.sync(now: { at })
        _ = try await sync.publishNotices()
        let accountID = try w.owner.membership().accountID
        XCTAssertEqual(try w.owner.credentials.loadRecoveryKeyStatus(for: accountID)?.deviceID, w.key.deviceID)
        XCTAssertEqual(try w.owner.nodeAccounts.activeRecoveryKeySeen(w.key.deviceID), at)
    }

    /// The notice carries this device's accept time, not the finder's.
    func testANoticesDateIsWhenThisDeviceAcceptedIt() async throws {
        let w = try await world()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Finder's label")
        let at = Date(timeIntervalSince1970: 2_000_000_000)
        _ = try await w.owner.sync(now: { at }).synchronize()
        guard case .addedByRecoveryKey(_, _, _, _, let date)? = try w.owner.nodeAccounts.activeNotices().first else { return XCTFail("no notice") }
        XCTAssertEqual(date, at)
    }

    /// A restored Node refuses a key until a member's sync confirms its head.
    func testARestoredNodeWaitsForAMembersSync() async throws {
        let w = try await world()
        w.node.recoveryHold = true
        do {
            _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
            XCTFail("a restored Node took a key")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .keyNotAccepted) }
        _ = try await w.owner.sync().synchronize()
        XCTAssertFalse(w.node.recoveryHold)
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Phone")
    }

    func testUseShowsANoticeOnceOnOtherDevices() async throws {
        let w = try await world()
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Olha's iPhone")
        let sync = try w.owner.sync()
        guard case .advanced(_, let notices) = try await sync.synchronize() else { return XCTFail("the owner saw nothing") }
        XCTAssertEqual(notices.count, 1)
        XCTAssertEqual(try w.owner.nodeAccounts.activeNotices().count, 1)
        // Not again on the next sync, and not on the new device itself.
        guard case .current = try await sync.synchronize() else { return XCTFail("the second sync moved") }
        XCTAssertEqual(try w.owner.nodeAccounts.activeNotices().count, 1)
        XCTAssertEqual(try w.fresh.nodeAccounts.activeNotices().count, 0)
    }

    func testNoticeNamesDeviceAndDate() async throws {
        let w = try await world()
        let membership = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "Olha's iPhone")
        _ = try await w.owner.sync().synchronize()
        guard case .addedByRecoveryKey(let device, let platform, let label, _, let date)? = try w.owner.nodeAccounts.activeNotices().first else { return XCTFail("no notice") }
        XCTAssertEqual(device, membership.deviceID)
        XCTAssertEqual(platform, "ios")
        XCTAssertEqual(label, "Olha's iPhone")
        XCTAssertLessThan(abs(date.timeIntervalSinceNow), 60)
    }

    func testADeviceRemovedAtTheCapDropsItsSessionAsARemoval() async throws {
        let w = try await world()
        let ownerID = try w.owner.membership().deviceID
        var lost = try NodeAccountTestDevice(node: w.node, platform: .ios)
        var lostID = try await w.owner.admit(lost, label: "Lost phone")
        for index in 0 ..< 8 {
            lost = try NodeAccountTestDevice(node: w.node, platform: .ios)
            lostID = try await w.owner.admit(lost, label: "Phone \(index)")
        }
        _ = try await recovery(w.fresh).recover(key: w.key, origin: origin, label: "New", dropping: [lostID])
        guard case .removed = try await lost.sync().synchronize() else { return XCTFail("the dropped device isn't removed") }
        guard case .advanced = try await w.owner.sync().synchronize() else { return XCTFail("the owner saw nothing") }
        XCTAssertEqual(try w.owner.membership().deviceID, ownerID)
    }

    func testChainThroughANodeMoveIsAccepted() throws {
        throw XCTSkip("Needs P2-7's node-move commit: this device's checks don't name the head's Node at the add, so nothing here closes it off.")
    }
}
