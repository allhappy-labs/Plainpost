import Foundation

/// A last check on a learned writing style: it describes how someone writes, so an email
/// address or phone number in it can only be a leak from the sample mail.
public enum WritingStylePrivacyFilter {
    public static func scrub(_ text: String) -> String {
        var result = text.replacingOccurrences(
            of: #"[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}"#, with: "", options: .regularExpression
        )
        // Seven or more digits, with the spaces, dots, dashes and brackets phone numbers carry.
        result = result.replacingOccurrences(
            of: #"\+?\(?\d(?:[\s().\-]*\d){6,}"#, with: "", options: .regularExpression
        )
        result = result.replacingOccurrences(of: #"[ \t]{2,}"#, with: " ", options: .regularExpression)
        result = result.replacingOccurrences(of: #" +([,.;:!?])"#, with: "$1", options: .regularExpression)
        return result.trimmingCharacters(in: .whitespacesAndNewlines)
    }
}
