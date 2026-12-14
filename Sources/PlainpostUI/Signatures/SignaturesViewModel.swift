import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// What the signature editor holds while a signature is created (`id` nil) or edited.
public struct SignatureDraft: Equatable, Identifiable, Sendable {
    public var id: String?
    public var name: String
    public var bodyMarkdown: String

    public init(id: String? = nil, name: String = "", bodyMarkdown: String = "") {
        self.id = id
        self.name = name
        self.bodyMarkdown = bodyMarkdown
    }
}

/// The signature library and each account's defaults, one per runtime: Settings › Signatures
/// edits them and the composer reads them.
@MainActor
public final class SignaturesViewModel: ObservableObject {
    @Published public private(set) var signatures: [MailSignature] = []
    /// By normalized address.
    @Published public private(set) var defaults: [String: SignatureDefaults] = [:]
    /// Why the library couldn't load.
    @Published public private(set) var failure: String?

    /// The accounts Settings offers defaults for.
    public let accounts: () -> [(id: AccountID, address: String, title: String)]

    private let store: SQLiteMailStore
    private let hasNodeAccount: () -> Bool
    private let now: () -> Date

    public init(
        store: SQLiteMailStore,
        accounts: @escaping () -> [(id: AccountID, address: String, title: String)],
        hasNodeAccount: @escaping () -> Bool = { false },
        now: @escaping () -> Date = Date.init
    ) {
        self.store = store
        self.accounts = accounts
        self.hasNodeAccount = hasNodeAccount
        self.now = now
        reload()
    }

    public var syncFooter: String {
        hasNodeAccount() ? "Your signatures are on every device with Plainpost Sync." : "Stored on this \(NodeAccountCopy.thisDevice)."
    }

    public func reload() {
        do {
            signatures = try store.mailSignatures()
            defaults = Dictionary(
                try store.signatureDefaults().map { ($0.accountAddress, $0) }, uniquingKeysWith: { _, last in last }
            )
            failure = nil
        } catch {
            failure = "Signatures couldn't be loaded."
        }
    }

    public func save(_ draft: SignatureDraft) throws {
        try store.saveMailSignature(try MailSignature.validated(
            id: draft.id ?? MailSignature.newID(), name: draft.name, bodyMarkdown: draft.bodyMarkdown, updatedAt: now()
        ))
        reload()
    }

    public func delete(id: String) throws {
        try store.deleteMailSignature(id: id, now: now())
        reload()
    }

    public func setDefault(_ id: String?, mode: SignatureMode, accountAddress: String) throws {
        let current = defaults[EmailAddress.normalized(accountAddress)]
        try store.setSignatureDefaults(
            accountAddress: accountAddress,
            newMail: mode == .newMail ? id : current?.newMailSignatureID,
            reply: mode == .replyOrForward ? id : current?.replySignatureID,
            now: now()
        )
        reload()
    }

    /// The account's default for `mode`; one naming a signature this device doesn't have is None.
    public func defaultSignature(accountAddress: String, mode: SignatureMode) -> MailSignature? {
        signature(id: defaults[EmailAddress.normalized(accountAddress)]?.signatureID(for: mode))
    }

    public func signature(id: String?) -> MailSignature? {
        guard let id else { return nil }
        return signatures.first { $0.id == id }
    }

    /// Why the editor couldn't save, for any error `save` throws.
    static func message(for error: Error) -> String {
        switch error as? MailSignatureValidationError {
        case .missingName: "Give the signature a name."
        case .nameTooLong: "Keep the name to \(MailSignature.maximumNameLength) characters."
        case .missingBody: "Write the signature first."
        case .bodyTooLong: "A signature can hold up to 4,000 characters."
        case nil: "The signature couldn't be saved. Try again."
        }
    }
}
