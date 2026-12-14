import Foundation
import PlainpostCore
import PlainpostProtocolTypes

public extension SQLiteMailStore {
    /// The saved drafts of `requiredIDPrefix` and `requiredCreatorID` that answer a thread, as
    /// (draft, thread): the same drafts `drafts(requiredIDPrefix:…)` lists, minus those held for
    /// Send Later. A reply to a message with no thread names that message in the draft's own account, as a list row
    /// does. The core doesn't decode their bodies (`ReplyDraftThreads`), so the list can ask on every save.
    func replyDraftThreads(requiredIDPrefix: String, requiredCreatorID: String) throws -> [(draftID: String, threadID: String)] {
        try coreReads().replyDraftThreads(idPrefix: requiredIDPrefix, createdBy: requiredCreatorID)
            .map { (draftID: $0.draftID, threadID: $0.threadID) }
    }
}
