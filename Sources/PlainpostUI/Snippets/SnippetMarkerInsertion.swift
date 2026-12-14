import Foundation

/// Puts a variable marker where the cursor is: over the selection, at the insertion point, or
/// at the end when the field has no selection.
enum SnippetMarkerInsertion {
    static func insert(_ marker: String, into text: String, replacing range: Range<String.Index>?) -> (text: String, cursor: String.Index) {
        let target = range?.clamped(to: text.startIndex..<text.endIndex) ?? (text.endIndex..<text.endIndex)
        var result = text
        result.replaceSubrange(target, with: marker)
        let offset = text.distance(from: text.startIndex, to: target.lowerBound) + marker.count
        return (result, result.index(result.startIndex, offsetBy: offset))
    }
}
