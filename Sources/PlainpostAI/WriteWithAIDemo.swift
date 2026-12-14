import Foundation
import PlainpostCore

/// Onboarding's "Write with AI" demo: a short canned thread (a prospective client asking for
/// availability, a rough quote and a call), answered by the chosen provider through the same
/// prompt as every reply draft, so the profile shows in the reply. No mail of the user's is
/// involved. Everything here is pure and shared by both apps.
public enum WriteWithAIDemo {
    /// One message of the sample thread.
    public struct Message: Equatable, Sendable, Identifiable {
        public let id: String
        public let senderName: String
        public let senderAddress: String
        /// The user's own message (shown as "You").
        public let isFromUser: Bool
        public let sentAt: Date
        /// What the message says, without the sender's sign-off.
        public let body: String
        /// The sender's sign-off (their first name), if they signed.
        public let signature: String?

        /// The message as sent, sign-off included: what the prompt carries.
        public var fullText: String { signature.map { "\(body)\n\n\($0)" } ?? body }

        /// The body on one line without its greeting, for a collapsed row.
        public var preview: String {
            var paragraphs = body.components(separatedBy: "\n\n")
            if paragraphs.count > 1, paragraphs[0].hasPrefix("Hi") { paragraphs.removeFirst() }
            return WriteWithAIDemo.clean(paragraphs.joined(separator: " "))
        }
    }

    /// The sample thread: its subject and messages, oldest first. The last one is answered.
    public struct Thread: Equatable, Sendable {
        public let subject: String
        public let messages: [Message]

        public var latest: Message { messages[messages.count - 1] }
        public var earlier: [Message] { Array(messages.dropLast()) }
    }

    /// The tones the demo offers, in order: the reply tones every draft uses.
    public static let tones: [DraftTone] = [.friendly, .formal, .concise]
    public static let defaultTone: DraftTone = .friendly

    public static let subject = "Spring launch: availability and a rough quote"
    public static let clientName = "Dana Reyes"
    public static let clientAddress = "dana.reyes@example.com"
    /// The user's address in the sample; never sent anywhere.
    static let userAddress = "you@example.com"

    /// The thread, addressed to the user by first name and naming their company when the profile
    /// has them; a neutral greeting and "you" otherwise.
    public static func thread(profile: WriterProfile?, now: Date) -> Thread {
        let first = firstName(profile?.name ?? "")
        let company = clean(profile?.company ?? "")
        let hi = first.isEmpty ? "Hi there," : "Hi \(first),"
        let recommended = company.isEmpty
            ? "Priya Shah at Lumen recommended you and said you were a joy to work with."
            : "Priya Shah at Lumen recommended \(company) and said your team was a joy to work with."
        let userName = clean(profile?.name ?? "")
        let hour: TimeInterval = 3_600
        let messages = [
            Message(
                id: "demo-1", senderName: clientName, senderAddress: clientAddress, isFromUser: false,
                sentAt: now.addingTimeInterval(-50 * hour),
                body: "\(hi)\n\n\(recommended) We're launching a new product line this spring and are looking for outside help. Would you have time to talk?",
                signature: "Dana"
            ),
            Message(
                id: "demo-2", senderName: userName.isEmpty ? "You" : userName, senderAddress: userAddress, isFromUser: true,
                sentAt: now.addingTimeInterval(-26 * hour),
                body: "Hi Dana,\n\nThanks for getting in touch, and glad Priya sent you our way. Happy to talk. What do you have in mind, and when does it need to be ready?",
                signature: first.isEmpty ? nil : first
            ),
            Message(
                id: "demo-3", senderName: clientName, senderAddress: clientAddress, isFromUser: false,
                sentAt: now.addingTimeInterval(-0.4 * hour),
                body: (first.isEmpty ? "Thanks!" : "Thanks, \(first)!")
                    + " It's a six-week campaign from early April: a landing page, three launch emails and some social posts. Do you have room for it, and could you send a rough quote? Also, are you free for a call on Thursday or Friday afternoon?",
                signature: "Dana"
            ),
        ]
        return Thread(subject: subject, messages: messages)
    }

    /// The model's reply to the thread's latest message, with the whole thread as context, as
    /// it answered.
    public static func draft(
        provider: any AIProvider, profile: WriterProfile?, tone: DraftTone = defaultTone,
        writingStyle: String? = nil, now: Date = Date()
    ) async throws -> String {
        let thread = thread(profile: profile, now: now)
        let conversation = thread.messages.map { message in
            MessageSummary(
                id: MessageID(message.id), threadID: ThreadID("onboarding-demo"),
                from: EmailAddress(message.senderAddress), fromDisplayName: message.senderName,
                subject: thread.subject, preview: message.preview, body: message.fullText,
                smartCategory: .personal, sentAt: message.sentAt
            )
        }
        let prompt = ReplyPromptBuilder.prompt(
            tone: tone, instructions: "", writingStyle: writingStyle, profile: profile,
            conversation: conversation, answering: MessageID(thread.latest.id),
            maxContextTokens: provider.capabilities.maxContextTokens, timeZone: .current
        )
        return try await provider.generate(AIGenerationRequest(prompt: prompt, feature: .writingHelp)).text
    }

    // MARK: - The shown reply

    /// Which profile field a highlighted part of the reply came from.
    public enum ProfileField: String, Equatable, Sendable {
        case name, jobTitle, company, companyDescription
    }

    /// A run of the shown reply: plain, or a part that came from the profile.
    public struct Span: Equatable, Sendable {
        public let text: String
        public let field: ProfileField?

        public init(_ text: String, field: ProfileField? = nil) {
            self.text = text
            self.field = field
        }
    }

    /// The reply as the demo shows it: the model's body, then a sign-off built from the profile
    /// (every reply prompt tells the model to leave the sign-off to the email client, so the
    /// demo adds the one the profile gives), split into runs with the profile's parts marked.
    public struct Reply: Equatable, Sendable {
        public let body: String
        public let signOff: String?
        public let spans: [Span]

        public var text: String { spans.map(\.text).joined() }
        /// Some part of the reply came from the profile.
        public var showsProfile: Bool { spans.contains { $0.field != nil } }
    }

    public static func reply(modelText: String, profile: WriterProfile?, tone: DraftTone) -> Reply {
        let body = withoutSignOff(modelText)
        let signOff = signOff(profile: profile, tone: tone)
        let text = [body, signOff].compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: "\n\n")
        return Reply(body: body, signOff: signOff, spans: profileSpans(in: text, profile: profile))
    }

    /// "All the best,\nName\nJob title, Company": the closing word for the tone and whatever the
    /// profile has; nil when the profile has no name, job title or company.
    public static func signOff(profile: WriterProfile?, tone: DraftTone) -> String? {
        let name = clean(profile?.name ?? ""), job = clean(profile?.jobTitle ?? ""), company = clean(profile?.company ?? "")
        let role = [job, company].filter { !$0.isEmpty }.joined(separator: ", ")
        let lines = [name, role].filter { !$0.isEmpty }
        guard !lines.isEmpty else { return nil }
        return ([closing(tone)] + lines).joined(separator: "\n")
    }

    static func closing(_ tone: DraftTone) -> String {
        switch tone {
        case .friendly: "All the best,"
        case .formal: "Kind regards,"
        case .concise, .neutral: "Best,"
        }
    }

    /// The model's text, trimmed, without a sign-off it added anyway (a last paragraph that
    /// opens with a closing such as "Best regards," and runs at most four short lines), so the
    /// demo's own sign-off isn't doubled.
    static func withoutSignOff(_ text: String) -> String {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        var paragraphs = trimmed.components(separatedBy: "\n\n")
        guard paragraphs.count > 1, let last = paragraphs.last else { return trimmed }
        let lines = last.split(separator: "\n", omittingEmptySubsequences: true)
        let opener = lines.first.map { $0.trimmingCharacters(in: .whitespaces).lowercased() } ?? ""
        let word = opener.trimmingCharacters(in: CharacterSet(charactersIn: ",.!"))
        let isClosing = closings.contains(word) && lines.count <= 4 && lines.allSatisfy { $0.count <= 60 }
        guard isClosing else { return trimmed }
        paragraphs.removeLast()
        return paragraphs.joined(separator: "\n\n").trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private static let closings: Set<String> = [
        "best", "best regards", "kind regards", "regards", "warm regards", "warmly", "all the best", "cheers",
        "sincerely", "yours sincerely", "thanks", "thank you", "many thanks", "with thanks",
    ]

    /// `text` split into runs, marking each place the profile's name (or first name), job title,
    /// company or company description appears: whole words, ignoring case, the longest match
    /// first and never overlapping. One plain run when the profile adds nothing.
    public static func profileSpans(in text: String, profile: WriterProfile?) -> [Span] {
        guard let profile, !text.isEmpty else { return text.isEmpty ? [] : [Span(text)] }
        var needles: [(String, ProfileField)] = []
        let name = clean(profile.name)
        if !name.isEmpty { needles.append((name, .name)) }
        let first = firstName(name)
        if first != name, first.count >= 2 { needles.append((first, .name)) }
        let job = clean(profile.jobTitle)
        if !job.isEmpty { needles.append((job, .jobTitle)) }
        let company = clean(profile.company)
        if !company.isEmpty { needles.append((company, .company)) }
        let about = clean(profile.companyDescription).trimmingCharacters(in: CharacterSet(charactersIn: ".!? "))
        if about.count >= 12 { needles.append((about, .companyDescription)) }
        needles.sort { $0.0.count > $1.0.count }

        var marks: [(Range<String.Index>, ProfileField)] = []
        for (needle, field) in needles {
            var from = text.startIndex
            while let found = text.range(of: needle, options: [.caseInsensitive, .diacriticInsensitive], range: from..<text.endIndex) {
                from = found.upperBound
                guard isWordBoundary(text, before: found.lowerBound), isWordBoundary(text, after: found.upperBound),
                      !marks.contains(where: { $0.0.overlaps(found) }) else { continue }
                marks.append((found, field))
            }
        }
        marks.sort { $0.0.lowerBound < $1.0.lowerBound }
        var spans: [Span] = []
        var cursor = text.startIndex
        for (range, field) in marks {
            if cursor < range.lowerBound { spans.append(Span(String(text[cursor..<range.lowerBound]))) }
            spans.append(Span(String(text[range]), field: field))
            cursor = range.upperBound
        }
        if cursor < text.endIndex { spans.append(Span(String(text[cursor...]))) }
        return spans
    }

    // MARK: - Helpers

    /// When a message was sent, as a list row says it: the time today, "Yesterday", else the
    /// short weekday.
    public static func timeLabel(_ date: Date, now: Date, calendar: Calendar = .current, locale: Locale = .current) -> String {
        if calendar.isDate(date, inSameDayAs: now) {
            return date.formatted(Date.FormatStyle(locale: locale, calendar: calendar, timeZone: calendar.timeZone).hour().minute())
        }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now), calendar.isDate(date, inSameDayAs: yesterday) {
            return "Yesterday"
        }
        return date.formatted(Date.FormatStyle(locale: locale, calendar: calendar, timeZone: calendar.timeZone).weekday(.abbreviated))
    }

    static func firstName(_ name: String) -> String {
        clean(name).split(separator: " ").first.map(String.init) ?? ""
    }

    /// Runs of whitespace become one space; trimmed.
    static func clean(_ value: String) -> String {
        value.split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    private static func isWordBoundary(_ text: String, before index: String.Index) -> Bool {
        guard index > text.startIndex else { return true }
        return !isWordCharacter(text[text.index(before: index)])
    }

    private static func isWordBoundary(_ text: String, after index: String.Index) -> Bool {
        guard index < text.endIndex else { return true }
        return !isWordCharacter(text[index])
    }

    private static func isWordCharacter(_ character: Character) -> Bool {
        character.isLetter || character.isNumber
    }
}
