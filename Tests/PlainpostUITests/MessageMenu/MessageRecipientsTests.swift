import PlainpostCore
import XCTest
@testable import PlainpostUI

final class MessageRecipientsTests: XCTestCase {
    private func message(
        sender: String = "Galaxus <noreply@notifications.galaxus.ch>",
        replyTo: String? = nil,
        to: [String] = [],
        cc: [String] = []
    ) -> ThreadMessageModel {
        ThreadMessageModel(id: "m1", sender: sender, replyTo: replyTo, body: .plainText(""), to: to, cc: cc)
    }

    func testOwnAddressReadsMe() {
        let recipients = MessageRecipients(
            message: message(to: ["oleg.olhapi@gmail.com"]), ownAddresses: ["Oleg.Olhapi@gmail.com"]
        )
        XCTAssertEqual(recipients.summary, "to Me")
        XCTAssertEqual(recipients.rows.map(\.label), ["From", "To"])
        XCTAssertEqual(recipients.rows[0].people, [
            .init(name: "Galaxus", address: "noreply@notifications.galaxus.ch", isOwn: false)
        ])
        XCTAssertEqual(recipients.rows[1].people, [.init(name: "Me", address: "oleg.olhapi@gmail.com", isOwn: true)])
    }

    func testSummaryNamesTwoAndCountsTheRestOnce() {
        let recipients = MessageRecipients(
            message: message(
                to: ["Maria Chen <maria@x.example>", "me@x.example", "Tom <tom@x.example>"],
                cc: ["MARIA@x.example", "c@x.example"]
            ),
            ownAddresses: ["me@x.example"]
        )
        XCTAssertEqual(recipients.summary, "to Maria Chen, Me & 2 more")
        XCTAssertEqual(recipients.rows.map(\.label), ["From", "To", "Cc"])
        XCTAssertEqual(recipients.rows[2].people.map(\.address), ["MARIA@x.example", "c@x.example"])
    }

    func testReplyToShowsOnlyWhenItDiffers() {
        let same = MessageRecipients(
            message: message(replyTo: "noreply@notifications.galaxus.ch", to: ["a@x.example"]), ownAddresses: []
        )
        XCTAssertEqual(same.rows.map(\.label), ["From", "To"])
        let other = MessageRecipients(
            message: message(replyTo: "Help <help@galaxus.ch>", to: ["a@x.example"]), ownAddresses: []
        )
        XCTAssertEqual(other.rows.map(\.label), ["From", "Reply-To", "To"])
    }

    func testNoRecipientsHasNoSummary() {
        let recipients = MessageRecipients(message: message(), ownAddresses: [])
        XCTAssertNil(recipients.summary)
        XCTAssertEqual(recipients.rows.map(\.label), ["From"])
    }

    func testBareAddressHasNoSeparateName() {
        let person = MessageRecipients(message: message(to: ["a@x.example"]), ownAddresses: []).rows[1].people[0]
        XCTAssertEqual(person.name, "a@x.example")
        XCTAssertFalse(person.hasDistinctName)
    }

    /// The People list: From, Reply-To (only when it differs), To and Cc; the user's own
    /// address reads "Me" with the address itself on its row, as the owner checks which of
    /// their accounts a mail went to.
    func testPeopleListGroupsEveryoneAndShowsTheOwnAddress() {
        let recipients = MessageRecipients(
            message: message(
                replyTo: "Help <help@galaxus.ch>",
                to: ["Oleg <work@olhapi.example>", "Maria Chen <maria@x.example>"],
                cc: ["tom@x.example"]
            ),
            ownAddresses: ["WORK@olhapi.example", "home@olhapi.example"]
        )
        XCTAssertEqual(recipients.rows.map(\.label), ["From", "Reply-To", "To", "Cc"])
        let me = recipients.rows[2].people[0]
        XCTAssertEqual(me, .init(name: "Me", address: "work@olhapi.example", isOwn: true))
        XCTAssertTrue(me.hasDistinctName, "the row shows \"Me\" over the address")
        XCTAssertEqual(recipients.summary, "to Me, Maria Chen & 1 more", "the line under the sender stays as it was")
    }

    /// Whose card each row opens, and what that card may offer: Unsubscribe only for the
    /// message's sender, no sender actions for the user's own address.
    func testEachPersonOpensTheirOwnCard() {
        let recipients = MessageRecipients(
            message: message(replyTo: "Help <help@galaxus.ch>", to: ["me@x.example", "Maria Chen <maria@x.example>"]),
            ownAddresses: ["me@x.example"]
        )
        let sender = recipients.senderContact
        XCTAssertEqual(sender, ContactPaneSender(
            messageID: "m1", address: "noreply@notifications.galaxus.ch", displayName: "Galaxus",
            isMessageSender: true, isOwn: false
        ))
        XCTAssertTrue(sender.offersUnsubscribe)
        XCTAssertEqual(sender.ruleAddress, "noreply@notifications.galaxus.ch")

        let replyTo = recipients.contact(recipients.rows[1].people[0])
        XCTAssertFalse(replyTo.isMessageSender, "Reply-To isn't who sent it")
        XCTAssertFalse(replyTo.offersUnsubscribe)
        XCTAssertEqual(replyTo.ruleAddress, "help@galaxus.ch", "anyone else can still be muted or pinned")

        let maria = recipients.contact(recipients.rows[2].people[1])
        XCTAssertEqual(maria.displayName, "Maria Chen")
        XCTAssertFalse(maria.offersUnsubscribe)

        let me = recipients.contact(recipients.rows[2].people[0])
        XCTAssertTrue(me.isOwn)
        XCTAssertEqual(me.displayName, "Me", "the card reads \"Me\" over the address")
        XCTAssertNil(me.ruleAddress, "no Mute or splits for the user's own address")
        XCTAssertFalse(me.offersUnsubscribe)
        XCTAssertNotEqual(me.id, maria.id)
    }

    /// The user writing from one of their own addresses: their card offers nothing to do.
    func testOwnSenderHasNoSenderActions() {
        let sent = MessageRecipients(message: message(sender: "Oleg <me@x.example>", to: ["a@x.example"]), ownAddresses: ["me@x.example"])
        XCTAssertEqual(sent.sender.name, "Me")
        XCTAssertFalse(sent.senderContact.offersUnsubscribe)
        XCTAssertNil(sent.senderContact.ruleAddress)
    }
}
