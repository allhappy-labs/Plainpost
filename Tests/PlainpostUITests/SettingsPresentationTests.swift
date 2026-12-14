import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostAccounts
@testable import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI
#if os(macOS)
import AppKit
import SwiftUI
#else
import UIKit
#endif

@MainActor
final class SettingsPresentationTests: XCTestCase {
    private typealias Device = PlainpostNodeAccountState.Device

    @MainActor
    func testDeviceNamesPreferTheLabelThenAReadablePlatform() {
        XCTAssertEqual(TrustedDevicePresentation.name(Device(id: "d", platform: "macos", label: "Ada's Mac", isThisDevice: false)), "Ada's Mac")
        XCTAssertEqual(TrustedDevicePresentation.name(Device(id: "d", platform: "macos", label: nil, isThisDevice: true)), "This Mac")
        XCTAssertEqual(TrustedDevicePresentation.name(Device(id: "d", platform: "macos", label: nil, isThisDevice: false)), "Mac")
        XCTAssertEqual(TrustedDevicePresentation.name(Device(id: "d", platform: "ios", label: "", isThisDevice: false)), "iPhone or iPad")
        XCTAssertEqual(TrustedDevicePresentation.symbol(Device(id: "d", platform: "macos", label: nil, isThisDevice: false)), "desktopcomputer")
        XCTAssertEqual(TrustedDevicePresentation.symbol(Device(id: "d", platform: "ios", label: nil, isThisDevice: false)), "iphone")
    }

    // The tag says which device is this one only when a custom name hid that.
    @MainActor
    func testDeviceRowTagMarksOnlyARenamedCurrentDevice() {
        XCTAssertEqual(TrustedDevicePresentation.tag(Device(id: "d", platform: "macos", label: "Work Mac", isThisDevice: true)), "This Mac")
        #if os(macOS)
        XCTAssertEqual(TrustedDevicePresentation.tag(Device(id: "d", platform: "ios", label: "Ada's phone", isThisDevice: true)), "This iPhone or iPad", "the Mac can't tell which")
        #else
        XCTAssertEqual(TrustedDevicePresentation.tag(Device(id: "d", platform: "ios", label: "Ada's phone", isThisDevice: true)), UIDevice.current.userInterfaceIdiom == .pad ? "This iPad" : "This iPhone")
        #endif
        XCTAssertNil(TrustedDevicePresentation.tag(Device(id: "d", platform: "macos", label: nil, isThisDevice: true)), "the name already says This Mac")
        XCTAssertNil(TrustedDevicePresentation.tag(Device(id: "d", platform: "macos", label: "", isThisDevice: true)))
        XCTAssertNil(TrustedDevicePresentation.tag(Device(id: "d", platform: "macos", label: "Work Mac", isThisDevice: false)))
    }

    // Issue 4: each device says when the Node last heard from it; one not heard from for 14
    // days or more says so, and an iPhone or iPad also says why Remove helps. The days count in
    // UTC, as the Node's day does. Unknown (an older Node) and this device keep "Active".
    func testDeviceActivitySaysWhenTheNodeLastHeardFromIt() {
        let now = ISO8601DateFormatter().date(from: "2026-11-18T00:30:00Z")!
        func activity(_ day: String?, platform: String = "ios", isThisDevice: Bool = false) -> TrustedDevicePresentation.Activity {
            TrustedDevicePresentation.activity(Device(id: "d", platform: platform, label: nil, isThisDevice: isThisDevice, lastSeenDay: day), now: now)
        }
        XCTAssertEqual(activity(nil), .init(status: "Active", isStale: false, hint: nil), "an older Node: no hint, never \"not seen\"")
        XCTAssertEqual(activity("2026-10-01", isThisDevice: true), .init(status: "Active", isStale: false, hint: nil), "this device is never stale")
        XCTAssertEqual(activity("2026-11-18").status, "Last seen today")
        XCTAssertEqual(activity("2026-11-19").status, "Last seen today", "a clock behind the Node's")
        XCTAssertEqual(activity("2026-11-17").status, "Last seen yesterday")
        XCTAssertEqual(activity("2026-11-05"), .init(status: "Last seen 13 days ago", isStale: false, hint: nil))
        XCTAssertEqual(activity("2026-11-04"), .init(status: "Not seen for 14 days", isStale: true, hint: "Removing it stops notifications to it."))
        XCTAssertEqual(activity("2026-10-26"), .init(status: "Not seen for 23 days", isStale: true, hint: "Removing it stops notifications to it."))
        XCTAssertEqual(activity("2026-10-26", platform: "macos"), .init(status: "Not seen for 23 days", isStale: true, hint: nil), "a Mac gets no notifications")
        XCTAssertEqual(activity("2026-1-26"), .init(status: "Active", isStale: false, hint: nil), "a day that doesn't read")
        XCTAssertEqual(TrustedDevicePresentation.staleAfterDays, 14)
    }

    func testRelativeDatesHaveNoRawValues() throws {
        let now = ISO8601DateFormatter().date(from: "2026-10-02T12:00:00Z")!
        let relative = try XCTUnwrap(SyncNodeStatusText.relative("2026-10-02T10:00:00Z", now: now))
        XCTAssertFalse(relative.contains("2026"))
        XCTAssertNotNil(SyncNodeStatusText.relative("2026-10-02T10:00:00.250Z", now: now), "fractional seconds parse too")
        XCTAssertNil(SyncNodeStatusText.relative("not a date", now: now))
        XCTAssertNil(SyncNodeStatusText.relative(nil, now: now))
    }

    func testNodeAccountFooterExplainsWhoSignsIn() {
        XCTAssertEqual(NodeAccountSettingsPage.footer(.ready), "Your own server signs in to this account and keeps it synced.")
        XCTAssertEqual(
            NodeAccountSettingsPage.footer(.authenticationRequired),
            "Your own server can’t sign in to this account, so it isn’t syncing. Check that the account still works with your mail provider."
        )
        XCTAssertEqual(NodeAccountSettingsPage.status(.authenticationRequired), "Needs sign-in")
        XCTAssertEqual(NodeAccountSettingsPage.footer(.unknown), SyncNodeAccountHealth.problem.detail)
    }

    // Values match what the runtime publishes (`PlainpostAppRuntime.makeNodeSettingsViewModel`
    // and the Node's status diagnostics): reachability "reachable", lag "<seconds>s", and
    // "Unavailable"/"unknown" when the status can't be read.
    func testSyncNodeConnectionSummary() {
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "0s"), "Connected")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "899s"), "Connected")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "unknown"), "Connected")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "Unavailable", syncLag: "Unavailable"), "Needs attention")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "unreachable", syncLag: "0s"), "Needs attention")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "2700s"), "Sync delayed")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "15m"), "Sync delayed")
        XCTAssertEqual(SyncNodeStatusText.connection(reachability: "reachable", syncLag: "2h"), "Sync delayed")
    }

    // Fails closed: anything but an explicit "reachable" needs attention.
    func testSyncNodeConnectionFailsClosed() {
        for placeholder in ["unknown", "Unknown", "Unavailable", "", "managed"] {
            XCTAssertEqual(SyncNodeStatusText.connection(reachability: placeholder, syncLag: "0s"), "Needs attention", placeholder)
        }
    }

    @MainActor
    func testSyncNodeStatusIsUnknownUntilTheFirstRead() {
        let placeholder = SyncNodeSettingsViewModel()
        XCTAssertFalse(placeholder.hasStatus, "the empty snapshot is a placeholder, not health")
        placeholder.update(SyncNodeSettingsSnapshot(
            version: "1", reachability: "reachable", syncLag: "0s", storage: "unavailable", provider: "x",
            mailboxAssignments: [], backup: "unknown", endpoint: "unknown", updateStatus: "unknown"
        ))
        XCTAssertTrue(placeholder.hasStatus)
    }

    @MainActor
    func testLastBackupDateComesOnlyFromAVerifiedBackup() async {
        let client = ScriptedOperationsClient()
        let model = SyncNodeSettingsViewModel(
            operationsController: SyncNodeOperationsController(client: client, authenticator: NoopLocalApprovalAuthenticator())
        )
        client.next = SyncNodeStatus(state: "uncertain", version: "1", reachability: "reachable", syncLag: "0s", storage: "s", providerIdentity: nil, assignments: [], backup: "uncertain", endpoint: "e", updateStatus: "blocked", completedAt: "2026-10-02T10:00:00Z")
        await model.runBackup()
        XCTAssertNil(model.lastVerifiedBackupAt, "an unverified backup has no date")

        client.next = SyncNodeStatus(state: "verified", version: "1", reachability: "reachable", syncLag: "0s", storage: "s", providerIdentity: nil, assignments: [], backup: "verified", endpoint: "e", updateStatus: "ready", completedAt: "2026-10-02T11:00:00Z")
        await model.runBackup()
        XCTAssertEqual(model.lastVerifiedBackupAt, "2026-10-02T11:00:00Z")
    }

    func testSyncNodeStorageAndBackupHaveNoRawValues() {
        let storage = SyncNodeStatusText.storage("1500000000/10000000000 bytes")
        XCTAssertFalse(storage.contains("bytes"), storage)
        XCTAssertFalse(storage.contains("/"), storage)
        XCTAssertEqual(storage, "1.5 GB of 10 GB", "the copy's decimal point, whatever the region")
        XCTAssertTrue(SyncNodeStatusText.storage("1500000000/10000000000 bytes", locale: Locale(identifier: "de_DE")).hasPrefix("1,5"))
        XCTAssertEqual(SyncNodeStatusText.storage("unavailable"), "Unknown")
        XCTAssertEqual(SyncNodeStatusText.storage("Unknown"), "Unknown")
        XCTAssertEqual(SyncNodeStatusText.backup("verified"), "Verified")
        XCTAssertEqual(SyncNodeStatusText.backup("uncertain"), "Not verified")
        XCTAssertEqual(SyncNodeStatusText.backup("unknown"), "Unknown")
        XCTAssertEqual(SyncNodeStatusText.backup("Unavailable"), "Unknown")
    }
}

#if os(macOS)
/// Add Account in Sync Node mode and the account pages, hosted in a native window and read
/// through accessibility.
@MainActor
final class AccountSettingsPageTests: XCTestCase {
    /// The device-wide runtime can move any Direct account to a Sync Node: every account page
    /// offers it, for that page's own account.
    func testUseSyncNodeIsOfferedOnEachAccountsPageForThatAccount() async throws {
        var attached: [AccountID] = []
        var settingsHost = PlainpostSettingsHost()
        settingsHost.useSyncNodeForAccount = { attached.append($0) }
        let page = AccountID("acc_preview")
        let host = AcceptanceHost(
            AccountSettingsPage(accountID: page, viewModel: .connectedPreview())
                .plainpostSettingsHost(settingsHost),
            size: NSSize(width: 820, height: 900)
        )
        defer { host.close() }
        let loaded = await host.waitFor { elements in
            elements.flatMap(HostedAX.texts).contains { $0.hasPrefix("Keep on this device") }
        }
        XCTAssertTrue(loaded, host.axDump().joined(separator: "\n"))
        try await host.press(label: "Sync this account with Plainpost Sync")
        XCTAssertEqual(attached, [page])
    }

    /// Server Settings sits in an "Advanced" section at the bottom of the account page, after
    /// Sync and right above Remove Account (spec §6.2).
    func testAccountServerSettingsUnderAdvanced() async throws {
        let host = AcceptanceHost(
            AccountSettingsPage(accountID: AccountID("acc_preview"), viewModel: .connectedPreview())
                .plainpostSettingsHost(PlainpostSettingsHost()),
            size: NSSize(width: 820, height: 1400)
        )
        defer { host.close() }
        let loaded = await host.waitFor { elements in
            elements.contains { HostedAX.identifier($0) == "settings.account.serverSettings" }
        }
        XCTAssertTrue(loaded, host.axDump().joined(separator: "\n"))
        let headerElement = try XCTUnwrap(host.elements().first { HostedAX.texts($0).contains("Advanced") })
        let header = try XCTUnwrap(HostedAX.frame(headerElement))
        let server = try host.frame(identifier: "settings.account.serverSettings")
        let folders = try host.frame(identifier: "settings.account.folders")
        // Accessibility frames are in screen coordinates, so y grows upwards.
        XCTAssertGreaterThan(folders.minY, header.minY, "Advanced comes after Sync")
        XCTAssertGreaterThan(header.minY, server.minY, "Server Settings sits under the Advanced header")
        XCTAssertEqual(host.allTexts().filter { $0 == "Advanced" }.count, 1, host.allTexts().description)
    }

    /// Advanced (was Troubleshooting) opens Agent Approvals and AI Index Status in a mail window.
    func testAdvancedLinksApprovalsAndAIIndex() async throws {
        var opened: [PlainpostDestination] = []
        let host = AcceptanceHost(
            AdvancedSettingsPage(
                auditLog: .preview(), maintenance: .preview(), accountSetup: .preview()
            )
            .environment(\.openMailDestination, { opened.append($0) }),
            size: NSSize(width: 820, height: 1600)
        )
        defer { host.close() }
        let found = await host.waitFor { elements in
            ["settings.advanced.approvals", "settings.advanced.aiIndex"].allSatisfy { id in
                elements.contains { HostedAX.identifier($0) == id }
            }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        try await host.press(identifier: "settings.advanced.approvals")
        try await host.press(identifier: "settings.advanced.aiIndex")
        XCTAssertEqual(opened, [.approvalQueue, .aiIndexStatus])
    }

    // Mac has no provider re-sign-in for Node accounts, so the page explains instead of
    // offering a dead-end button.
    func testMacNodeAccountNeedingSignInExplainsWithoutADeadEndButton() async throws {
        let account = NodeMailAccount(
            logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32))!,
            providerIdentity: "ada@example.com", providerKind: "generic", isPrimary: true,
            state: .authenticationRequired, mailboxes: []
        )
        let host = AcceptanceHost(NodeAccountSettingsPage(account: account), size: NSSize(width: 700, height: 400))
        defer { host.close() }
        let shows = await host.waitFor { elements in
            elements.flatMap(HostedAX.texts).contains(SyncNodeAccountHealth.needsSignIn.detail)
        }
        XCTAssertTrue(shows, host.axDump().joined(separator: "\n"))
        XCTAssertFalse(host.allTexts().contains { $0.hasPrefix("Reconnect…") })
    }
}
#endif

private struct FixedSetupRouteDetector: ProviderDetecting {
    let route: MailSetupRoute
    func route(for email: EmailAddress) async -> MailSetupRoute { route }
}

private final class ScriptedOperationsClient: SyncNodeOperationsClient, @unchecked Sendable {
    var next: SyncNodeStatus?
    func status() async throws -> SyncNodeStatus { try XCTUnwrap(next) }
    func backup() async throws -> SyncNodeStatus { try XCTUnwrap(next) }
}
