import PlainpostProtocolTypes

public struct MCPToolAnnotations: Equatable, Sendable {
    public let readOnlyHint: Bool
    public let destructiveHint: Bool
    public let idempotentHint: Bool
    public let openWorldHint: Bool

    public init(
        readOnlyHint: Bool = false,
        destructiveHint: Bool = true,
        idempotentHint: Bool = false,
        openWorldHint: Bool = true
    ) {
        self.readOnlyHint = readOnlyHint
        self.destructiveHint = destructiveHint
        self.idempotentHint = idempotentHint
        self.openWorldHint = openWorldHint
    }

    public static let readOnly = MCPToolAnnotations(
        readOnlyHint: true,
        destructiveHint: false,
        idempotentHint: false,
        openWorldHint: false
    )

    public static func additive(openWorld: Bool = false) -> MCPToolAnnotations {
        MCPToolAnnotations(
            readOnlyHint: false,
            destructiveHint: false,
            idempotentHint: false,
            openWorldHint: openWorld
        )
    }

    public static func mutating(openWorld: Bool = false) -> MCPToolAnnotations {
        MCPToolAnnotations(
            readOnlyHint: false,
            destructiveHint: true,
            idempotentHint: false,
            openWorldHint: openWorld
        )
    }

    public var jsonObject: [String: Bool] {
        [
            "readOnlyHint": readOnlyHint,
            "destructiveHint": destructiveHint,
            "idempotentHint": idempotentHint,
            "openWorldHint": openWorldHint
        ]
    }
}

public indirect enum MCPJSONValue: Equatable, Sendable, Encodable {
    case string(String)
    case integer(Int)
    case boolean(Bool)
    case object([String: MCPJSONValue])
    case array([MCPJSONValue])

    public var objectValue: [String: MCPJSONValue]? {
        guard case .object(let value) = self else { return nil }
        return value
    }

    public var jsonObject: Any {
        switch self {
        case .string(let value):
            value
        case .integer(let value):
            value
        case .boolean(let value):
            value
        case .object(let value):
            value.mapValues(\.jsonObject)
        case .array(let value):
            value.map(\.jsonObject)
        }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .string(let value):
            try container.encode(value)
        case .integer(let value):
            try container.encode(value)
        case .boolean(let value):
            try container.encode(value)
        case .object(let value):
            try container.encode(value)
        case .array(let value):
            try container.encode(value)
        }
    }
}

public struct MCPToolDescriptor: Equatable, Sendable {
    public let name: String
    public let description: String
    public let inputSchema: MCPJSONValue
    public let annotations: MCPToolAnnotations

    public init(
        name: String,
        description: String,
        inputSchema: MCPJSONValue = .object(["type": .string("object")]),
        annotations: MCPToolAnnotations = MCPToolAnnotations()
    ) {
        self.name = name
        self.description = description
        self.inputSchema = inputSchema
        self.annotations = annotations
    }
}

public struct MCPToolRegistry: Equatable, Sendable {
    public let tools: [MCPToolDescriptor]

    public init(tools: [MCPToolDescriptor]) {
        self.tools = tools.sorted { $0.name < $1.name }
    }

    /// What the read tools read (P5-cli): Plainpost's own store, never sample data.
    public static let localMailNote = "It reads the mail Plainpost keeps on this Mac; when Plainpost hasn't set up its mail store, it fails with MAIL_UNAVAILABLE."

    public static let directSendWarning = "This tool never sends email directly. It only creates a pending send request that requires local user approval."

    private static let emailSearchDescription = """
    Search local cached mail through PlainpostService. Search returns conversations by default and supports phrases, AND, OR, NOT, minus exclusions, and parentheses. It returns matching metadata and snippets, but does not return message bodies. Start with people, subject, date, state, or mailbox filters before issuing a very broad body query. A scope accepts at most 64 account IDs and 256 mailbox IDs; every ID is limited to 256 UTF-8 bytes. Opaque cursors contain authenticated request and scope fingerprints rather than raw scope IDs and expire after 24 hours.

    \(MailSearchFieldRegistry.mcpGuide)
    """

    private static let emailSearchInputSchema: MCPJSONValue = .object([
        "type": .string("object"),
        "additionalProperties": .boolean(false),
        "anyOf": .array([
            .object([
                "required": .array([.string("query")]),
                "properties": .object([
                    "query": .object(["pattern": .string(#"\S"#)]),
                ]),
            ]),
            .object([
                "required": .array([.string("account_ids")]),
                "properties": .object([
                    "account_ids": .object(["minItems": .integer(1)]),
                ]),
            ]),
            .object([
                "required": .array([.string("mailbox_ids")]),
                "properties": .object([
                    "mailbox_ids": .object(["minItems": .integer(1)]),
                ]),
            ]),
        ]),
        "properties": .object([
            "query": .object([
                "type": .string("string"),
                "maxLength": .integer(MailSearchQueryBounds.maximumQueryCharacters),
                "description": .string("Use the documented field syntax and Boolean operators. The query may be omitted or empty only with a non-empty account_ids or mailbox_ids structural scope. Prefer a focused query such as participants:\"Alex Rivera\" is:unread or date:2026-07-01..2026-07-18."),
            ]),
            "mode": .object([
                "type": .string("string"),
                "enum": .array(MailSearchMode.allCases.map { .string($0.rawValue) }),
                "default": .string(MailSearchMode.conversations.rawValue),
                "description": .string("Return grouped conversations by default, or individual messages when explicitly needed."),
            ]),
            "account_ids": .object([
                "type": .string("array"),
                "maxItems": .integer(MailSearchScopeContract.maximumAccountCount),
                "uniqueItems": .boolean(true),
                "items": .object([
                    "type": .string("string"),
                    "minLength": .integer(1),
                    "maxLength": .integer(MailSearchScopeContract.maximumIdentifierUTF8Length),
                ]),
                "description": .string("Optional local account IDs that narrow the search scope; at most 64 unique IDs, each at most 256 UTF-8 bytes."),
            ]),
            "mailbox_ids": .object([
                "type": .string("array"),
                "maxItems": .integer(MailSearchScopeContract.maximumMailboxCount),
                "uniqueItems": .boolean(true),
                "items": .object([
                    "type": .string("string"),
                    "minLength": .integer(1),
                    "maxLength": .integer(MailSearchScopeContract.maximumIdentifierUTF8Length),
                ]),
                "description": .string("Optional local mailbox IDs that narrow the search scope; at most 256 unique IDs, each at most 256 UTF-8 bytes."),
            ]),
            "limit": .object([
                "type": .string("integer"),
                "minimum": .integer(1),
                "maximum": .integer(MailSearchRequest.maximumLimit),
                "default": .integer(MailSearchRequest.defaultLimit),
                "description": .string("Maximum page size. Follow next_cursor to continue instead of increasing the limit or inferring an exact total."),
            ]),
            "cursor": .object([
                "type": .string("string"),
                "minLength": .integer(1),
                "description": .string("Opaque next_cursor from the preceding page. Pass it unchanged; restart without it if the cursor becomes stale."),
            ]),
        ]),
    ])

    /// The tools this server offers: the mail reads, drafts and send requests below (not yet on the action contract),
    /// and one tool per action the core executes (`actionTools`).
    public static let `default` = MCPToolRegistry(tools: serviceTools + actionTools())

    /// The action contract's tools (agent-actions design, section 3.4; slice 7): one per catalogue entry the core
    /// executes that changes messages, named by its contract ID (`mail.archive`), its arguments the action's members
    /// (`messageIDs`, `destination`, `labelID`, `shownIn`) and its hints from its class. Running one is a signed
    /// `PerformAction` under the client's grant. An entry with no words in `MCPActionToolWords` gets no tool.
    public static func actionTools(catalog: [MailActionsV1.ActionCatalogEntry] = MailActionsV1.catalog) -> [MCPToolDescriptor] {
        catalog.compactMap { entry in
            guard entry.effect == .core, entry.capability != .read, entry.targets.kind == .messages,
                  let words = MCPActionToolWords.of(entry.id) else { return nil }
            return MCPToolDescriptor(
                name: entry.id,
                description: "\(words.description) messageIDs come from email.search, email.read_thread or email.smart_inbox. "
                    + "It needs this MCP client's grant, which the person approves in Plainpost's Settings; "
                    + "a change Plainpost won't make without asking is refused, never queued. The person can undo it in Plainpost.",
                inputSchema: actionInputSchema(entry: entry, members: words.members),
                annotations: annotations(entry.capability)
            )
        }
    }

    /// The action's members as an object schema: `messageIDs` (1…the entry's maximum, unique) and the action's other
    /// members, as `Protocol/mail-actions-v1/mail-actions.schema.json` bounds them.
    static func actionInputSchema(entry: MailActionsV1.ActionCatalogEntry, members: [MCPActionToolWords.Member]) -> MCPJSONValue {
        var properties: [String: MCPJSONValue] = [
            "messageIDs": .object([
                "type": .string("array"),
                "minItems": .integer(1),
                "maxItems": .integer(entry.targets.max ?? 500),
                "uniqueItems": .boolean(true),
                "items": .object(["type": .string("string"), "minLength": .integer(1), "maxLength": .integer(1024)]),
            ]),
        ]
        for member in members {
            properties[member.name] = .object([
                "type": .string("string"), "minLength": .integer(1), "maxLength": .integer(member.maxLength),
                "description": .string(member.description),
            ])
        }
        return .object([
            "type": .string("object"),
            "additionalProperties": .boolean(false),
            "required": .array((["messageIDs"] + members.filter(\.required).map(\.name)).map(MCPJSONValue.string)),
            "properties": .object(properties),
        ])
    }

    /// Hints from the action's class (design section 3.4): read is read-only, erase destructive; a change is neither
    /// (it is undone in Plainpost) and touches the provider's mail.
    static func annotations(_ capability: MailActionsV1.ActionCapability) -> MCPToolAnnotations {
        switch capability {
        case .read: .readOnly
        case .erase: .mutating(openWorld: true)
        case .draft, .change, .send: .additive(openWorld: true)
        }
    }

    /// The action tools' names (their contract IDs).
    public static let actionToolNames: Set<String> = Set(actionTools().map(\.name))

    static let serviceTools: [MCPToolDescriptor] = [
        MCPToolDescriptor(name: "email.list_accounts", description: "List your Plainpost mail accounts without credentials. \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.list_mailboxes", description: "List the mailboxes Plainpost has, of one account (account_id) or all. \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.list_labels", description: "List the labels in effect for one account (account_id) or every label. \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(
            name: "email.search",
            description: emailSearchDescription,
            inputSchema: emailSearchInputSchema,
            annotations: .readOnly
        ),
        MCPToolDescriptor(name: "email.read", description: "Read a message (message_id): its headers, or with include \"body\" its body, or with include \"attachments\" its attachments' names, types and sizes. \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.read_thread", description: "Read a thread's summary (thread_id): subject, participants and message IDs, oldest first. \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.smart_inbox", description: "Show Smart Inbox messages, newest first: one category or all, at most limit (default 100, at most 1000). \(localMailNote)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.recategorize", description: "Request local smart category recalculation.", annotations: .mutating()),
        MCPToolDescriptor(name: "email.create_draft", description: "Create a draft for one of your accounts (account_id, to, subject, body) through PlainpostService. It succeeds only once the service saved the draft; when PlainpostService isn't reachable it fails and nothing is changed.", annotations: .additive()),
        MCPToolDescriptor(name: "email.update_draft", description: "Change the subject or body of a draft this MCP server created, through PlainpostService. It succeeds only once the service saved the change; when PlainpostService isn't reachable it fails and nothing is changed.", annotations: .mutating()),
        MCPToolDescriptor(name: "email.delete_draft", description: "Delete a draft this MCP server created, through PlainpostService. It succeeds only once the service deleted it; when PlainpostService isn't reachable it fails and nothing is changed.", annotations: .mutating()),
        MCPToolDescriptor(name: "email.sync_draft", description: "Sync a local draft to the server Drafts mailbox through the local PlainpostService. No email is sent.", annotations: .additive(openWorld: true)),
        MCPToolDescriptor(name: "email.request_send", description: "Request user-approved delivery for a draft (draft_id, or account_id, to, subject and body for a new draft) through PlainpostService. It succeeds only once the service recorded the pending request. \(directSendWarning)", annotations: .additive()),
        MCPToolDescriptor(name: "email.send_status", description: "Read a send request's status from PlainpostService. \(directSendWarning)", annotations: .readOnly),
        MCPToolDescriptor(name: "email.approval_status", description: "Read whether the person answered a change this MCP client asked for that Plainpost queued for approval (approval_id, from a change tool's queued_for_approval result): waiting, approved (with what changed), denied, expired or refused. Only this client's own approvals are readable.", annotations: .readOnly),
        MCPToolDescriptor(name: "email.cancel_send_request", description: "Cancel a pending send request through PlainpostService. It succeeds only when the request reads cancelled: one already being sent isn't cancelled, and the tool fails. \(directSendWarning)", annotations: .mutating())
    ]
}

/// The words of an action's MCP tool, by contract ID: presentation keyed by the contract (agent-actions design,
/// section 3.4), never a second list of what can be done.
public struct MCPActionToolWords: Sendable, Equatable {
    /// An action member beyond `messageIDs`.
    public struct Member: Sendable, Equatable {
        public let name: String
        public let required: Bool
        public let maxLength: Int
        public let description: String
    }

    /// The undo stack's title for the change, after the grant's label, which the core puts first ("Claude: Mark Done").
    public let title: String
    public let description: String
    public let members: [Member]

    static let shownIn = Member(
        name: "shownIn", required: false, maxLength: 1024,
        description: "The folder the messages were shown in, when they are in several (a mailbox path from email.list_mailboxes)."
    )

    public static func of(_ id: String) -> MCPActionToolWords? {
        switch id {
        case "mail.mark_read": .init(title: "Mark read", description: "Mark messages read.", members: [])
        case "mail.mark_unread": .init(title: "Mark unread", description: "Mark messages unread.", members: [])
        case "mail.flag": .init(title: "Flag", description: "Flag messages.", members: [])
        case "mail.unflag": .init(title: "Remove flag", description: "Remove the flags from messages.", members: [])
        case "mail.archive":
            .init(title: "Mark Done", description: "Mark messages Done: they leave the Inbox for the account's archive (Gmail: All Mail).",
                  members: [shownIn])
        case "mail.unarchive": .init(title: "Move to Inbox", description: "Move messages back to the Inbox (not Done).", members: [shownIn])
        case "mail.move":
            .init(title: "Move", description: "Move messages to a folder of their account.", members: [
                .init(name: "destination", required: true, maxLength: 1024,
                      description: "The folder's mailbox path, from email.list_mailboxes."),
                shownIn,
            ])
        case "mail.trash":
            .init(title: "Move to Trash", description: "Move messages to Trash. It never erases mail: erasing is done in the Plainpost app.",
                  members: [shownIn])
        case "mail.spam": .init(title: "Mark as junk", description: "Mark messages as junk: they move to the Junk folder.", members: [shownIn])
        case "mail.not_spam":
            .init(title: "Mark not junk", description: "Mark messages as not junk: they move back to the Inbox.", members: [shownIn])
        case "mail.label_add":
            .init(title: "Add label", description: "Add a label to messages.", members: [
                .init(name: "labelID", required: true, maxLength: 256, description: "The label's ID, from email.list_labels."),
            ])
        case "mail.label_remove":
            .init(title: "Remove label", description: "Remove a label from messages.", members: [
                .init(name: "labelID", required: true, maxLength: 256, description: "The label's ID, from email.list_labels."),
            ])
        default: nil
        }
    }
}
