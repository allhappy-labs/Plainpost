import Foundation
@testable import PlainpostAI
import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/model-gateway-v1: usage.json through `ModelTokenUsage.parse` (whole replies)
/// and `ModelUsageStreamReader` (streamed lines), provider-policy.json through
/// `ProviderPolicy.decide`. The Go side is pending until the Central model proxy exists.
final class ModelGatewayVectorTests: XCTestCase {
    private struct UsageInput: Decodable {
        let vendor: String
        let response: ProtocolJSON?
        let stream: [String]?
    }

    private struct UsageExpect: Decodable {
        let usage: ModelTokenUsage?
    }

    private struct PolicyInput: Decodable {
        struct Policy: Decodable {
            let allowedProviders: [String]?
            let mailContentProviders: [String]?
            let plainpostOnly: Bool
        }

        struct Call: Decodable {
            let feature: ModelFeature
            let dataClass: ModelDataClass
            let actor: ModelCallActor.Kind
            let priority: ModelPriority
        }

        struct Provider: Decodable {
            let id: String
            let runsLocally: Bool
        }

        let policy: Policy
        let call: Call
        let provider: Provider
    }

    private struct PolicyExpect: Decodable {
        let verdict: String
        let reason: ModelRouteRefusal.Reason?
    }

    private struct Unsupported: Error, CustomStringConvertible {
        let description: String
    }

    func testVectorUsage() throws {
        let run = try ProtocolVectors.forEachCase(family: "model-gateway-v1", file: "usage.json") { vector in
            let input = try vector.decodeInput(UsageInput.self)
            guard let vendor = RemoteAIVendor(providerID: input.vendor) else {
                throw Unsupported(description: "unknown vendor \(input.vendor)")
            }
            let expect = try vector.decodeExpect(UsageExpect.self)
            let usage: ModelTokenUsage?
            if let response = input.response {
                usage = ModelTokenUsage.parse(vendor: vendor, data: try response.data())
            } else if let stream = input.stream {
                var reader = ModelUsageStreamReader(vendor: vendor)
                for line in stream { reader.consume(line: line) }
                usage = reader.usage
            } else {
                throw Unsupported(description: "a case needs a response or a stream")
            }
            try vector.expectEqual(usage, expect.usage, "usage")
        }
        // Cases a fixture marks pending for Swift (`plainpost-vendor`, `server-tool-metering`) are skipped,
        // as in the other vector readers; Protocol/README.md "pending".
        XCTAssertGreaterThan(run.ran, 0)
        if run.skipped > 0 { print("model-gateway-v1: \(run.ran) case(s) run, \(run.skipped) pending skipped \(run.pendingIDs)") }
    }

    func testVectorProviderPolicy() throws {
        let run = try ProtocolVectors.forEachCase(family: "model-gateway-v1", file: "provider-policy.json") { vector in
            let input = try vector.decodeInput(PolicyInput.self)
            let expect = try vector.decodeExpect(PolicyExpect.self)
            let policy = ProviderPolicy(
                allowedProviders: input.policy.allowedProviders.map(Set.init),
                mailContentProviders: input.policy.mailContentProviders.map(Set.init),
                plainpostOnly: input.policy.plainpostOnly
            )
            let call = ModelCall(feature: input.call.feature, dataClass: input.call.dataClass,
                                 actor: ModelCallActor(kind: input.call.actor), priority: input.call.priority)
            let verdict = policy.decide(call, provider: ModelProviderRef(id: input.provider.id, runsLocally: input.provider.runsLocally))
            let wanted: ProviderPolicy.Verdict
            switch (expect.verdict, expect.reason) {
            case ("allow", nil): wanted = .allow
            case let ("deny", reason?): wanted = .deny(reason)
            default: throw Unsupported(description: "verdict \(expect.verdict) with reason \(String(describing: expect.reason))")
            }
            try vector.expectEqual(verdict, wanted, "verdict")
        }
        // Cases a fixture marks pending for Swift (`plainpost-vendor`, `server-tool-metering`) are skipped,
        // as in the other vector readers; Protocol/README.md "pending".
        XCTAssertGreaterThan(run.ran, 0)
        if run.skipped > 0 { print("model-gateway-v1: \(run.ran) case(s) run, \(run.skipped) pending skipped \(run.pendingIDs)") }
    }
}
