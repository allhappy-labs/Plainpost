import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore

final class MCPToolRegistryTests: XCTestCase {
    func testRegistryIncludesSafeMailAndSendRequestTools() {
        let toolNames = Set(MCPToolRegistry.default.tools.map(\.name))

        XCTAssertTrue(toolNames.contains("email.search"))
        XCTAssertTrue(toolNames.contains("email.read"))
        XCTAssertFalse(toolNames.contains { $0.hasPrefix("email.ai.") })
        XCTAssertTrue(toolNames.contains("mail.archive"))
        XCTAssertTrue(toolNames.contains("mail.trash"))
        XCTAssertTrue(toolNames.contains("email.create_draft"))
        XCTAssertTrue(toolNames.contains("email.sync_draft"))
        XCTAssertTrue(toolNames.contains("email.request_send"))
        XCTAssertTrue(toolNames.contains("email.send_status"))
        XCTAssertTrue(toolNames.contains("email.cancel_send_request"))
    }

    func testRegistryExcludesDirectSendAndApprovalTools() {
        let toolNames = Set(MCPToolRegistry.default.tools.map(\.name))

        XCTAssertFalse(toolNames.contains("email.send_now"))
        XCTAssertFalse(toolNames.contains("email.approve_send"))
        XCTAssertFalse(toolNames.contains("email.smtp_send"))
    }

    func testEveryToolHasDescriptionAndInputSchema() {
        for tool in MCPToolRegistry.default.tools {
            XCTAssertFalse(tool.description.isEmpty, "\(tool.name) is missing a description")
            XCTAssertEqual(
                tool.inputSchema.objectValue?["type"],
                .string("object"),
                "\(tool.name) must expose an object schema"
            )
        }
    }

    /// The mail-changing tools are the action contract's (agent-actions slice 7): one per catalogue entry the core
    /// executes that changes messages, named by its contract ID, with no typed `email.*` twin left.
    func testTheMailChangeToolsAreTheCataloguesActions() {
        let expected = MailActionsV1.catalog
            .filter { $0.effect == .core && $0.capability != .read && $0.targets.kind == .messages }
            .map(\.id)
        XCTAssertEqual(MCPToolRegistry.actionTools().map(\.name), expected)
        XCTAssertEqual(MCPToolRegistry.actionToolNames, Set(expected))
        XCTAssertTrue(expected.allSatisfy { MCPActionToolWords.of($0) != nil }, "every action the core executes has MCP words")
        let names = Set(MCPToolRegistry.default.tools.map(\.name))
        XCTAssertTrue(names.isSuperset(of: expected))
        for retired in ["email.archive", "email.delete", "email.mark_seen", "email.add_label", "email.remove_label", "email.smart_inbox_batch", "mail.erase"] {
            XCTAssertFalse(names.contains(retired), retired)
        }
    }

    /// Each action tool's schema is the action's (`Protocol/mail-actions-v1/mail-actions.schema.json`): the same
    /// members, the same required ones, the same bounds, and no `permanent` (agents never erase, issue #19).
    func testEachActionToolsSchemaIsTheActionsSchema() throws {
        let url = ProtocolVectors.protocolDirectory.appendingPathComponent("mail-actions-v1/mail-actions.schema.json")
        let schema = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any])
        let defs = try XCTUnwrap(schema["$defs"] as? [String: Any])
        func resolved(_ property: [String: Any]) throws -> [String: Any] {
            guard let ref = property["$ref"] as? String else { return property }
            return try XCTUnwrap(defs[String(ref.dropFirst("#/$defs/".count))] as? [String: Any], ref)
        }
        for tool in MCPToolRegistry.actionTools() {
            let def = try XCTUnwrap(defs.values.compactMap { $0 as? [String: Any] }.first {
                (($0["x-plainpost-action"] as? [String: Any]) != nil) && (($0["properties"] as? [String: Any])?["kind"] as? [String: Any])?["const"] as? String == tool.name
            }, tool.name)
            let properties = try XCTUnwrap(def["properties"] as? [String: Any]).filter { $0.key != "kind" }
            let ours = try XCTUnwrap(tool.inputSchema.objectValue)
            let ourProperties = try XCTUnwrap(ours["properties"]?.objectValue)
            XCTAssertEqual(Set(ourProperties.keys), Set(properties.keys), tool.name)
            XCTAssertEqual(ours["required"], .array(((def["required"] as? [String]) ?? []).filter { $0 != "kind" }.map(MCPJSONValue.string)), tool.name)
            XCTAssertEqual(ours["additionalProperties"], .boolean(false), tool.name)
            for (name, value) in properties {
                let theirs = try resolved(try XCTUnwrap(value as? [String: Any]))
                let mine = try XCTUnwrap(ourProperties[name]?.objectValue, name)
                for bound in ["type", "minItems", "maxItems", "uniqueItems", "minLength", "maxLength"] where theirs[bound] != nil {
                    XCTAssertEqual(mine[bound]?.jsonObject as? NSObject, theirs[bound] as? NSObject, "\(tool.name).\(name).\(bound)")
                }
                if let items = theirs["items"] as? [String: Any] {
                    let theirItems = try resolved(items)
                    let myItems = try XCTUnwrap(mine["items"]?.objectValue)
                    for bound in ["type", "minLength", "maxLength"] where theirItems[bound] != nil {
                        XCTAssertEqual(myItems[bound]?.jsonObject as? NSObject, theirItems[bound] as? NSObject, "\(tool.name).\(name).items.\(bound)")
                    }
                }
            }
            XCTAssertNil(ourProperties["permanent"])
            XCTAssertFalse(tool.annotations.readOnlyHint, tool.name)
            XCTAssertFalse(tool.annotations.destructiveHint, "\(tool.name): a change is undone in Plainpost, never an erase")
        }
        let trash = try XCTUnwrap(MCPToolRegistry.actionTools().first { $0.name == "mail.trash" })
        XCTAssertTrue(trash.description.contains("never erases"))
    }

    func testEmailSearchSchemaIsBoundedAndAgentGuidanceIsComplete() throws {
        let tool = try XCTUnwrap(MCPToolRegistry.default.tools.first { $0.name == "email.search" })
        let schema = try XCTUnwrap(tool.inputSchema.objectValue)
        let properties = try XCTUnwrap(schema["properties"]?.objectValue)
        let query = try XCTUnwrap(properties["query"]?.objectValue)
        let mode = try XCTUnwrap(properties["mode"]?.objectValue)
        let accounts = try XCTUnwrap(properties["account_ids"]?.objectValue)
        let mailboxes = try XCTUnwrap(properties["mailbox_ids"]?.objectValue)
        let limit = try XCTUnwrap(properties["limit"]?.objectValue)
        let cursor = try XCTUnwrap(properties["cursor"]?.objectValue)
        guard case .array(let alternatives) = schema["anyOf"] else {
            XCTFail("email.search must express query-or-scope alternatives")
            return
        }

        XCTAssertEqual(schema["type"], .string("object"))
        XCTAssertEqual(schema["additionalProperties"], .boolean(false))
        XCTAssertNil(schema["required"])
        XCTAssertEqual(alternatives.count, 3)
        XCTAssertEqual(
            alternatives.compactMap { $0.objectValue?["required"] },
            [
                .array([.string("query")]),
                .array([.string("account_ids")]),
                .array([.string("mailbox_ids")]),
            ]
        )
        XCTAssertEqual(query["maxLength"], .integer(MailSearchQueryBounds.maximumQueryCharacters))
        XCTAssertNil(query["pattern"])
        XCTAssertEqual(
            alternatives[0].objectValue?["properties"]?.objectValue?["query"]?.objectValue?["pattern"],
            .string(#"\S"#)
        )
        XCTAssertEqual(
            alternatives[1].objectValue?["properties"]?.objectValue?["account_ids"]?.objectValue?["minItems"],
            .integer(1)
        )
        XCTAssertEqual(
            alternatives[2].objectValue?["properties"]?.objectValue?["mailbox_ids"]?.objectValue?["minItems"],
            .integer(1)
        )
        XCTAssertEqual(mode["enum"], .array(MailSearchMode.allCases.map { .string($0.rawValue) }))
        XCTAssertEqual(mode["default"], .string(MailSearchMode.conversations.rawValue))
        XCTAssertEqual(accounts["type"], .string("array"))
        XCTAssertEqual(accounts["maxItems"], .integer(MailSearchScopeContract.maximumAccountCount))
        XCTAssertEqual(accounts["uniqueItems"], .boolean(true))
        XCTAssertEqual(accounts["items"]?.objectValue?["minLength"], .integer(1))
        XCTAssertEqual(
            accounts["items"]?.objectValue?["maxLength"],
            .integer(MailSearchScopeContract.maximumIdentifierUTF8Length)
        )
        XCTAssertEqual(mailboxes["type"], .string("array"))
        XCTAssertEqual(mailboxes["maxItems"], .integer(MailSearchScopeContract.maximumMailboxCount))
        XCTAssertEqual(mailboxes["uniqueItems"], .boolean(true))
        XCTAssertEqual(mailboxes["items"]?.objectValue?["minLength"], .integer(1))
        XCTAssertEqual(
            mailboxes["items"]?.objectValue?["maxLength"],
            .integer(MailSearchScopeContract.maximumIdentifierUTF8Length)
        )
        XCTAssertEqual(limit["minimum"], .integer(1))
        XCTAssertEqual(limit["maximum"], .integer(MailSearchRequest.maximumLimit))
        XCTAssertEqual(limit["default"], .integer(MailSearchRequest.defaultLimit))
        XCTAssertEqual(cursor["type"], .string("string"))
        XCTAssertEqual(cursor["minLength"], .integer(1))
        XCTAssertEqual(tool.annotations, .readOnly)

        for field in MailSearchFieldRegistry.all {
            XCTAssertTrue(tool.description.contains("\(field.name):"), field.name)
            for example in field.examples {
                XCTAssertTrue(tool.description.contains(example), example)
            }
        }
        XCTAssertTrue(tool.description.contains("people, subject, date, state, or mailbox"))
        XCTAssertTrue(tool.description.contains("next_cursor"))
        XCTAssertTrue(tool.description.contains("does not return message bodies"))
        XCTAssertTrue(tool.description.contains("64 account IDs"))
        XCTAssertTrue(tool.description.contains("256 mailbox IDs"))
        XCTAssertTrue(tool.description.contains("256 UTF-8 bytes"))
    }

    func testReadOnlyToolsAreExplicitlyAnnotated() throws {
        for name in [
            "email.list_accounts",
            "email.list_mailboxes",
            "email.list_labels",
            "email.search",
            "email.read",
            "email.read_thread",
            "email.smart_inbox",
            "email.send_status"
        ] {
            let tool = try XCTUnwrap(MCPToolRegistry.default.tools.first { $0.name == name })
            XCTAssertTrue(tool.annotations.readOnlyHint, "\(name) must run without mutation approval")
            XCTAssertFalse(tool.annotations.destructiveHint, "\(name) must not be marked destructive")
        }
    }

    func testMutatingToolsAreAnnotatedAsPotentiallyDestructive() {
        let destructiveTools = Set(
            MCPToolRegistry.default.tools
                .filter(\.annotations.destructiveHint)
                .map(\.name)
        )

        XCTAssertEqual(destructiveTools, [
            "email.cancel_send_request",
            "email.delete_draft",
            "email.recategorize",
            "email.update_draft"
        ])
    }

    func testNoMutatingToolClaimsIdempotency() {
        let idempotentMutations = MCPToolRegistry.default.tools.filter {
            !$0.annotations.readOnlyHint && $0.annotations.idempotentHint
        }

        XCTAssertTrue(idempotentMutations.isEmpty)
    }

    func testSendRequestCannotSendAndIsAnnotatedAdditive() throws {
        let tool = try XCTUnwrap(MCPToolRegistry.default.tools.first { $0.name == "email.request_send" })

        XCTAssertFalse(tool.annotations.readOnlyHint)
        XCTAssertFalse(tool.annotations.destructiveHint)
        XCTAssertTrue(tool.description.contains(MCPToolRegistry.directSendWarning))
    }

    func testSendRelatedToolsIncludeRequiredDirectSendWarning() {
        let required = "This tool never sends email directly. It only creates a pending send request that requires local user approval."
        let sendTools = MCPToolRegistry.default.tools.filter { $0.name.contains("send") }

        XCTAssertFalse(sendTools.isEmpty)
        for tool in sendTools {
            XCTAssertTrue(tool.description.contains(required), "\(tool.name) is missing required warning")
        }
    }
}
