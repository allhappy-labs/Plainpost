//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorSearchResults reads Protocol/search-results-v1 (captured from Swift's SQLiteMailSearchService,
// rankedMailSearch and searchMessages by Tests/PlainpostDBTests/SearchResultsVectorTests.swift): each case's corpus
// is stored through the core's projection writer (search_corpus_test.go), then its steps run through Search,
// SearchSuggestions, SearchIndexStateOf, KnowledgeSearch and PhraseSearch on a reader of the file.
func TestVectorSearchResults(t *testing.T) {
	requireSQLite(t)
	search := contracttest.Run(t, "search-results-v1", "search-v1.json", runSearchVector)
	knowledge := contracttest.Run(t, "search-results-v1", "knowledge-v1.json", runKnowledgeVector)
	if search.Ran != 157 || search.Skipped != 0 || knowledge.Ran != 27 || knowledge.Skipped != 0 {
		t.Fatalf("search-results-v1 ran %d + %d, skipped %d + %d; want 157 + 27 and none pending",
			search.Ran, knowledge.Ran, search.Skipped, knowledge.Skipped)
	}
}

type searchVectorScope struct {
	AccountIDs []string `json:"accountIDs"`
	MailboxIDs []string `json:"mailboxIDs"`
}

func (s searchVectorScope) scope() SearchScope {
	return SearchScope{AccountIDs: s.AccountIDs, MailboxIDs: s.MailboxIDs}
}

type searchVectorRange struct {
	Start  int `json:"start"`
	Length int `json:"length"`
}

type searchVectorStep struct {
	Search *struct {
		Query  string            `json:"query"`
		Scope  searchVectorScope `json:"scope"`
		Mode   string            `json:"mode"`
		Limit  int               `json:"limit"`
		Cursor json.RawMessage   `json:"cursor"`
	} `json:"search"`
	Suggestions *struct {
		Query         string             `json:"query"`
		Scope         searchVectorScope  `json:"scope"`
		RecentQueries []string           `json:"recentQueries"`
		ActiveRange   *searchVectorRange `json:"activeRange"`
	} `json:"suggestions"`
	IndexState   *struct{} `json:"indexState"`
	AdvanceClock *struct {
		Seconds int64 `json:"seconds"`
	} `json:"advanceClock"`
	Commit        *corpusMessage `json:"commit"`
	SetIndexState *struct {
		AccountID string `json:"accountID"`
		State     string `json:"state"`
	} `json:"setIndexState"`
	HoldFromInbox *struct {
		MessageID string `json:"messageID"`
		AccountID string `json:"accountID"`
		Hold      string `json:"hold"`
	} `json:"holdFromInbox"`
}

type searchVectorInput struct {
	Now                string             `json:"now"`
	TimeZone           string             `json:"timeZone"`
	SnippetMarkerNonce *string            `json:"snippetMarkerNonce"`
	SelectedAccountID  *string            `json:"selectedAccountID"`
	Accounts           []corpusAccount    `json:"accounts"`
	Mailboxes          []corpusMailbox    `json:"mailboxes"`
	Messages           []corpusMessage    `json:"messages"`
	Steps              []searchVectorStep `json:"steps"`
}

func runSearchVector(t *testing.T, c contracttest.Case) {
	var in searchVectorInput
	c.DecodeInput(t, &in)
	start, err := time.Parse(time.RFC3339, in.Now)
	if err != nil {
		t.Fatalf("now: %v", err)
	}
	loc, err := time.LoadLocation(in.TimeZone)
	if err != nil {
		t.Fatalf("time zone: %v", err)
	}
	writer, reader := openCorpusStore(t, in.Mailboxes, in.Messages)
	ctx := context.Background()
	now := float64(start.Unix())
	nonce := ""
	if in.SnippetMarkerNonce != nil {
		nonce = *in.SnippetMarkerNonce
	}
	var previous *string
	results := make([]any, 0, len(in.Steps))
	for index, step := range in.Steps {
		switch {
		case step.Search != nil:
			s := step.Search
			request := SearchRequest{Query: s.Query, Scope: s.Scope.scope(), Mode: SearchMode(s.Mode),
				Limit: clampSearchLimit(s.Limit), Now: now, Location: loc, SelectedAccountID: in.SelectedAccountID,
				SnippetMarkerNonce: nonce}
			var word string
			if json.Unmarshal(s.Cursor, &word) == nil {
				switch word {
				case "none":
				case "previous":
					if previous == nil {
						t.Fatalf("step %d: no previous nextCursor to follow", index)
					}
					request.Cursor = previous
				default:
					t.Fatalf("step %d: unknown cursor %q", index, word)
				}
			} else {
				var literal struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(s.Cursor, &literal); err != nil {
					t.Fatalf("step %d: cursor: %v", index, err)
				}
				request.Cursor = &literal.Text
			}
			page, err := reader.Search(ctx, request)
			if err != nil {
				previous = nil
				results = append(results, map[string]any{"error": searchErrorJSON(t, err)})
				continue
			}
			previous = page.NextCursor
			hits := make([]any, len(page.Hits))
			for i, hit := range page.Hits {
				hits[i] = searchHitJSON(hit)
			}
			results = append(results, map[string]any{"canonicalQuery": page.Parsed.CanonicalQuery, "hits": hits,
				"hasMore": page.NextCursor != nil})
		case step.Suggestions != nil:
			s := step.Suggestions
			request := SuggestionRequest{Query: s.Query, Scope: s.Scope.scope(), RecentQueries: s.RecentQueries,
				SelectedAccountID: in.SelectedAccountID}
			if s.ActiveRange != nil {
				request.ActiveRange = &searchquery.TextRange{Location: s.ActiveRange.Start, Length: s.ActiveRange.Length}
			}
			sections, err := reader.SearchSuggestions(ctx, request)
			if err != nil {
				results = append(results, map[string]any{"error": searchErrorJSON(t, err)})
				continue
			}
			list := make([]any, len(sections))
			for i, section := range sections {
				items := make([]any, len(section.Items))
				for j, item := range section.Items {
					var replacement any
					if item.ReplacementRange != nil {
						replacement = rangeJSON(*item.ReplacementRange)
					}
					items[j] = map[string]any{"id": item.ID, "title": item.Title, "detail": item.Detail,
						"insertion": item.Insertion, "replacementRange": replacement}
				}
				list[i] = map[string]any{"kind": string(section.Kind), "items": items}
			}
			results = append(results, map[string]any{"sections": list})
		case step.IndexState != nil:
			state, err := reader.SearchIndexStateOf(ctx, in.SelectedAccountID)
			if err != nil {
				t.Fatalf("step %d: index state: %v", index, err)
			}
			results = append(results, map[string]any{"indexState": string(state)})
		case step.AdvanceClock != nil:
			now += float64(step.AdvanceClock.Seconds)
			results = append(results, map[string]any{})
		case step.Commit != nil:
			if err := storeCorpusMessage(ctx, writer, *step.Commit); err != nil {
				t.Fatalf("step %d: commit: %v", index, err)
			}
			results = append(results, map[string]any{})
		case step.SetIndexState != nil:
			s := step.SetIndexState
			if err := writer.ExecScript(ctx, fmt.Sprintf(`UPDATE mail_search_state SET state = %s WHERE account_id = %s`,
				sqlQuote(s.State), sqlQuote(s.AccountID))); err != nil {
				t.Fatalf("step %d: index state: %v", index, err)
			}
			results = append(results, map[string]any{})
		case step.HoldFromInbox != nil:
			h := step.HoldFromInbox
			var script string
			switch h.Hold {
			case "skipInbox", "moveToJunk":
				script = fmt.Sprintf(`INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
                    VALUES (%s, %s, %s, '[]', %f)`, sqlQuote(h.MessageID), sqlQuote(h.AccountID), sqlQuote(h.Hold), now)
			case "directSnooze":
				job := sqlQuote("vector-snooze-" + h.MessageID)
				script = fmt.Sprintf(`INSERT INTO core_direct_snoozes (job_id, account_id, snoozed_at) VALUES (%s, %s, %f);
                    INSERT INTO core_direct_snoozed_messages (job_id, message_id, position) VALUES (%s, %s, 0)`,
					job, sqlQuote(h.AccountID), now, job, sqlQuote(h.MessageID))
			default:
				t.Fatalf("step %d: unknown hold %q", index, h.Hold)
			}
			if err := writer.ExecScript(ctx, script); err != nil {
				t.Fatalf("step %d: hold from Inbox: %v", index, err)
			}
			results = append(results, map[string]any{})
		default:
			t.Fatalf("step %d names no known kind", index)
		}
	}
	compareVectorJSON(t, c, map[string]any{"steps": results})
}

func sqlQuote(value string) string {
	return "'" + string(bytes.ReplaceAll([]byte(value), []byte("'"), []byte("''"))) + "'"
}

type knowledgeVectorInput struct {
	Accounts  []corpusAccount `json:"accounts"`
	Mailboxes []corpusMailbox `json:"mailboxes"`
	Messages  []corpusMessage `json:"messages"`
	Request   struct {
		Ranked *struct {
			Text                  string  `json:"text"`
			Scope                 string  `json:"scope"`
			ActiveConversationKey *string `json:"activeConversationKey"`
			AccountID             *string `json:"accountID"`
			Filter                struct {
				UnreadOnly     bool     `json:"unreadOnly"`
				Mailbox        string   `json:"mailbox"`
				SenderContains *string  `json:"senderContains"`
				SentAfter      *string  `json:"sentAfter"`
				SentBefore     *string  `json:"sentBefore"`
				Categories     []string `json:"categories"`
			} `json:"filter"`
			Limit int `json:"limit"`
		} `json:"ranked"`
		SearchMessages *struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		} `json:"searchMessages"`
	} `json:"request"`
}

func runKnowledgeVector(t *testing.T, c contracttest.Case) {
	var in knowledgeVectorInput
	c.DecodeInput(t, &in)
	_, reader := openCorpusStore(t, in.Mailboxes, in.Messages)
	ctx := context.Background()
	seconds := func(value *string) *float64 {
		if value == nil {
			return nil
		}
		parsed, err := time.Parse(time.RFC3339, *value)
		if err != nil {
			t.Fatalf("date %q: %v", *value, err)
		}
		s := float64(parsed.Unix())
		return &s
	}
	switch {
	case in.Request.Ranked != nil:
		r := in.Request.Ranked
		candidates, err := reader.KnowledgeSearch(ctx, KnowledgeQuery{Text: r.Text, Scope: r.Scope,
			ActiveConversationKey: r.ActiveConversationKey, AccountID: r.AccountID, Limit: r.Limit,
			Filter: KnowledgeFilter{UnreadOnly: r.Filter.UnreadOnly, Mailbox: r.Filter.Mailbox,
				SenderContains: r.Filter.SenderContains, SentAfter: seconds(r.Filter.SentAfter),
				SentBefore: seconds(r.Filter.SentBefore), Categories: r.Filter.Categories}})
		if err != nil {
			t.Fatalf("ranked: %v", err)
		}
		list := make([]any, len(candidates))
		for i, candidate := range candidates {
			if candidate.Message.ID != candidate.MessageID {
				t.Fatalf("candidate %s carries message %s", candidate.MessageID, candidate.Message.ID)
			}
			list[i] = map[string]any{"messageID": candidate.MessageID, "lexicalRank": candidate.LexicalRank,
				"snippet": candidate.Snippet}
		}
		compareVectorJSON(t, c, map[string]any{"candidates": list})
	case in.Request.SearchMessages != nil:
		ids, err := reader.PhraseSearch(ctx, in.Request.SearchMessages.Query, in.Request.SearchMessages.Limit)
		if err != nil {
			t.Fatalf("searchMessages: %v", err)
		}
		compareVectorJSON(t, c, map[string]any{"messageIDs": ids})
	default:
		t.Fatal("the request names no known kind")
	}
}

func rangeJSON(r searchquery.TextRange) map[string]any {
	return map[string]any{"start": r.Location, "length": r.Length}
}

func snippetJSON(s *Snippet) any {
	if s == nil {
		return nil
	}
	highlights := make([]any, len(s.Highlights))
	for i, h := range s.Highlights {
		highlights[i] = rangeJSON(h)
	}
	return map[string]any{"text": s.Text, "highlights": highlights}
}

func utcJSON(seconds *float64) any {
	if seconds == nil {
		return nil
	}
	return timeFromSeconds(*seconds).UTC().Format("2006-01-02T15:04:05Z")
}

func optionalJSON(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func searchHitJSON(hit SearchHit) map[string]any {
	if m := hit.Message; m != nil {
		snippet := m.Snippet
		return map[string]any{
			"type": "message", "stableID": m.StableID, "messageID": m.MessageID, "threadID": m.ThreadID,
			"accountID": m.AccountID, "sender": m.Sender, "senderDisplayName": optionalJSON(m.SenderDisplayName),
			"recipients": m.Recipients, "subject": m.Subject, "sentAt": utcJSON(m.SentAt),
			"snippet": snippetJSON(&snippet), "subjectSnippet": snippetJSON(m.SubjectSnippet),
			"isUnread": m.IsUnread, "isFlagged": m.IsFlagged, "isDelegated": m.IsDelegated,
			"mailboxIDs": m.MailboxIDs, "hasAttachments": m.HasAttachments, "hasDocuments": m.HasDocuments,
		}
	}
	c := hit.Conversation
	snippet := c.Snippet
	return map[string]any{
		"type": "conversation", "stableID": c.StableID, "threadID": c.ThreadID, "accountID": c.AccountID,
		"bestMatchingMessageID": c.BestMatchingMessageID, "subject": c.Subject, "participants": c.Participants,
		"latestActivity": utcJSON(c.LatestActivity), "snippet": snippetJSON(&snippet),
		"subjectSnippet": snippetJSON(c.SubjectSnippet), "matchingMessageCount": c.MatchingMessageCount,
		"totalMessageCount": c.TotalMessageCount, "receivedMessageCount": c.ReceivedMessageCount,
		"unreadMessageCount": c.UnreadMessageCount, "hasAttachments": c.HasAttachments,
		"hasDocuments": c.HasDocuments, "bestMatchSender": optionalJSON(c.BestMatchSender),
		"bestMatchSenderDisplayName": optionalJSON(c.BestMatchSenderDisplayName),
	}
}

func searchErrorJSON(t *testing.T, err error) map[string]any {
	t.Helper()
	var e *searchquery.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not a search error", err)
	}
	out := map[string]any{"code": string(e.Code)}
	switch e.Code {
	case searchquery.CodeInvalidQuery:
		out["reason"] = e.Reason
		if e.Range != nil {
			out["range"] = rangeJSON(*e.Range)
		} else {
			out["range"] = nil
		}
	case searchquery.CodeUnsupportedField:
		out["name"] = e.Name
		out["range"] = rangeJSON(*e.Range)
	case searchquery.CodeUnsupportedValue:
		out["field"] = e.Field
		out["range"] = rangeJSON(*e.Range)
	case searchquery.CodeRequestTooLarge:
		out["maximum"] = e.Maximum
	}
	return out
}

// compareVectorJSON compares actual with the case's expect, step by step when both have steps.
func compareVectorJSON(t *testing.T, c contracttest.Case, actual map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(actual)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(c.Expect, &want); err != nil {
		t.Fatal(err)
	}
	gotSteps, ok1 := got["steps"].([]any)
	wantSteps, ok2 := want["steps"].([]any)
	if ok1 && ok2 && len(gotSteps) == len(wantSteps) {
		for i := range wantSteps {
			g, _ := json.Marshal(gotSteps[i])
			w, _ := json.Marshal(wantSteps[i])
			if !bytes.Equal(g, w) {
				t.Errorf("step %d:\n got %s\nwant %s", i, g, w)
			}
		}
		return
	}
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if !bytes.Equal(g, w) {
		t.Errorf("got\n%s\nwant\n%s", g, w)
	}
}
