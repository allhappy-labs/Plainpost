import PlainpostCalendarPresentation
import SwiftUI
import PlainpostNodeTransport

/// An event's details, the same on both apps: the Mac's popover, the iPhone's sheet. The calendar's colour beside the
/// title; a card of when, where, the calendar and the organizer; Join; the answer in a card of its own, its buttons
/// across it; the notes; then the buttons, sharing the width. Everything spans the details' width, so nothing hangs
/// off the leading edge. What shows is decided in `CalendarEventDetails`.
struct CalendarEventPopover: View {
    let event: NodeCalendarEvent
    let calendarName: String
    let calendar: Calendar
    /// The calendar's colour.
    var tint: Color = PlainpostTokens.Palette.accent
    /// The calendar's account address; empty when unknown.
    var account: String = ""
    var openThread: ((String, String) -> Void)?
    var edit: (() -> Void)?
    var backToThread: (() -> Void)?
    /// Linked invitation responses, driven through the thread invitation model.
    var responses: ThreadInvitationViewModel?
    /// A Google invitation answered as its own event, with no invitation email to answer it from.
    var answering: CalendarEventAnswers.Target?
    /// Opens the email this event was made from; nil when there is none on this device.
    var openEmail: (() -> Void)?
    /// Opens a meeting link, a map or the provider's page. The default browser: a Meet or Zoom app may claim the
    /// link from there.
    var openLink: @MainActor (URL) -> Void = { _ = CalendarSettingsModel.openInDefaultBrowser($0) }
    /// The popover's width; nil fills a sheet.
    var width: CGFloat? = 340
    @ScaledMetric(relativeTo: .body) private var iconColumn: CGFloat = 20

    var body: some View {
        let own = [account, event.attendeeAddress].filter { !$0.isEmpty }
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            header
            CalendarDetailCard {
                whenRow
                if let place = CalendarEventDetails.place(event) { locationRow(place) }
                calendarRow
                if let organizer = CalendarEventDetails.organizer(event, own: own) { organizerRow(organizer) }
                // An answer that can't be given from here is one more line about the event.
                if responses == nil, answering == nil, let response = CalendarEventDetails.response(event, own: own) {
                    responseRow(response, shown: event.response)
                }
            }
            if let meeting = CalendarEventDetails.meeting(event) { join(meeting) }
            answers(own: own)
            let notes = CalendarEventDetails.notes(event.notes)
            if !notes.isEmpty { CalendarDetailCard { CalendarEventNotes(text: notes, iconColumn: iconColumn) } }
            actions
            if !event.disabledReason.isEmpty {
                Text(event.disabledReason)
                    .font(PlainpostTokens.Typography.caption)
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xl)
        .padding(.top, Self.topPadding)
        .padding(.bottom, PlainpostTokens.Spacing.xl)
        .frame(width: width, alignment: .leading).frame(maxWidth: width == nil ? .infinity : nil, alignment: .leading)
        .foregroundStyle(PlainpostTokens.Palette.primaryText)
        .accessibilityElement(children: .contain)
    }

    /// The sheet's navigation bar is already above the title on the iPhone.
    private static var topPadding: CGFloat {
        #if os(iOS)
        PlainpostTokens.Spacing.xs
        #else
        PlainpostTokens.Spacing.xl
        #endif
    }

    private static var titleFont: Font {
        #if os(iOS)
        PlainpostTokens.Typography.readerSubject
        #else
        PlainpostTokens.Typography.sheetTitle
        #endif
    }

    /// The calendar's colour as a bar beside the title; Cancelled and Repeats under it.
    private var header: some View {
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.m) {
            RoundedRectangle(cornerRadius: 2, style: .continuous)
                .fill(event.cancelled ? PlainpostTokens.Palette.secondaryText : tint)
                .frame(width: 4)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                Text(CalendarText.title(event))
                    .font(Self.titleFont)
                    .strikethrough(event.cancelled)
                    .foregroundStyle(event.cancelled ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("calendar.popover.title")
                if event.cancelled || event.recurring {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        if event.cancelled { PlainpostChip(text: "Cancelled", style: .status(.error), systemImage: "xmark.circle") }
                        if event.recurring { PlainpostChip(text: "Repeats", systemImage: "repeat") }
                    }
                }
            }
        }
        .fixedSize(horizontal: false, vertical: true)
    }

    private var whenRow: some View {
        let when = CalendarEventDetails.when(event: event, calendar: calendar)
        return row("clock") {
            Text(when.day).font(PlainpostTokens.Typography.body)
            if !when.time.isEmpty {
                Text(when.time).font(PlainpostTokens.Typography.callout).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
            if let zone = when.zone {
                Text(zone).font(PlainpostTokens.Typography.footnote).foregroundStyle(PlainpostTokens.Palette.tertiaryText)
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("calendar.popover.when")
    }

    @ViewBuilder
    private func locationRow(_ place: String) -> some View {
        if let maps = CalendarEventDetails.mapsURL(place) {
            Button { openLink(maps) } label: {
                row("mappin.and.ellipse") {
                    Text(place).font(PlainpostTokens.Typography.body).foregroundStyle(PlainpostTokens.Palette.accent)
                        .multilineTextAlignment(.leading)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help("Show in Maps")
            .accessibilityLabel("Location: " + place)
            .accessibilityHint("Shows it in Maps")
            .accessibilityIdentifier("calendar.popover.location")
        } else {
            row("mappin.and.ellipse") { Text(place).font(PlainpostTokens.Typography.body).textSelection(.enabled) }
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier("calendar.popover.location")
        }
    }

    /// Where it goes, in plain sight under the button: the link comes from outside.
    private func join(_ meeting: CalendarEventDetails.Meeting) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            Button { openLink(meeting.url) } label: {
                Label(meeting.title, systemImage: "video.fill")
            }
            .buttonStyle(.plainpost(.primary, fillsWidth: true))
            .help(meeting.url.absoluteString)
            .accessibilityIdentifier("calendar.popover.join")
            Text(meeting.url.host ?? "")
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .lineLimit(1)
                .frame(maxWidth: .infinity)
        }
    }

    /// The calendar's name, and its account under it when that isn't the same address (a Google account's own
    /// calendar is named after it).
    private var calendarRow: some View {
        let line = CalendarEventDetails.calendarLine(name: calendarName, account: account)
        return CalendarDetailRow(iconColumn: iconColumn) {
            Image(systemName: "circle.fill")
                .font(PlainpostTokens.Typography.caption)
                .imageScale(.small)
                .foregroundStyle(tint)
        } content: {
            CalendarDetailText(line.name).font(PlainpostTokens.Typography.body)
            if let other = line.account {
                CalendarDetailText(other).font(PlainpostTokens.Typography.footnote).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityLabel("Calendar: " + line.name + (line.account.map { ", " + $0 } ?? ""))
        .accessibilityIdentifier("calendar.popover.calendar")
    }

    private func organizerRow(_ organizer: String) -> some View {
        row("person") {
            Text("Organized by").font(PlainpostTokens.Typography.footnote).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            CalendarDetailText(organizer).font(PlainpostTokens.Typography.body).textSelection(.enabled)
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("Organized by " + organizer)
    }

    /// The user's answer, in a card of its own with Accept, Maybe and Decline across it, when it can be answered from
    /// here.
    @ViewBuilder
    private func answers(own: [String]) -> some View {
        if let answering {
            CalendarDetailCard {
                CalendarEventAnswerRows(model: answering.model, connection: answering.connection, event: event, own: own, account: account, iconColumn: iconColumn)
            }
        } else if let responses {
            // Its own card: it may have nothing to show until its invitation is read.
            CalendarEventResponses(model: responses, event: event)
        }
    }

    private func responseRow(_ response: String, shown: NodeCalendarParticipation) -> some View {
        CalendarEventResponseRow(response: response, shown: shown, invitedAs: CalendarEventDetails.invitedAs(event, account: account), iconColumn: iconColumn)
    }

    @ViewBuilder
    private var actions: some View {
        let actions = CalendarEventDetails.actions(
            event, canEdit: edit != nil, opensEmail: openEmail != nil, opensThread: openThread != nil, goesBack: backToThread != nil)
        if !actions.isEmpty {
            #if os(iOS)
            // An iPhone's details: one under another, each the full width.
            VStack(spacing: PlainpostTokens.Spacing.s) { actionButtons(actions) }
            #else
            CalendarEqualRow(spacing: PlainpostTokens.Spacing.s) { actionButtons(actions) }
            #endif
        }
    }

    private func actionButtons(_ actions: [CalendarEventDetails.Action]) -> some View {
        ForEach(actions, id: \.title) { action in
            Button { perform(action) } label: { Label(action.title, systemImage: action.systemImage).lineLimit(1) }
                .buttonStyle(.plainpost(.secondary, fillsWidth: true))
                .accessibilityLabel(action.accessibilityLabel)
                .accessibilityIdentifier(Self.identifier(action))
        }
    }

    private func perform(_ action: CalendarEventDetails.Action) {
        switch action {
        case .edit: edit?()
        case let .openProvider(_, url): openLink(url)
        case .openEmail: openEmail?()
        case .showThread: openThread?(event.threadID, event.messageID)
        case .backToThread: backToThread?()
        }
    }

    private static func identifier(_ action: CalendarEventDetails.Action) -> String {
        switch action {
        case .edit: "calendar.popover.edit"
        case .openProvider: "calendar.popover.provider"
        case .openEmail: "calendar.popover.openEmail"
        case .showThread: "calendar.popover.thread"
        case .backToThread: "calendar.popover.back"
        }
    }

    /// A details row: its glyph in a column of its own, the lines beside it.
    private func row<Content: View>(_ symbol: String, @ViewBuilder content: () -> Content) -> some View {
        CalendarDetailRow(symbol, iconColumn: iconColumn, content: content)
    }

    /// The event's meeting link, when it is one a browser can safely be sent to.
    static func joinURL(_ event: NodeCalendarEvent) -> URL? {
        CalendarEventDetails.meeting(event)?.url
    }
    static func status(_ event: NodeCalendarEvent) -> String {
        if event.cancelled { return "Cancelled" }
        switch event.response { case .needsAction: return "Needs response"; case .accepted: return "Accepted"; case .tentative: return "Maybe"; case .declined: return "Declined"; case .none: return "No response status" }
    }
    static func timeLabel(event: NodeCalendarEvent, calendar: Calendar) -> String {
        timeLabel(start: event.start, end: event.end, calendar: calendar)
    }
    static func timeLabel(start startTime: NodeCalendarTime, end endTime: NodeCalendarTime, calendar: Calendar) -> String {
        let formatter = DateFormatter(); formatter.locale = Locale(identifier: "en_US"); formatter.timeZone = calendar.timeZone
        formatter.dateFormat = startTime.kind == .date ? "EEEE, MMMM d" : "EEEE, MMMM d, HH:mm"
        // A span the core refuses for its end alone still shows the start it reads.
        let times = CalendarTimes.resolve(start: startTime, end: endTime, calendar: calendar)
        let startDate = times?.start ?? CalendarTimes.instant(startTime, calendar: calendar), endDate = times?.end
        let start = startDate.map(formatter.string) ?? startTime.value
        var end = endDate.map(formatter.string) ?? endTime.value
        if startTime.kind != .date {
            // The same day isn't said twice, and the zone is named only when it isn't this device's.
            if let startDate, let endDate, calendar.isDate(startDate, inSameDayAs: endDate) {
                formatter.dateFormat = "HH:mm"
                end = formatter.string(from: endDate)
            }
            let zone = calendar.timeZone.identifier == TimeZone.current.identifier ? "" : " · " + zoneName(calendar.timeZone.identifier)
            return start + " – " + end + zone
        }
        // An all-day end is the day after the last one.
        guard let first = startDate, let after = endDate,
              let last = calendar.date(byAdding: .day, value: -1, to: after), last > first else { return "All day · " + start }
        return "All day · " + start + " – " + formatter.string(from: last)
    }
    /// "Central European Time", not "Europe/Zurich" or "GMT+1".
    static func zoneName(_ identifier: String) -> String {
        TimeZone(identifier: identifier)?.localizedName(for: .generic, locale: Locale(identifier: "en_US")) ?? identifier.replacingOccurrences(of: "_", with: " ")
    }
    static func accessibilityLabel(event: NodeCalendarEvent, calendarName: String, calendar: Calendar) -> String {
        // No response status is nothing to read out.
        let answer = event.response == .none && !event.cancelled ? nil : status(event)
        return ([CalendarText.title(event), calendarName, timeLabel(event: event, calendar: calendar)] + [answer].compactMap { $0 }).joined(separator: ", ")
    }
}

/// An event's notes, links tappable, folded to a few lines with More.
private struct CalendarEventNotes: View {
    let text: String
    let iconColumn: CGFloat
    @State private var unfolded = false

    var body: some View {
        let folds = CalendarEventDetails.notesFold(text)
        HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
            Image(systemName: "text.alignleft")
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: iconColumn)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                Text(CalendarEventDetails.linked(text))
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .tint(PlainpostTokens.Palette.accent)
                    .lineLimit(folds && !unfolded ? CalendarEventDetails.collapsedLines : nil)
                    .fixedSize(horizontal: false, vertical: true)
                    .textSelection(.enabled)
                    .accessibilityLabel("Notes: " + text)
                    .accessibilityIdentifier("calendar.popover.notes")
                if folds {
                    Button(unfolded ? "Less" : "More") { unfolded.toggle() }
                        .buttonStyle(.plainpost(.link, size: .small))
                        .accessibilityIdentifier("calendar.popover.notes.more")
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
    }
}

/// Accept, Maybe and Decline for an attendee event with a linked invitation.
/// Availability, destination and durable status come from the invitation card.
struct CalendarEventResponses: View {
    @ObservedObject var model: ThreadInvitationViewModel
    let event: NodeCalendarEvent
    var body: some View {
        let card = CalendarWeekViewModel.responseCard(for: event, in: model)
        VStack(alignment: .leading, spacing: 0) {
            if let card {
                CalendarDetailCard {
                    if let status = ThreadInvitationPresentation.status(card) {
                        Text(status).font(PlainpostTokens.Typography.body).accessibilityLabel("Response status: " + status)
                    }
                    if case .respond = card.availability {
                        CalendarAnswerButtons(
                            selected: ThreadInvitationPresentation.selectedResponse(card),
                            canAnswer: { ThreadInvitationViewModel.canRespond(card, response: $0) }
                        ) { value in Task { await model.respond(invitation: card.invitation, response: value) } }
                    } else if case let .explanation(text) = card.availability {
                        Text(text).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                    if let message = card.message ?? model.reachabilityMessage {
                        Text(message).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                }
            }
        }
        .task(id: event.messageID) { await model.prepare(messageIDs: [event.messageID]) }
        // A container, so that its buttons keep their own identifiers.
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("calendar.popover.responses")
    }
}

/// Buttons side by side in equal shares of the width while every title fits its share; one under another, each the
/// full width, when one doesn't ("Open in Google Calendar" beside Edit on a phone). Never truncated.
struct CalendarEqualRow: Layout {
    var spacing: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? subviews.reduce(0) { $0 + $1.sizeThatFits(.unspecified).width } + gaps(subviews)
        if let share = share(width, subviews) {
            let height = subviews.map { $0.sizeThatFits(ProposedViewSize(width: share, height: nil)).height }.max() ?? 0
            return CGSize(width: width, height: height)
        }
        let heights = subviews.map { $0.sizeThatFits(ProposedViewSize(width: width, height: nil)).height }
        return CGSize(width: width, height: heights.reduce(0, +) + gaps(subviews))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        if let share = share(bounds.width, subviews) {
            var x = bounds.minX
            for subview in subviews {
                subview.place(at: CGPoint(x: x, y: bounds.minY), proposal: ProposedViewSize(width: share, height: bounds.height))
                x += share + spacing
            }
        } else {
            var y = bounds.minY
            for subview in subviews {
                let height = subview.sizeThatFits(ProposedViewSize(width: bounds.width, height: nil)).height
                subview.place(at: CGPoint(x: bounds.minX, y: y), proposal: ProposedViewSize(width: bounds.width, height: height))
                y += height + spacing
            }
        }
    }

    /// Each one's share of the row, when every title fits in it.
    private func share(_ width: CGFloat, _ subviews: Subviews) -> CGFloat? {
        guard !subviews.isEmpty else { return nil }
        let share = (width - gaps(subviews)) / CGFloat(subviews.count)
        let widest = subviews.map { $0.sizeThatFits(.unspecified).width }.max() ?? 0
        return widest <= share ? share : nil
    }

    private func gaps(_ subviews: Subviews) -> CGFloat { spacing * CGFloat(max(subviews.count - 1, 0)) }
}

/// A group of the details on a quiet fill, as wide as the details: what keeps them from leaning on the leading edge.
struct CalendarDetailCard<Content: View>: View {
    let content: Content
    init(@ViewBuilder content: () -> Content) { self.content = content() }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) { content }
            .padding(PlainpostTokens.Spacing.m)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Self.fill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
    }

    /// The iPhone's secondary background on the sheet's; a soft fill on the Mac's popover.
    private static var fill: Color {
        #if os(iOS)
        PlainpostTokens.Palette.cardFill
        #else
        PlainpostTokens.Palette.softFill
        #endif
    }
}

/// A details row, the same for every line of the details: its glyph centred in a column of its own, on the first
/// line's baseline; the lines beside it on one leading edge.
struct CalendarDetailRow<Glyph: View, Content: View>: View {
    let iconColumn: CGFloat
    let glyph: Glyph
    let content: Content

    init(iconColumn: CGFloat, @ViewBuilder glyph: () -> Glyph, @ViewBuilder content: () -> Content) {
        self.iconColumn = iconColumn
        self.glyph = glyph()
        self.content = content()
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
            glyph.frame(width: iconColumn).accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) { content }
                .frame(maxWidth: .infinity, alignment: .leading)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}

extension CalendarDetailRow where Glyph == AnyView {
    init(_ symbol: String, iconColumn: CGFloat, tint: Color = PlainpostTokens.Palette.secondaryText, @ViewBuilder content: () -> Content) {
        self.init(iconColumn: iconColumn, glyph: {
            AnyView(Image(systemName: symbol).font(PlainpostTokens.Typography.callout).foregroundStyle(tint))
        }, content: content)
    }
}

/// A details line: words wrap. One token (an address, a link) keeps to one line on the Mac and loses its middle, never
/// broken with a hyphen ("gmail.-com"); an iPhone's details are narrow, so there it wraps whole onto a second line
/// rather than losing its middle.
struct CalendarDetailText: View {
    let text: String
    init(_ text: String) { self.text = text }

    var body: some View {
        if CalendarEventDetails.isUnbreakable(text) {
            #if os(iOS)
            Text(identifier: text).identifierWrapping()
            #else
            Text(verbatim: text).lineLimit(1).truncationMode(.middle).allowsTightening(true)
            #endif
        } else {
            Text(verbatim: text)
        }
    }
}

/// "Needs your response" (or the answer), and who the invitation went to when that isn't the account.
struct CalendarEventResponseRow: View {
    let response: String
    let shown: NodeCalendarParticipation
    let invitedAs: String?
    let iconColumn: CGFloat

    var body: some View {
        CalendarDetailRow(shown == .needsAction ? "questionmark.circle" : "checkmark.circle", iconColumn: iconColumn) {
            Text(response).font(PlainpostTokens.Typography.body)
                .foregroundStyle(shown == .needsAction ? PlainpostTokens.Palette.statusWarning : PlainpostTokens.Palette.primaryText)
            if let invitedAs {
                CalendarDetailText("Invited as " + invitedAs).font(PlainpostTokens.Typography.footnote).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("calendar.popover.response")
    }
}

/// Accept, Maybe and Decline, the selected one filled, sharing the width like a segmented control while each title fits
/// its share, else one under another, never wrapped mid-word: the same buttons for a linked invitation and a Google
/// event. An iPhone keeps the one row only at the default text size and smaller; larger text stacks them.
struct CalendarAnswerButtons: View {
    let selected: NodeCalendarParticipation?
    let canAnswer: (NodeCalendarParticipation) -> Bool
    let answer: (NodeCalendarParticipation) -> Void
    @Environment(\.dynamicTypeSize) private var typeSize

    /// Whether the three stack whatever the width: an iPhone above the default text size.
    static func stacks(_ typeSize: DynamicTypeSize) -> Bool {
        #if os(iOS)
        typeSize > .large
        #else
        false
        #endif
    }

    var body: some View {
        if Self.stacks(typeSize) {
            VStack(spacing: PlainpostTokens.Spacing.s) { buttons }
        } else {
            CalendarEqualRow(spacing: PlainpostTokens.Spacing.s) { buttons }
        }
    }

    @ViewBuilder private var buttons: some View {
        button("Accept", .accepted)
        button("Maybe", .tentative)
        button("Decline", .declined)
    }

    private func button(_ title: String, _ value: NodeCalendarParticipation) -> some View {
        let isSelected = selected == value
        return Button(title) { answer(value) }
            .buttonStyle(.plainpost(isSelected ? .primary : .secondary, size: .small, fillsWidth: true, reachesHitTarget: true))
            .disabled(!canAnswer(value))
            .accessibilityValue(isSelected ? "Selected" : "")
            .accessibilityIdentifier("calendar.popover.respond." + value.rawValue)
    }
}

/// A Google event's answer, given from its details: the response line, then the buttons across the card.
struct CalendarEventAnswerRows: View {
    @ObservedObject var model: CalendarEventAnswers
    let connection: NodeCalendarConnection
    let event: NodeCalendarEvent
    let own: [String]
    let account: String
    let iconColumn: CGFloat

    var body: some View {
        let shown = model.shownResponse(event)
        let state = model.state(event)
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            if let response = CalendarEventDetails.response(event, own: own, shown: shown) {
                CalendarEventResponseRow(response: response, shown: shown, invitedAs: CalendarEventDetails.invitedAs(event, account: account), iconColumn: iconColumn)
            }
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                CalendarAnswerButtons(selected: model.selected(event), canAnswer: { model.canAnswer(event, $0) }) { value in
                    Task { await model.respond(event, connection: connection, response: value) }
                }
                if let message = state.message {
                    Text(message).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("calendar.popover.responses")
    }
}
