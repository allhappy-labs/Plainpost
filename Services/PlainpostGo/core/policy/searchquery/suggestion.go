package searchquery

import "unicode/utf16"

// SuggestionContext is where a suggestion goes for a selection in the search field: the range to replace, and the
// canonical field the selection sits in the value of ("" outside any field).
type SuggestionContext struct {
	ReplacementRange TextRange
	CanonicalField   string
}

// SuggestionContextFor is MailSearchQueryParser.suggestionContext: for a selection (UTF-16, as the text field
// reports it), the token under it, widened to whole grapheme clusters and, inside a phrase, to the text between the
// quotes; and the field whose value holds it, through a group's parentheses and across the spaces after an empty
// field's colon. A phrase still being typed counts. It is false when the query is over the limits, the selection is
// outside it, or the query doesn't lex.
func SuggestionContextFor(query string, selection TextRange) (SuggestionContext, bool) {
	if !withinLimits(query) {
		return SuggestionContext{}, false
	}
	src := segment(query)
	count := src.utf16Count()
	if selection.Location < 0 || selection.Length < 0 || selection.Location > count ||
		selection.Length > count-selection.Location {
		return SuggestionContext{}, false
	}
	tokens, err := src.scan(true)
	if err != nil {
		return SuggestionContext{}, false
	}
	units := utf16.Encode([]rune(query))
	normalized := src.normalizedSelection(selection, query)

	var active *lexToken
	for i := range tokens {
		if tokens[i].kind != tokenEnd && contains(normalized, tokens[i].rng) {
			active = &tokens[i]
			break
		}
	}
	activeReplacement := normalized
	if active != nil {
		activeReplacement = replacementRange(*active, units)
	}

	for index := 0; index+1 < len(tokens); index++ {
		if tokens[index].kind != tokenWord || tokens[index+1].kind != tokenColon {
			continue
		}
		canonical, ok := CanonicalField(tokens[index].value)
		if !ok {
			continue
		}
		colonEnd := tokens[index+1].rng.end()
		valueIndex := index + 2
		next := tokens[valueIndex]
		if normalized.Length == 0 && normalized.Location >= colonEnd && normalized.Location <= next.rng.Location {
			return SuggestionContext{ReplacementRange: normalized, CanonicalField: canonical}, true
		}
		for _, tokenIndex := range fieldValueTokenBounds(valueIndex, tokens) {
			if contains(normalized, tokens[tokenIndex].rng) {
				return SuggestionContext{ReplacementRange: activeReplacement, CanonicalField: canonical}, true
			}
		}
	}
	if active != nil {
		return SuggestionContext{ReplacementRange: activeReplacement}, true
	}
	return SuggestionContext{ReplacementRange: normalized}, true
}

// replacementRange is the token's range, or a phrase's text between its quotes.
func replacementRange(token lexToken, units []uint16) TextRange {
	if token.kind != tokenPhrase {
		return token.rng
	}
	tokenEnd := token.rng.end()
	contentStart := min(tokenEnd, token.rng.Location+1)
	closing := 0
	if token.rng.Length >= 2 && units[tokenEnd-1] == '"' {
		closing = 1
	}
	contentEnd := max(contentStart, tokenEnd-closing)
	return TextRange{Location: contentStart, Length: contentEnd - contentStart}
}

// normalizedSelection is the selection the suggestion context reads, as Swift computed it: a caret on a grapheme
// cluster boundary stays; a caret elsewhere, or a range, is widened to whole composed character sequences (NSString's
// rangeOfComposedCharacterSequence(at:) and rangeOfComposedCharacterSequences(for:)).
func (s source) normalizedSelection(selection TextRange, query string) TextRange {
	if selection.Length == 0 {
		for _, offset := range s.offsets {
			if offset == selection.Location {
				return selection
			}
		}
	}
	composed := composedOffsets(query)
	start, end := selection.Location, selection.end()
	for _, offset := range composed {
		if offset <= selection.Location {
			start = offset
		}
	}
	for _, offset := range composed {
		if offset >= end && offset > start {
			end = offset
			break
		}
	}
	return TextRange{Location: start, Length: end - start}
}

// fieldValueTokenBounds is the tokens of a field's value starting at start: one token, or a parenthesised group
// through its closing parenthesis (or the end).
func fieldValueTokenBounds(start int, tokens []lexToken) []int {
	if start >= len(tokens) || tokens[start].kind == tokenEnd {
		return nil
	}
	if tokens[start].kind != tokenLeftParenthesis {
		return []int{start}
	}
	depth := 0
	var result []int
	for index := start; index < len(tokens); index++ {
		token := tokens[index]
		if token.kind == tokenEnd {
			break
		}
		result = append(result, index)
		switch token.kind {
		case tokenLeftParenthesis:
			depth++
		case tokenRightParenthesis:
			depth--
			if depth == 0 {
				return result
			}
		}
	}
	return result
}

func contains(selection, candidate TextRange) bool {
	return selection.Location >= candidate.Location && selection.end() <= candidate.end()
}
