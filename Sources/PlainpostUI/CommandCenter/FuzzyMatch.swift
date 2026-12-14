import Foundation

/// ⌘K's matching: the query's letters in order somewhere in the title, ranked so word starts
/// and unbroken runs win.
enum FuzzyMatch {
    private static let base = 10
    private static let wordStartBonus = 15
    private static let runBonus = 8

    /// How well `query` matches `title`; nil when its letters don't appear in order, higher is
    /// better. An empty query matches everything with 0. Case and spacing in the query are ignored.
    static func score(query: String, in title: String) -> Int? {
        let needle = Array(query.lowercased().filter { !$0.isWhitespace })
        guard !needle.isEmpty else { return 0 }
        let hay = Array(title.lowercased())
        guard needle.count <= hay.count else { return nil }
        let startsWord = hay.indices.map { $0 == 0 || !hay[$0 - 1].isLetter && !hay[$0 - 1].isNumber }

        // best[j]: the best score with the letters so far matched and the last one at hay[j].
        var best: [Int?] = hay.indices.map { j in
            hay[j] == needle[0] ? base + (startsWord[j] ? wordStartBonus : 0) - min(j, 5) : nil
        }
        for letter in needle.dropFirst() {
            var next: [Int?] = Array(repeating: nil, count: hay.count)
            for j in hay.indices where hay[j] == letter {
                var top: Int?
                for k in 0..<j {
                    guard let previous = best[k] else { continue }
                    let joined = previous + (k == j - 1 ? runBonus : -min(j - k - 1, 4))
                    top = max(top ?? joined, joined)
                }
                if let top { next[j] = top + base + (startsWord[j] ? wordStartBonus : 0) }
            }
            best = next
        }
        return best.compactMap { $0 }.max()
    }
}
