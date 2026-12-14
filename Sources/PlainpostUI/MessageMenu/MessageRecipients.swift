import SwiftUI

/// A message header's people: one quiet line under the sender ("to Me", "to Maria Chen, Me & 2
/// more") that opens the People list (`MessagePeopleList`): From, Reply-To, To and Cc, each person
/// with their whole address. The user's own addresses read "Me". The iPhone conversation and the
/// Mac reader both use it.
struct MessageRecipients: Equatable, Identifiable {
    struct Person: Equatable, Hashable, Identifiable {
        let name: String
        let address: String
        let isOwn: Bool

        /// One person per address, whatever its case.
        var id: String { address.lowercased() }

        /// "Maria Chen <maria@example.com>"; a bare address alone.
        var hasDistinctName: Bool { name.caseInsensitiveCompare(address) != .orderedSame }
    }

    struct Row: Equatable, Identifiable {
        let label: String
        let people: [Person]
        var id: String { label }
    }

    static let maximumSummaryNames = 2

    /// The message the people are on: their contact cards are picked from it.
    let messageID: String
    var id: String { messageID }
    /// Who sent it: the From row's person.
    let sender: Person
    /// "to Me, Maria Chen & 2 more"; nil when the message names no recipients.
    let summary: String?
    /// From, then Reply-To (only when it differs from From), To and Cc.
    let rows: [Row]

    init(message: ThreadMessageModel, ownAddresses: Set<String>) {
        let own = Set(ownAddresses.map { $0.lowercased() })
        func person(_ raw: String, displayName: String? = nil) -> Person {
            let address = MailSenderDisplay.address(raw)
            let isOwn = own.contains(address.lowercased())
            return Person(
                name: isOwn ? "Me" : MailSenderDisplay.name(displayName: displayName, address: raw),
                address: address,
                isOwn: isOwn
            )
        }
        func people(_ raws: [String]) -> [Person] {
            var seen = Set<String>()
            return raws.map { person($0) }.filter { seen.insert($0.id).inserted }
        }

        messageID = message.id
        let from = person(message.sender, displayName: message.senderDisplayName)
        sender = from
        let to = people(message.to)
        let cc = people(message.cc)
        var rows = [Row(label: "From", people: [from])]
        if let replyTo = message.replyTo.map({ person($0) }), replyTo.id != from.id {
            rows.append(Row(label: "Reply-To", people: [replyTo]))
        }
        if !to.isEmpty { rows.append(Row(label: "To", people: to)) }
        if !cc.isEmpty { rows.append(Row(label: "Cc", people: cc)) }
        self.rows = rows

        var seen = Set<String>()
        let everyone = (to + cc).filter { seen.insert($0.id).inserted }
        if everyone.isEmpty {
            summary = nil
        } else {
            let shown = everyone.prefix(Self.maximumSummaryNames).map(\.name).joined(separator: ", ")
            let more = everyone.count - Self.maximumSummaryNames
            summary = "to \(shown)" + (more > 0 ? " & \(more) more" : "")
        }
    }

    /// Whose card a tap on `person` opens: their address, the name the message gives them ("Me"
    /// for the user's own, over the address the card shows), and whether they sent this message,
    /// as only the sender's card offers Unsubscribe.
    func contact(_ person: Person) -> ContactPaneSender {
        ContactPaneSender(
            messageID: messageID,
            address: person.address,
            displayName: person.hasDistinctName ? person.name : nil,
            isMessageSender: person.id == sender.id,
            isOwn: person.isOwn
        )
    }

    /// The sender's card: the header's name and avatar open it.
    var senderContact: ContactPaneSender { contact(sender) }
}

/// What a message header's people open, set by the screen that shows the reader: the sender's or
/// a listed person's contact card, and (on the iPhone) the People sheet. A nil action leaves its
/// line plain text, as in the loading header.
struct MessagePeopleActions {
    var showContact: (@MainActor (ContactPaneSender) -> Void)?
    /// The iPhone's People sheet; the Mac's header opens its own popover on the line.
    var showPeople: (@MainActor (MessageRecipients) -> Void)?
}

extension EnvironmentValues {
    @Entry var messagePeopleActions = MessagePeopleActions()
}

/// The header line copy both apps share.
enum MessagePeopleCopy {
    static let title = "People"
    static let nameHint = "Shows this person's contact card"
    static let recipientsHint = "Shows everyone on this message"
    static let copyAddress = "Copy Address"
}

/// Everyone on one message, as its header's "to …" line opens them: From, Reply-To (when it
/// differs), To and Cc, each person as their avatar, their name ("Me" for the user's own) and
/// their whole address on its own line, which wraps rather than cut. A row opens that person's
/// contact card; its context menu copies the address. The iPhone shows it in the People sheet,
/// pushing the card inside it (`open` is nil there: rows are navigation links to the
/// `ContactPaneSender`); the Mac in a popover on the line, where a click opens the Contact pane.
struct MessagePeopleList: View {
    let recipients: MessageRecipients
    /// The Mac's click on a row; nil on the iPhone, whose rows push the card.
    var open: ((ContactPaneSender) -> Void)?

    var body: some View {
        #if os(iOS)
        List {
            ForEach(recipients.rows) { row in
                Section {
                    ForEach(row.people) { person in
                        NavigationLink(value: recipients.contact(person)) {
                            MessagePersonRow(person: person, showsChevron: false)
                        }
                        .modifier(PersonRowAccessibility(person: person))
                    }
                } header: {
                    Text(row.label).textCase(.uppercase)
                        .accessibilityIdentifier("people.section.\(row.label.lowercased())")
                }
            }
        }
        .accessibilityIdentifier("people.list")
        #else
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(Array(recipients.rows.enumerated()), id: \.element.id) { position, row in
                    Text(row.label)
                        .textCase(.uppercase)
                        .font(PlainpostTokens.Typography.caption.weight(.semibold))
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .padding(.horizontal, 16)
                        .padding(.top, position == 0 ? 12 : 14)
                        .padding(.bottom, 4)
                        .accessibilityAddTraits(.isHeader)
                        .accessibilityIdentifier("people.section.\(row.label.lowercased())")
                    ForEach(row.people) { person in
                        Button { open?(recipients.contact(person)) } label: {
                            MessagePersonRow(person: person, showsChevron: true)
                                .padding(.horizontal, 16)
                                .padding(.vertical, 6)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(MacPersonRowStyle())
                        .modifier(PersonRowAccessibility(person: person))
                    }
                }
            }
            .padding(.bottom, 10)
        }
        .frame(width: 340)
        .frame(maxHeight: 460)
        .fixedSize(horizontal: false, vertical: true)
        .accessibilityIdentifier("people.list")
        #endif
    }
}

/// A person's row: the avatar, the name over the whole address. The iPhone's list draws its own
/// chevron on a navigation link.
struct MessagePersonRow: View {
    let person: MessageRecipients.Person
    let showsChevron: Bool

    #if os(iOS)
    private let avatarSize: CGFloat = 36
    #else
    private let avatarSize: CGFloat = 28
    #endif

    var body: some View {
        HStack(alignment: .center, spacing: 12) {
            MailSenderAvatar(
                // "Me" for the user's own, as their card's avatar.
                sender: person.address, displayName: person.name, size: avatarSize, style: avatarStyle
            )
            .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                if person.hasDistinctName {
                    Text(person.name)
                        .font(nameFont)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
                // At its parts ("…@" / "northwind.example") on both apps, never mid-word.
                Text(verbatim: IdentifierLineBreaks.breakable(person.address))
                    .font(person.hasDistinctName ? addressFont : nameFont)
                    .foregroundStyle(person.hasDistinctName ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText)
                    .identifierWrapping()
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if showsChevron {
                Image(systemName: "chevron.right")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs).weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .accessibilityHidden(true)
            }
        }
    }

    private var avatarStyle: MailSenderAvatar.Style {
        #if os(iOS)
        .solid
        #else
        .tinted
        #endif
    }

    private var nameFont: Font {
        #if os(iOS)
        .body
        #else
        PlainpostTokens.Typography.body.weight(.medium)
        #endif
    }

    private var addressFont: Font {
        #if os(iOS)
        .subheadline
        #else
        PlainpostTokens.Typography.footnote
        #endif
    }
}

/// A person's row reads as one button ("Me, me@example.com") that opens their card; its
/// context menu copies the address.
private struct PersonRowAccessibility: ViewModifier {
    let person: MessageRecipients.Person

    func body(content: Content) -> some View {
        content
            .contextMenu {
                Button(MessagePeopleCopy.copyAddress, systemImage: "doc.on.doc") { MailClipboard.copy(person.address) }
            }
            .accessibilityLabel(person.hasDistinctName ? "\(person.name), \(person.address)" : person.address)
            .accessibilityHint(MessagePeopleCopy.nameHint)
            .accessibilityIdentifier("people.person.\(person.id)")
    }
}

#if os(macOS)
/// The popover's row: a quiet fill under the pointer and while pressed.
private struct MacPersonRowStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        MacPersonRowBody(configuration: configuration)
    }

    private struct MacPersonRowBody: View {
        let configuration: ButtonStyleConfiguration
        @State private var isHovered = false

        var body: some View {
            configuration.label
                .background(
                    (configuration.isPressed || isHovered) ? PlainpostTokens.Palette.softFill : Color.clear
                )
                .onHover { isHovered = $0 }
        }
    }
}
#endif

extension VerticalAlignment {
    private enum MessageHeaderNameLine: AlignmentID {
        static func defaultValue(in context: ViewDimensions) -> CGFloat { context[VerticalAlignment.center] }
    }

    /// A message header's avatar, time and "…" centre here: on the line between the sender's
    /// name and "to …" under it, wherever wrapping at large text puts the rest of the column.
    static let messageHeaderNameLine = VerticalAlignment(MessageHeaderNameLine.self)
}
