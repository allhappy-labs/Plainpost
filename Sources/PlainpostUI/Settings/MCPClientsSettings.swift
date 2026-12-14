import Combine
import Foundation
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
import SwiftUI

/// An account a grant may be limited to (until #23 a grant's mailbox is an account ID).
public struct MCPClientAccount: Equatable, Identifiable, Sendable {
    public let id: String
    public let name: String

    public init(id: String, name: String) {
        self.id = id
        self.name = name
    }
}

/// What Settings › Privacy › Connected clients says (agent-actions slice 7, design section 8; the browser extension,
/// section 16): the outside clients a person approved (MCP clients of the CLI and the Plainpost browser extension), of
/// which kind each is, what each may do and until when, and the approval form, as plain strings. The core keeps the
/// grants and decides their states; this only words them.
public enum MCPClientsPresentation {
    public static let title = "Connected clients"
    public static let approveTitle = "Approve Client…"
    public static let emptyMessage = "No client is approved."
    public static let footer = "An MCP client or the Plainpost browser extension reads, drafts and changes your mail only as you approve it here, and only while its approval lasts."
    /// Under the approval sheet's pairing code.
    public static let pairingFooter = "For an MCP client, run plainpost mcp pair --client NAME on this Mac and paste its pairing code. The Plainpost extension shows its own code when it isn't approved yet."
    /// Under what a client may do.
    public static let approvalsFooter = "A client asks nothing of you in chat: a change Plainpost would ask about waits for you in Approvals, and so does a send an MCP client asks for."
    public static let sheetTitle = "Approve a Client"
    public static let approveButton = "Approve"
    public static let revokeTitle = "Revoke"
    public static let revokeConfirmationTitle = "Revoke this client?"
    public static let revokeConfirmationMessage = "It can no longer read, draft or change your mail, or ask to send. To use it again, pair it with a new key and approve it here."
    /// Under the accounts when the person limits a client to some (security review B1): the reads, drafts and send
    /// requests aren't on the action contract yet, so the CLI refuses them to a limited grant rather than read past it.
    public static let limitedAccountsNote = "Limited to some accounts, it can change mail in them, but it can't read mail, write drafts or ask to send until you approve it for all accounts."
    public static let loadFailed = "Plainpost couldn't read the approved clients."
    public static let issueFailed = "Plainpost couldn't approve the client. Nothing was changed."
    public static let revokeFailed = "Plainpost couldn't revoke the client. Try again."

    /// The classes a person grants an MCP client here, each what the CLI's MCP server or the core enforces: read for
    /// search, reads and bodies; draft for the draft tools; change for the mail changes; send only to ask (the person
    /// approves each send in Plainpost). Erase stays with the person.
    public static let offeredCapabilities: [CoreAPIV1.ActionCapability] = [.read, .draft, .change, .send]
    public static let expiryChoices = [7, 30, 90]
    public static let defaultExpiryDays = 30

    public struct Row: Equatable, Identifiable, Sendable {
        public let id: String
        /// "MCP client" or "Browser extension" (`AgentClientKind.title`), read from the grant's ID and key.
        public let kind: String
        public let label: String
        public let clientName: String
        public let fingerprint: String
        public let capabilities: String
        public let mailboxes: String
        public let state: String
        /// "Expires …" while in force, else when it ended.
        public let lifetime: String
        public let lastUsed: String
        public let canRevoke: Bool
    }

    public static func rows(_ grants: [CoreAPIV1.AgentGrant], accounts: [MCPClientAccount]) -> [Row] {
        grants.map { grant in
            let inForce = grant.state == .active || grant.state == .notYetValid
            let lifetime: String = switch grant.state {
            case .active: "Expires \(day(grant.expiresAt))"
            case .notYetValid: "Starts \(day(grant.notBefore)), expires \(day(grant.expiresAt))"
            case .expired: "Expired \(day(grant.expiresAt))"
            case .revoked: "Revoked \(day(grant.revokedAt ?? grant.expiresAt))"
            }
            return Row(
                id: grant.grantID, kind: AgentGrantIdentity.kind(of: grant)?.title ?? "Client",
                label: grant.label, clientName: grant.clientName,
                fingerprint: AgentGrantIdentity.fingerprint(agentKey: grant.agentKey) ?? "",
                capabilities: capabilities(grant.capabilities),
                mailboxes: mailboxes(grant.logicalMailboxIDs, accounts: accounts),
                state: state(grant.state), lifetime: lifetime,
                lastUsed: grant.lastUsedAt.map { "Last used \(day($0))" } ?? "Never used",
                canRevoke: inForce
            )
        }
    }

    public static func state(_ state: CoreAPIV1.AgentGrantState) -> String {
        switch state {
        case .active: "Active"
        case .notYetValid: "Not yet valid"
        case .expired: "Expired"
        case .revoked: "Revoked"
        }
    }

    public static func capabilityTitle(_ capability: CoreAPIV1.ActionCapability, kind: AgentClientKind = .mcp) -> String {
        switch (capability, kind) {
        case (.read, _): "Read mail (search, messages and their text)"
        case (.draft, _): "Write drafts (never sends them)"
        case (.change, .browser): "Change mail (marks a message read when you open it)"
        case (.change, .mcp): "Change mail (mark, flag, move, label, trash)"
        case (.send, .browser): "Send the replies you send from the extension"
        case (.send, .mcp): "Ask to send (you approve each one in Plainpost)"
        case (.erase, _): "Erase"
        }
    }

    /// What a new approval offers checked: an MCP client reads and changes; the extension reads, writes replies and
    /// marks what you open read (each needs its class: `LocalAPIGrantGate`). Sending is opt-in for both: the person
    /// checks it (Local API review).
    public static func defaultCapabilities(_ kind: AgentClientKind) -> Set<CoreAPIV1.ActionCapability> {
        switch kind {
        case .mcp: [.read, .change]
        case .browser: [.read, .draft, .change]
        }
    }

    /// "Read mail, write drafts and change mail", in the contract's order.
    public static func capabilities(_ capabilities: [CoreAPIV1.ActionCapability]) -> String {
        let words: [String] = CoreAPIV1.ActionCapability.allCases.filter(capabilities.contains).map {
            switch $0 {
            case .read: "read mail"
            case .draft: "write drafts"
            case .change: "change mail"
            case .send: "ask to send"
            case .erase: "erase"
            }
        }
        guard let first = words.first else { return "Nothing" }
        let sentence = words.count == 1 ? first : words.dropLast().joined(separator: ", ") + " and " + words.last!
        return "Can " + sentence
    }

    public static func mailboxes(_ ids: [String]?, accounts: [MCPClientAccount]) -> String {
        guard let ids else { return "All accounts" }
        let names = ids.map { id in accounts.first { $0.id == id }?.name ?? id }
        return names.joined(separator: ", ")
    }

    static func day(_ seconds: Double) -> String {
        Date(timeIntervalSince1970: seconds).formatted(date: .abbreviated, time: .omitted)
    }
}

/// The approval form: a pasted pairing code and what the person grants.
public struct MCPClientApproval: Equatable, Sendable {
    public var pairingCodeText = "" {
        didSet {
            let parsed = AgentClientPairingCode(text: pairingCodeText)
            if parsed?.clientName != code?.clientName, let parsed { label = parsed.clientName }
            if let parsed, parsed.kind != code?.kind { capabilities = MCPClientsPresentation.defaultCapabilities(parsed.kind) }
            code = parsed
        }
    }

    public private(set) var code: AgentClientPairingCode?
    public var label = ""
    public var capabilities: Set<CoreAPIV1.ActionCapability> = [.read, .change]
    public var allAccounts = true
    public var accountIDs: Set<String> = []
    public var expiryDays = MCPClientsPresentation.defaultExpiryDays

    public init() {}

    public enum Problem: Equatable, Sendable {
        case noCode, invalidCode, alreadyApproved, keyEnded(clientName: String, kind: AgentClientKind = .mcp), noLabel,
             noCapability, noAccount

        public var message: String {
            switch self {
            // Plain text (the client's name is the terminal's to choose), shown verbatim; a name in a command is quoted.
            case .noCode: "Paste the pairing code plainpost mcp pair printed or the Plainpost extension showed."
            case .invalidCode: "That isn't a pairing code from plainpost mcp pair or the Plainpost extension."
            case .alreadyApproved: "This client is already approved."
            case .keyEnded(let name, .mcp):
                "This key's approval has ended. Run plainpost mcp pair --client \(AgentClientPairingCode.shellQuoted(name)) --new-key for a new pairing code."
            case .keyEnded(_, .browser):
                "This key's approval has ended. Use the Plainpost extension again: it shows a new pairing code."
            case .noLabel: "Give the client a name, up to 128 characters."
            case .noCapability: "Choose at least one thing it may do."
            case .noAccount: "Choose at least one account."
            }
        }
    }

    /// Why the form can't be approved yet, given the grants the core keeps; nil when it can.
    public func problem(grants: [CoreAPIV1.AgentGrant]) -> Problem? {
        guard !pairingCodeText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return .noCode }
        guard let code else { return .invalidCode }
        // A key is one grant: its idempotency key derives from the key, so a retry answers the grant it had.
        if let existing = grants.first(where: { $0.agentKey == code.agentKey }) {
            return existing.state == .active || existing.state == .notYetValid
                ? .alreadyApproved : .keyEnded(clientName: code.clientName, kind: code.kind)
        }
        let name = label.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty, name.count <= 128 else { return .noLabel }
        guard !capabilities.isEmpty else { return .noCapability }
        guard allAccounts || !accountIDs.isEmpty else { return .noAccount }
        return nil
    }

    /// The grant to issue at `now`: in force from now for `expiryDays` (at most 90), issued by the person.
    public func request(now: Date) -> CoreAPIV1.IssueAgentGrant? {
        guard let code else { return nil }
        let days = min(max(expiryDays, 1), 90)
        return CoreAPIV1.IssueAgentGrant(
            idempotencyKey: AgentGrantIdentity.idempotencyKey(agentKey: code.agentKey, kind: code.kind),
            label: label.trimmingCharacters(in: .whitespacesAndNewlines),
            clientName: code.clientName, agentKey: code.agentKey,
            capabilities: CoreAPIV1.ActionCapability.allCases.filter(capabilities.contains),
            allMailboxes: allAccounts, logicalMailboxIDs: allAccounts ? nil : accountIDs.sorted(),
            expiresAt: now.timeIntervalSince1970.rounded(.down) + Double(days * 86_400),
            issuedBy: .init(origin: .human, surface: .ui))
    }
}

/// Settings › Privacy › Connected clients (agent-actions slice 7; the browser extension, section 16): the approved
/// clients of either kind, an approval, a revoke. The Mac builds it over its service's core channel
/// (`PlainpostAppRuntime.makeMCPClientsModel`); MCP, the CLI and the browser extension's Local API exist only on the
/// Mac, so the iPhone has none.
@MainActor
public final class MCPClientsModel: ObservableObject {
    @Published public private(set) var grants: [CoreAPIV1.AgentGrant] = []
    @Published public private(set) var accounts: [MCPClientAccount] = []
    @Published public private(set) var loadError: String?
    @Published public var actionError: String?
    @Published public private(set) var isWorking = false

    private let client: CoreAgentGrants
    private let listAccounts: @MainActor () -> [MCPClientAccount]
    private let now: @Sendable () -> Date

    public init(client: CoreAgentGrants, accounts: @escaping @MainActor () -> [MCPClientAccount],
                now: @escaping @Sendable () -> Date = { Date() }) {
        self.client = client
        self.listAccounts = accounts
        self.now = now
    }

    public var rows: [MCPClientsPresentation.Row] { MCPClientsPresentation.rows(grants, accounts: accounts) }

    public func refresh() {
        accounts = listAccounts()
        do {
            grants = try client.grants()
            loadError = nil
        } catch {
            loadError = MCPClientsPresentation.loadFailed
        }
    }

    /// Issues the form's grant; true when it was.
    public func approve(_ approval: MCPClientApproval) async -> Bool {
        refresh()
        guard approval.problem(grants: grants) == nil, let request = approval.request(now: now()) else { return false }
        isWorking = true
        defer { isWorking = false }
        do {
            _ = try await client.issue(request)
            actionError = nil
            refresh()
            return true
        } catch {
            actionError = MCPClientsPresentation.issueFailed
            return false
        }
    }

    public func revoke(_ grantID: String) async {
        isWorking = true
        defer { isWorking = false }
        do {
            _ = try await client.revoke(grantID)
            actionError = nil
        } catch {
            actionError = MCPClientsPresentation.revokeFailed
        }
        refresh()
    }
}

/// The Connected clients section (Settings › Privacy): the shell over `MCPClientsModel`. Only the
/// Mac's host gives it a model (MCP, the CLI and the extension's Local API are the Mac's), so the
/// iPhone shows none.
struct MCPClientsSection: View {
    @ObservedObject var model: MCPClientsModel
    @State private var isApproving = false

    var body: some View {
        FormSection(MCPClientsPresentation.title, footer: MCPClientsPresentation.footer) {
            if let loadError = model.loadError {
                FormStatus(.error, loadError)
            } else if model.rows.isEmpty {
                FormStatus(.note, MCPClientsPresentation.emptyMessage)
            }
            ForEach(model.rows) { row in
                FormLink(row.label, subtitle: row.kind, value: row.state) {
                    MCPClientPage(model: model, id: row.id)
                        .settingsPageChrome()
                }
                .accessibilityIdentifier("settings.mcpClients.client.\(row.id)")
            }
            if let actionError = model.actionError {
                FormStatus(.error, actionError)
            }
            FormActionRow {
                FormButton(MCPClientsPresentation.approveTitle, identifier: "settings.mcpClients.approve") { isApproving = true }
            }
        }
        .onAppear { model.refresh() }
        .sheet(isPresented: $isApproving) {
            MCPClientApprovalSheet(model: model, dismiss: { isApproving = false })
        }
    }
}

/// One approved client: what it is, what it may do and until when, and Revoke while it's in force.
struct MCPClientPage: View {
    @ObservedObject var model: MCPClientsModel
    let id: String
    @State private var confirmsRevoke = false

    var body: some View {
        let row = model.rows.first { $0.id == id }
        SettingsSubpage(row?.label ?? MCPClientsPresentation.title) {
            if let row {
                FormSection {
                    FormValueRow("Kind", value: row.kind)
                    FormValueRow("Client", value: row.clientName)
                    FormValueRow("Key", value: row.fingerprint)
                    FormValueRow("Status", value: row.state)
                }
                FormSection("Access") {
                    FormRow(row.capabilities)
                    FormValueRow("Accounts", value: row.mailboxes)
                    FormValueRow("Approval", subtitle: row.lastUsed, value: row.lifetime)
                }
                if row.canRevoke {
                    FormSection(footer: MCPClientsPresentation.revokeConfirmationMessage) {
                        FormActionRow {
                            FormButton(MCPClientsPresentation.revokeTitle + "…", role: .destructive, isWorking: model.isWorking,
                                       identifier: "settings.mcpClients.revoke") { confirmsRevoke = true }
                        }
                    }
                }
                if let actionError = model.actionError {
                    FormSection { FormStatus(.error, actionError) }
                }
            }
        }
        .confirmationDialog(MCPClientsPresentation.revokeConfirmationTitle, isPresented: $confirmsRevoke) {
            Button(MCPClientsPresentation.revokeTitle, role: .destructive) {
                Task { await model.revoke(id) }
            }
        } message: {
            Text(MCPClientsPresentation.revokeConfirmationMessage)
        }
    }
}

/// The approval sheet: a pasted pairing code, then what the client may do, for which accounts, and
/// for how long.
struct MCPClientApprovalSheet: View {
    @ObservedObject var model: MCPClientsModel
    let dismiss: () -> Void
    @State private var approval: MCPClientApproval

    init(model: MCPClientsModel, approval: MCPClientApproval = MCPClientApproval(), dismiss: @escaping () -> Void) {
        self.model = model
        _approval = State(initialValue: approval)
        self.dismiss = dismiss
    }

    var body: some View {
        let problem = approval.problem(grants: model.grants)
        FormSheet(
            MCPClientsPresentation.sheetTitle,
            cancel: .cancel(action: dismiss),
            confirm: FormSheetAction(
                MCPClientsPresentation.approveButton, isEnabled: problem == nil, isWorking: model.isWorking,
                identifier: "settings.mcpClients.confirm"
            ) {
                Task { if await model.approve(approval) { dismiss() } }
            },
            macWidth: 520, macHeight: 600
        ) {
            FormSection(footer: MCPClientsPresentation.pairingFooter) {
                FormTextField(
                    "Pairing code", text: $approval.pairingCodeText,
                    prompt: "plainpost-mcp-client:… or plainpost-browser-client:…", identifier: "settings.mcpClients.code"
                )
                if let problem, problem != .noCode {
                    FormStatus(.attention, problem.message)
                }
            }
            if let code = approval.code {
                FormSection("Client") {
                    FormValueRow("Kind", value: code.kind.title)
                    FormValueRow("Client", value: code.clientName)
                    FormValueRow("Key fingerprint", value: code.fingerprint)
                    FormTextField("Name", text: $approval.label)
                }
                FormSection("It may", footer: MCPClientsPresentation.approvalsFooter) {
                    ForEach(MCPClientsPresentation.offeredCapabilities, id: \.self) { capability in
                        FormToggle(MCPClientsPresentation.capabilityTitle(capability, kind: code.kind), isOn: Binding(
                            get: { approval.capabilities.contains(capability) },
                            set: { if $0 { approval.capabilities.insert(capability) } else { approval.capabilities.remove(capability) } }))
                    }
                }
                FormSection("Accounts", footer: approval.allAccounts ? nil : MCPClientsPresentation.limitedAccountsNote) {
                    FormToggle("All accounts", isOn: $approval.allAccounts)
                    if !approval.allAccounts {
                        ForEach(model.accounts) { account in
                            FormToggle(account.name, isOn: Binding(
                                get: { approval.accountIDs.contains(account.id) },
                                set: { if $0 { approval.accountIDs.insert(account.id) } else { approval.accountIDs.remove(account.id) } }))
                        }
                    }
                }
                FormSection {
                    FormPicker(
                        "Expires after", selection: $approval.expiryDays,
                        options: MCPClientsPresentation.expiryChoices.map { FormPickerOption($0, "\($0) days") }
                    )
                }
            }
        }
        .onAppear { model.refresh() }
    }
}
