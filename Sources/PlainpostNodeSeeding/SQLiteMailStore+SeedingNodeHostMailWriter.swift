#if DEBUG
import Foundation
import PlainpostCore
import PlainpostDB

// DEBUG test seeding (P6-f): a seeding store is the Node host writer of tests that compose without a writer core
// (the store's own Swift SQL, as before P6-f); the apps pass `CoreNodeHostMailWriter` or the refusing writer.
extension SQLiteMailStore {
    public func recordDesiredSeen(messageID: MessageID, seen: Bool, actor: Actor) throws {
        _ = try markSeen(messageID, seen: seen, actor: actor, schedulesDirectFlag: false)
    }
}

extension SQLiteMailStore: NodeHostMailWriting {}

// The writer-core seeding store answers the host writes too.
extension CoreNodeMirrorStore: NodeHostMailWriting {}
#endif
