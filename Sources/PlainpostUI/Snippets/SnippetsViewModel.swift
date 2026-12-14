import Combine
import Foundation
import PlainpostCore

/// What the snippet editor holds while a snippet is created or edited.
public struct SnippetDraft: Equatable, Identifiable, Sendable {
    public let existingID: String?
    public var name: String
    public var to: String
    public var cc: String
    public var bcc: String
    public var subject: String
    public var bodyMarkdown: String

    public var id: String { existingID ?? "new" }

    public init(existingID: String? = nil, name: String = "", to: String = "", cc: String = "",
                bcc: String = "", subject: String = "", bodyMarkdown: String = "") {
        self.existingID = existingID
        self.name = name
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyMarkdown = bodyMarkdown
    }

    public init(_ template: MailTemplate) {
        self.init(existingID: template.id, name: template.name, to: template.to, cc: template.cc,
                  bcc: template.bcc, subject: template.subject, bodyMarkdown: template.bodyMarkdown)
    }
}

/// The snippet library, one per runtime, shared by Settings > Snippets, compose's Insert
/// Snippet and the message menu's Quick Reply, on iPhone and Mac. Settings lists
/// `alphabetical`; Insert Snippet and Quick Reply list `recentFirst` (spec D8).
@MainActor
public final class SnippetsViewModel: ObservableObject {
    public static let settingsEmptyText =
        "No snippets yet. Variables like {{recipient.first_name}} are filled in when you insert a snippet."
    public static let insertEmptyText =
        "No snippets yet. Add one in Settings > Snippets; variables like {{recipient.first_name}} fill in when you insert it."
    public static let variablesFootnote =
        "Recipient means the first To address when you insert the snippet. It isn't updated if you change recipients afterwards."
    public static let missingNameMessage = "Give the snippet a name."
    public static let tooLargeMessage = "This snippet is too long. A snippet can hold up to 64 KB."

    @Published public private(set) var templates: [MailTemplate] = []
    /// The snippet the editor sheet shows; nil when it's closed.
    @Published public var editor: SnippetDraft?
    /// Why the open editor couldn't save.
    @Published public private(set) var editorMessage: String?
    /// Why the list couldn't load or a snippet couldn't be deleted.
    @Published public private(set) var failure: String?

    private let store: any MailTemplateStore
    private let now: () -> Date

    public init(store: any MailTemplateStore, now: @escaping () -> Date = Date.init) {
        self.store = store
        self.now = now
        reload()
    }

    public var alphabetical: [MailTemplate] { MailTemplate.alphabetical(templates) }
    public var recentFirst: [MailTemplate] { MailTemplate.recentFirst(templates) }

    /// Quick Reply's list, most recently used first. Built from the already-loaded snippets
    /// (no store query), because the message menu reads it each time it builds a message's entries.
    public var summaries: [MailTemplateSummary] {
        recentFirst.map { MailTemplateSummary(id: $0.id, name: $0.name) }
    }

    public func template(id: String) -> MailTemplate? { templates.first { $0.id == id } }

    /// Whether snippets sync through a Sync Node. The session sets this from its gating.
    public var syncAvailability: () -> SyncNodeFeatureAvailability = { .hidden }

    /// Settings' line about sync; nil when snippets are only on this device.
    public var syncFooter: String? {
        switch syncAvailability() {
        case .hidden: nil
        case .available, .availableOnDevice: "Snippets sync to your other devices through \(NodeWording.current.yourName)."
        case let .unavailable(reason): "Snippets aren't syncing right now. \(Self.sentence(reason))"
        }
    }

    /// Whether the snippet consumer takes part in sync. Only `.hidden` (no Node offers
    /// snippets) takes it out: an unreachable Node (`.unavailable`) is a failed pull to retry,
    /// not a reason to start over once it is back.
    public nonisolated static func syncsTemplates(_ availability: SyncNodeFeatureAvailability) -> Bool {
        availability != .hidden
    }

    /// `text` as a sentence: trimmed, with a closing period when it has no end mark.
    private static func sentence(_ text: String) -> String {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let last = trimmed.last, !".!?".contains(last) else { return trimmed }
        return trimmed + "."
    }

    /// Snippets are not per account. They sync when any account's Sync Node offers it; an
    /// unreachable Node's reason is shown otherwise.
    public static func syncAvailability(accounts: [AccountID], gate: any SyncNodeFeatureGating) -> SyncNodeFeatureAvailability {
        let states = accounts.map { gate.availability(of: .templates, for: $0) }
        if states.contains(.available) { return .available }
        return states.first { if case .unavailable = $0 { true } else { false } } ?? .hidden
    }

    public func reload() {
        do {
            templates = try store.mailTemplates()
            failure = nil
        } catch {
            failure = "Snippets couldn't be loaded."
        }
    }

    public func beginNew() {
        editorMessage = nil
        editor = SnippetDraft()
    }

    public func beginEditing(_ template: MailTemplate) {
        editorMessage = nil
        editor = SnippetDraft(template)
    }

    public func cancelEditing() {
        editor = nil
        editorMessage = nil
    }

    /// Saves `draft`, keeping an edited snippet's creation and last-use dates. Closes the
    /// editor and returns true when it saved; otherwise leaves it open with the reason.
    @discardableResult
    public func save(_ draft: SnippetDraft) -> Bool {
        let date = now()
        let existing = draft.existingID.flatMap(template(id:))
        let template = MailTemplate(
            id: draft.existingID ?? MailTemplate.newID(),
            name: draft.name, to: draft.to, cc: draft.cc, bcc: draft.bcc,
            subject: draft.subject, bodyMarkdown: draft.bodyMarkdown,
            createdAt: existing?.createdAt ?? date, updatedAt: date, lastUsedAt: existing?.lastUsedAt
        )
        do {
            try store.saveMailTemplate(template)
        } catch MailTemplateValidationError.missingName {
            editorMessage = Self.missingNameMessage
            return false
        } catch MailTemplateValidationError.tooLarge {
            editorMessage = Self.tooLargeMessage
            return false
        } catch {
            editorMessage = "The snippet couldn't be saved. Try again."
            return false
        }
        editor = nil
        editorMessage = nil
        reload()
        return true
    }

    /// Deletes a snippet. Drafts that used it are unaffected (spec §5).
    public func delete(id: String) {
        do {
            try store.deleteMailTemplate(id: id)
        } catch {
            failure = "The snippet couldn't be deleted. Try again."
            return
        }
        if editor?.existingID == id { cancelEditing() }
        reload()
    }

    /// Records a use, for the recent-first order. A failure only leaves the order unchanged.
    public func markUsed(id: String) {
        try? store.markMailTemplateUsed(id: id, at: now())
        reload()
    }

    public static func preview(templates: [MailTemplate] = []) -> SnippetsViewModel {
        SnippetsViewModel(store: InMemoryMailTemplateStore(templates: templates))
    }
}
