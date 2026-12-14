import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// A conversation as the reader opens it (core-api-v1 `ConversationOpen`, client-runtime C2): what `ThreadDetail`,
/// `MessageAccount`, `ReadThread`, `MailSources` and one `MessageAttachments` per message answered (3 + 3N calls),
/// in one read.
public struct OpenedCoreConversation: Equatable, Sendable {
    public struct Message: Equatable, Sendable {
        /// The message with both bodies, those the core sent by reference read back (`MessageBody`), except the parts
        /// in `unreadBodyParts`.
        public let summary: MessageSummary
        /// Its stored attachments; none unless `owner` holds it.
        public let attachments: [SQLiteIncomingAttachmentMetadata]
        /// The large body parts the open left unread (`readingLargeBodies` didn't name the message): the reader reads
        /// them with `messageBody` when the message expands. Empty when the summary is whole.
        public var unreadBodyParts: [CoreAPIV1.BodyPart] = []

        public init(
            summary: MessageSummary, attachments: [SQLiteIncomingAttachmentMetadata],
            unreadBodyParts: [CoreAPIV1.BodyPart] = []
        ) {
            self.summary = summary
            self.attachments = attachments
            self.unreadBodyParts = unreadBodyParts
        }
    }

    /// The account that holds the opened message, nil when none does or the scope doesn't cover it.
    public let owner: AccountID?
    /// The owner's mail source generation (0 without a source row, as `mailSource(accountID:)` reads it).
    public let sourceGeneration: Int64
    /// The thread row of the opened message (or the last one when it isn't among them), when stored and covered.
    public let thread: MailThread?
    /// Oldest first, as `threadDetail` answers them.
    public let messages: [Message]
    public let drafts: [ThreadServerDraft]
}

extension CoreReadClient {
    /// `ConversationOpen`: the conversation holding `messageID`, with each body at most `inlineBodyBytes` inline
    /// (the core's default, 64 KiB, when nil) and each larger one read with its own `MessageBody`, so the reply
    /// never carries a conversation's large bodies at once: 1 call, plus one per large body read. Issue 91: the inline
    /// bodies stop at `maxBytes` of reply (the opened message first, then the newest to the oldest; nil: no budget),
    /// so a long conversation's open stays under an iPhone's reply bound; the rest come as references like large ones.
    ///
    /// `readingLargeBodies` picks the messages whose large bodies the open reads, from the conversation oldest first
    /// (their large bodies still empty); nil reads every one. The others keep `unreadBodyParts` (client-runtime C3,
    /// P4: a message the reader doesn't land on reads its body when the reader scrolls to it).
    public func openConversation(
        messageID: MessageID, scope: MailboxAccountFilter, inlineBodyBytes: Int? = nil,
        maxBytes: Int? = CoreReadClient.bodyPageBytes,
        readingLargeBodies: (([MessageSummary]) -> Set<MessageID>)? = nil
    ) throws -> OpenedCoreConversation {
        guard case .conversationOpenResult(let result) = try call(.conversationOpen(.init(
            messageID: messageID.rawValue, scope: CoreReadMapping.filter(scope), inlineBodyBytes: inlineBodyBytes,
            maxBytes: maxBytes
        ))) else { throw ReadError.unexpectedResult }
        let reads = readingLargeBodies?(result.messages.map { CoreReadMapping.summary($0.message) })
        let messages = try result.messages.map { opened in
            var summary = opened.message
            if let reads, !reads.contains(MessageID(summary.id)), let parts = opened.bodyRefs, !parts.isEmpty {
                return OpenedCoreConversation.Message(
                    summary: CoreReadMapping.summary(summary), attachments: opened.attachments.map(CoreReadMapping.attachment),
                    unreadBodyParts: parts
                )
            }
            for part in opened.bodyRefs ?? [] {
                // A message deleted since the open shows without that body, as one the next read leaves out.
                let text: String?
                do {
                    text = try messageBody(messageID: MessageID(summary.id), part: part)
                } catch ReadError.failed(code: CoreAPIV1.CoreErrorCode.notFound.rawValue, _) {
                    text = nil
                }
                switch part {
                case .plain: summary.body = text ?? ""
                case .html: summary.bodyHTML = text
                }
            }
            return OpenedCoreConversation.Message(
                summary: CoreReadMapping.summary(summary), attachments: opened.attachments.map(CoreReadMapping.attachment)
            )
        }
        return OpenedCoreConversation(
            owner: result.accountID.map { AccountID($0) },
            sourceGeneration: Int64(result.sourceGeneration ?? 0),
            thread: result.thread.map(CoreReadMapping.thread),
            messages: messages,
            drafts: result.drafts.map(CoreReadMapping.serverDraft)
        )
    }

    /// The parts an open left unread (`OpenedCoreConversation.Message.unreadBodyParts`), read now: the plain and the
    /// HTML body, each nil when not among `parts` or the message has no such part. A message deleted since reads as
    /// neither.
    public func messageBodies(
        messageID: MessageID, parts: [CoreAPIV1.BodyPart]
    ) throws -> (plain: String?, html: String?) {
        var bodies: (plain: String?, html: String?) = (nil, nil)
        for part in parts {
            let text: String?
            do {
                text = try messageBody(messageID: messageID, part: part)
            } catch ReadError.failed(code: CoreAPIV1.CoreErrorCode.notFound.rawValue, _) {
                return (nil, nil)
            }
            switch part {
            case .plain: bodies.plain = text ?? ""
            case .html: bodies.html = text
            }
        }
        return bodies
    }

    /// `MessageBody`: one body part of a stored message as text, nil when the message has no such part (no HTML
    /// body). A message the store doesn't have throws (`not_found`).
    public func messageBody(messageID: MessageID, part: CoreAPIV1.BodyPart) throws -> String? {
        guard case .messageBodyResult(let result) = try call(.messageBody(.init(messageID: messageID.rawValue, part: part)))
        else { throw ReadError.unexpectedResult }
        return try result.bytes.map { String(decoding: try CoreReadMapping.data($0), as: UTF8.self) }
    }

    /// `AttachmentBytes` with a destination: the core writes the part's first `byteCount` bytes to `destination`
    /// (a temporary file beside it, renamed into place) in one read, and nothing crosses the bridge. The bytes
    /// written; nil when the message has no such part (nothing is written).
    public func writeAttachment(
        messageID: MessageID, partPath: String, byteCount: Int, to destination: URL
    ) throws -> Int? {
        guard case .attachmentBytesResult(let result) = try call(.attachmentBytes(.init(
            messageID: messageID.rawValue, partPath: partPath, offset: 0, length: max(byteCount, 1),
            destination: destination.standardizedFileURL.path
        ))) else { throw ReadError.unexpectedResult }
        return result.byteCount
    }
}

extension CoreReadMapping {
    package static func serverDraft(_ d: CoreAPIV1.ThreadDraft) -> ThreadServerDraft {
        ThreadServerDraft(
            message: summary(d.message), accountID: AccountID(d.accountID),
            mailboxPath: d.mailboxPath, uid: d.uid, draftID: d.draftID.map { DraftID($0) }
        )
    }
}
