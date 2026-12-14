import Foundation
import NaturalLanguage
import SwiftUI

/// The language a conversation is written in, for the translation's status line.
enum ConversationLanguage {
    /// The language most of `texts` is written in, named in `locale` ("German"). Nil when there
    /// is too little text or no language is likely enough, so the line never names a wrong one.
    static func dominantLanguageName(of texts: [String], locale: Locale = .current) -> String? {
        let sample = String(texts.joined(separator: "\n").prefix(4_000))
        guard sample.filter(\.isLetter).count >= 24 else { return nil }
        let recognizer = NLLanguageRecognizer()
        recognizer.processString(sample)
        guard let best = recognizer.languageHypotheses(withMaximum: 1).first,
              best.key != .undetermined, best.value >= 0.6 else { return nil }
        return locale.localizedString(forLanguageCode: best.key.rawValue)
    }
}
