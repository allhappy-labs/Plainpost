import Foundation
import PlainpostAccounts
import PlainpostCore
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// The apps' reader of the shared provider detection vectors (Protocol/autoconfig-v1, detection.json), on macOS and
/// the iOS simulator. Detection runs in the Go core (`core/provider/autoconfig`), so each case goes through the C
/// archive: `DebugDetectProviderScripted` runs `DetectProvider` against the case's scripted DNS and HTTP world (its
/// abstract seconds 150 ms each), and the answer is checked twice: the ABI profile as it crossed, and the
/// `MailSetupRoute` that `CoreProviderDetector` makes of it, turned back into the profile's shape. Nothing reaches
/// the network.
///
/// xml-parse.json has no Swift reader: the apps no longer parse autoconfig files (the Go reader is
/// `core/provider/autoconfig/vector_test.go`).
final class AutoconfigVectorTests: XCTestCase {
    /// `autoconfig.Profile`'s JSON: what the route says, in the Go core's shape.
    private struct Profile: Codable, Equatable {
        var route: String
        var provider: String?
        var workspace: Bool?
        var business: Bool?
        var asksForICloudAddress: Bool?
        var providerName: String?
        var settings: MailServerSettings
        var sentMailbox: String?

        var withoutFalseFlags: Profile {
            var profile = self
            if profile.workspace == false { profile.workspace = nil }
            if profile.business == false { profile.business = nil }
            if profile.asksForICloudAddress == false { profile.asksForICloudAddress = nil }
            return profile
        }
    }

    private struct DetectionExpect: Decodable {
        let found: Bool
        let profile: Profile
        let dnsQueries: [String]?
        let httpRequests: [String]?
    }

    private struct Email: Decodable { let email: String }

    private struct VectorFailure: Error, CustomStringConvertible { let description: String }

    func testVectorAutoconfigDetection() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("autoconfig-vectors-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        // The Mac app's role: a reader core detects too.
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader, debugHooks: true))
        defer { core.close() }

        var results: [String: (CoreAPIV1.DebugDetectProviderScriptedResult, String)] = [:]
        try await withThrowingTaskGroup(of: (String, CoreAPIV1.DebugDetectProviderScriptedResult, String).self) { group in
            for vector in try ProtocolVectors.runnableCases(family: "autoconfig-v1", file: "detection.json") {
                let input = String(decoding: try vector.input.data(), as: UTF8.self)
                let email = try vector.decodeInput(Email.self).email
                group.addTask {
                    (vector.id, try await core.debugDetectProviderScripted(caseJSON: input), email)
                }
            }
            for try await (id, result, email) in group { results[id] = (result, email) }
        }

        let run = try ProtocolVectors.forEachCase(family: "autoconfig-v1", file: "detection.json") { vector in
            let expect = try vector.decodeExpect(DetectionExpect.self)
            guard let (result, email) = results[vector.id] else { throw VectorFailure(description: "no result") }
            try vector.expectEqual(result.found, expect.found, "found")
            let crossed = try JSONDecoder().decode(Profile.self, from: JSONEncoder().encode(result.profile))
            // The ABI leaves a false flag out, where the vectors may spell it.
            try vector.expectEqual(crossed.withoutFalseFlags, expect.profile.withoutFalseFlags, "profile across the ABI")
            let route = CoreProviderDetector.route(
                CoreAPIV1.DetectProviderResult(found: result.found, profile: result.profile), email: EmailAddress(email))
            let (found, mapped) = try Self.profile(route)
            try vector.expectEqual(found, expect.found, "found, from the route")
            try vector.expectEqual(mapped, expect.profile, "profile, from the route")
            if let queries = expect.dnsQueries { try vector.expectEqual(result.dnsQueries, queries, "dns queries") }
            if let requests = expect.httpRequests { try vector.expectEqual(result.httpRequests, requests, "http requests") }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 59, skipped: 0, pendingIDs: []))
    }

    /// The route in the Go core's Profile shape; found is false for the Server settings guess.
    private static func profile(_ route: MailSetupRoute) throws -> (Bool, Profile) {
        func catalog(_ route: String, _ profile: MailProviderProfile) -> Profile {
            Profile(route: route, provider: profile.kind.rawValue, settings: settings(profile), sentMailbox: profile.sentMailbox)
        }
        switch route {
        case let .google(workspace):
            var profile = catalog("google", .gmail)
            profile.workspace = workspace
            return (true, profile)
        case let .microsoft(business):
            var profile = catalog("microsoft", .microsoft)
            profile.business = business
            return (true, profile)
        case let .appPassword(guide):
            var profile = catalog("appPassword", guide.profile)
            profile.asksForICloudAddress = guide.asksForICloudAddress
            profile.providerName = guide.providerName
            return (true, profile)
        case let .password(settings, providerName):
            return (true, Profile(route: "password", providerName: providerName, settings: settings))
        case let .serverSettings(prefill, note):
            guard let note else { return (false, Profile(route: "serverSettings", settings: prefill)) }
            guard note == MailProviderCatalog.protonBridgeNote else {
                throw VectorFailure(description: "a Server settings note that isn't Proton's: \(note)")
            }
            return (true, Profile(route: "serverSettings", provider: "proton", settings: prefill))
        }
    }

    /// A catalog profile's servers; the port says the security (993 and 465 are implicit TLS, 587 STARTTLS).
    private static func settings(_ profile: MailProviderProfile) -> MailServerSettings {
        func security(_ port: Int) -> MailSocketSecurity { port == 587 || port == 143 ? .startTLS : .ssl }
        return MailServerSettings(
            imap: MailServerEndpoint(host: profile.imapHost, port: Int(profile.imapPort), security: security(Int(profile.imapPort))),
            smtp: MailServerEndpoint(host: profile.smtpHost, port: profile.smtpPort, security: security(profile.smtpPort)),
            username: .emailAddress
        )
    }
}
