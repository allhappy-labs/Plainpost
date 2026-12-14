import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// A Direct account's reminders on this device (P6-d1g's `SnoozedMessages`): the live `directSnooze` and
/// `directRemind` jobs with the messages each holds. Both apps read it through their own reader core (it is a
/// read, so the Mac's core channel doesn't admit it).
extension CoreReadClient {
    public func snoozedMessages(accountID: AccountID? = nil) throws -> [CoreAPIV1.CoreDirectSnooze] {
        guard case .snoozedMessagesResult(let result) = try call(.snoozedMessages(.init(accountID: accountID?.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.snoozes
    }
}
