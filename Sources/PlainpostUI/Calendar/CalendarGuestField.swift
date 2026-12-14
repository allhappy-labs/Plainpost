import PlainpostCalendarPresentation
import SwiftUI

/// The guest field's state. Pure: chips committed, and what is being typed. Only chips are guests.
struct CalendarGuestEntry: Equatable {
    private(set) var chips: [String]
    var fragment = ""
    /// The names typed with addresses (`"Cy Dee" <cy@x.example>`), by lowercased address.
    private(set) var names: [String: String] = [:]

    init(guests: [String]) {
        chips = []
        for guest in guests { add(guest) }
    }

    /// What the draft holds. What is typed isn't a guest, and isn't judged, until it is committed.
    var addresses: [String] { chips }

    /// Who suggestions leave out.
    var excluded: Set<String> { Set(chips.map { $0.lowercased() }) }

    /// Typing. A comma or semicolon outside quotes commits what came before it, to the top
    /// suggestion when it isn't an address. A paste (more than one character at once) commits
    /// every entry it holds, quotes and line endings understood, and is never guessed at: a name
    /// in a pasted list stays a red chip rather than becoming some contact.
    mutating func type(_ text: String, top: (String) -> String? = { _ in nil }) {
        let isPaste = text.count > fragment.count + 1
        let normalized = text.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
        let parts = RecipientTokenModel.splitKeepingEmpties(normalized)
        var rest = parts.last ?? ""
        for part in parts.dropLast() { commit(part, top: isPaste ? { _ in nil } : top) }
        // A whole address pasted with nothing after it needs no separator.
        if isPaste, !rest.trimmingCharacters(in: .whitespaces).isEmpty, RecipientTokenModel.entries(inPart: rest).allSatisfy(\.isValid) {
            commit(rest, top: { _ in nil })
            rest = ""
        }
        fragment = rest
    }

    /// ↩, ⌘↩ or leaving the field.
    mutating func submit(top: (String) -> String? = { _ in nil }) {
        let typed = fragment
        fragment = ""
        commit(typed, top: top)
    }

    /// ⌫ with nothing typed.
    mutating func deleteBackward() {
        if fragment.isEmpty, !chips.isEmpty { chips.removeLast() }
    }

    mutating func remove(_ address: String) { chips.removeAll { $0 == address } }

    /// A chip back into the field, to fix it.
    mutating func edit(_ address: String) {
        guard chips.contains(address) else { return }
        submit()
        remove(address)
        fragment = address
    }

    mutating func add(_ address: String) {
        guard !excluded.contains(address.lowercased()) else { return }
        chips.append(address)
    }

    private mutating func commit(_ raw: String, top: (String) -> String?) {
        let part = raw.trimmingCharacters(in: .whitespaces)
        guard !part.isEmpty else { return }
        for token in RecipientTokenModel.entries(inPart: part) {
            let address = token.address.contains("@") ? token.address : top(token.address) ?? token.address
            add(address)
            if let name = token.name, !name.isEmpty { names[address.lowercased()] = name }
        }
    }
}

/// Which suggestion the keys are on (the Mac's ↑ ↓; ↩ takes it on both apps).
struct CalendarGuestSuggestionCursor: Equatable {
    var index = 0
    mutating func move(by offset: Int, count: Int) {
        guard count > 0 else { index = 0; return }
        index = min(max(index + offset, 0), count - 1)
    }
}

/// The form's guests as chips, on both apps, over the kit's `ChipTokenField` and the pure
/// `CalendarGuestEntry`. ↩ or a comma commits what is typed (the top suggestion when it isn't an
/// address), ⌫ on an empty field removes the last chip (Mac), and a pasted list becomes a chip
/// each. Whatever is left when the field loses the keys, and is an address, is a guest.
struct CalendarGuestField: View {
    @Binding var guests: [String]
    @ObservedObject var suggestions: RecipientSuggestionProvider
    /// The form's handle on what is typed here.
    var model: CalendarEventCreateModel?
    @State private var entry = CalendarGuestEntry(guests: [])
    @State private var names: [String: String] = [:]
    @State private var isFocused = false
    @State private var cursor = CalendarGuestSuggestionCursor()
    @State private var listClosed = false

    /// How many suggestions show: the Mac's list has room for more.
    static var suggestionLimit: Int {
        #if os(macOS)
        8
        #else
        5
        #endif
    }

    private var matches: [RecipientSuggestion] {
        let typed = entry.fragment.trimmingCharacters(in: .whitespaces)
        guard isFocused, !listClosed, !typed.isEmpty else { return [] }
        return suggestions.suggestions(matching: typed, excluding: entry.excluded, limit: Self.suggestionLimit)
    }

    private func top(_ typed: String) -> String? {
        suggestions.suggestions(matching: typed, excluding: entry.excluded, limit: 1).first?.address
    }

    private var tokens: [ChipToken] {
        entry.chips.map { address in
            let key = address.lowercased()
            let shown = names[key] ?? entry.names[key] ?? model?.guestNames[key] ?? suggestions.knownNames(for: address).first ?? address
            return ChipToken(
                id: address, title: RecipientTokenField<Int, EmptyView>.short(shown), value: address,
                isValid: CalendarEventDraft.isValidGuest(address))
        }
    }

    var body: some View {
        ChipTokenField(
            tokens: tokens,
            text: entry.fragment,
            placeholder: "Add guests",
            accessibilityLabel: "Guests",
            identifier: "calendar.create.guests",
            events: ChipTokenFieldEvents(
                changed: { value in
                    listClosed = false
                    cursor = .init()
                    change { $0.type(value, top: top) }
                },
                submit: {
                    if let chosen = matches[safe: cursor.index] { choose(chosen) } else { change { $0.submit(top: top) } }
                },
                accept: {
                    guard let chosen = matches[safe: cursor.index] else { return false }
                    choose(chosen)
                    return true
                },
                move: { cursor.move(by: $0, count: matches.count); return !matches.isEmpty },
                deleteBackward: { change { $0.deleteBackward() } },
                edit: { token in change { $0.edit(token.value) } },
                remove: { token in change { $0.remove(token.value) } },
                focusChanged: { focused in
                    isFocused = focused
                    if focused {
                        Task { await suggestions.prepareContactsIfNeeded() }
                    } else if entry.fragment.contains("@") {
                        change { $0.submit() }
                    }
                }
            )
        ) {
            if !matches.isEmpty {
                RecipientSuggestionList(suggestions: matches, choose: choose, highlighted: cursor.index)
            }
        }
        .onAppear {
            entry = CalendarGuestEntry(guests: guests)
            installHooks()
        }
        // Only a change from elsewhere (the form dropping an own address) resets the field.
        .onChange(of: guests) { _, value in
            if value != entry.addresses { entry = CalendarGuestEntry(guests: value) }
        }
        // The closures read the field as it is when Save or Esc runs them.
        .onChange(of: entry) { _, _ in installHooks() }
        .onChange(of: isFocused) { _, _ in installHooks() }
        .onChange(of: listClosed) { _, _ in installHooks() }
    }

    private func installHooks() {
        model?.commitTypedGuests = { change { $0.submit(top: top) } }
        model?.closeGuestSuggestions = {
            guard !matches.isEmpty else { return false }
            listClosed = true
            return true
        }
    }

    private func choose(_ suggestion: RecipientSuggestion) {
        if let name = suggestion.name { names[suggestion.address.lowercased()] = name }
        cursor = .init()
        change {
            $0.fragment = ""
            $0.add(suggestion.address)
        }
    }

    private func change(_ edit: (inout CalendarGuestEntry) -> Void) {
        var next = entry
        edit(&next)
        entry = next
        model?.hasTypedGuest = !next.fragment.isEmpty
        if guests != next.addresses { guests = next.addresses }
    }
}

private extension Array {
    subscript(safe index: Int) -> Element? { indices.contains(index) ? self[index] : nil }
}
