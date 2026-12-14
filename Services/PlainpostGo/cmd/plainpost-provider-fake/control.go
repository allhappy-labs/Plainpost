package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"slices"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

const maxDeliverBytes = 25 << 20

type messageSummary struct {
	UID       uint32   `json:"uid"`
	Flags     []string `json:"flags"`
	MessageID string   `json:"messageID"`
	Subject   string   `json:"subject"`
}

type submissionSummary struct {
	From      string   `json:"from"`
	To        []string `json:"to"`
	MessageID string   `json:"messageID"`
	Subject   string   `json:"subject"`
}

// newControlHandler is the control API of a running fake provider. It answers
// headers only, never message bodies. injector may be nil (no /v1/inject).
func newControlHandler(server *providertest.Server, injector *injector) http.Handler {
	mux := http.NewServeMux()
	// Per-user mail (-per-user): one user's messages, and delivery to them.
	mux.HandleFunc("GET /v1/users/{user}/mailboxes/{name}/messages", func(w http.ResponseWriter, r *http.Request) {
		user, name := r.PathValue("user"), r.PathValue("name")
		if !slices.Contains(server.UserMailboxes(user), name) {
			http.Error(w, "unknown mailbox", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": summaries(server.UserMessages(user, name))})
	})
	mux.HandleFunc("POST /v1/users/{user}/mailboxes/{name}/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDeliverBytes))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		uid, found := server.DeliverTo(r.PathValue("user"), r.PathValue("name"), raw)
		if !found {
			http.Error(w, "unknown mailbox", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"uid": uid})
	})
	mux.HandleFunc("GET /v1/users", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"users": len(server.Users())})
	})
	if injector != nil {
		mux.HandleFunc("GET /v1/inject", func(w http.ResponseWriter, _ *http.Request) {
			rate, injected := injector.state()
			writeJSON(w, http.StatusOK, map[string]any{"perSecond": rate, "injected": injected})
		})
		mux.HandleFunc("PUT /v1/inject", func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				PerSecond *float64 `json:"perSecond"`
				Users     []string `json:"users"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&request); err != nil || request.PerSecond == nil || *request.PerSecond < 0 || *request.PerSecond > 10_000 {
				http.Error(w, "want {\"perSecond\":0...10000, \"users\":[…] (optional)}", http.StatusBadRequest)
				return
			}
			injector.set(*request.PerSecond, request.Users)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
		})
	}
	mux.HandleFunc("GET /v1/mailboxes", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"mailboxes": server.Mailboxes()})
	})
	mux.HandleFunc("GET /v1/mailboxes/{name}/messages", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !slices.Contains(server.Mailboxes(), name) {
			http.Error(w, "unknown mailbox", http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": summaries(server.Messages(name))})
	})
	mux.HandleFunc("POST /v1/mailboxes/{name}/messages", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !slices.Contains(server.Mailboxes(), name) {
			http.Error(w, "unknown mailbox", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDeliverBytes))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"uid": server.Deliver(name, raw)})
	})
	mux.HandleFunc("GET /v1/submissions", func(w http.ResponseWriter, _ *http.Request) {
		submissions := []submissionSummary{}
		for _, submission := range server.Submissions() {
			id, subject := headers(submission.Message)
			to := submission.To
			if to == nil {
				to = []string{}
			}
			submissions = append(submissions, submissionSummary{From: submission.From, To: to, MessageID: id, Subject: subject})
		}
		writeJSON(w, http.StatusOK, map[string]any{"submissions": submissions})
	})
	mux.HandleFunc("PUT /v1/down", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Down *bool `json:"down"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&request); err != nil || request.Down == nil {
			http.Error(w, "want {\"down\":bool}", http.StatusBadRequest)
			return
		}
		server.SetDown(*request.Down)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/logins", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"logins": server.Logins()})
	})
	return mux
}

func summaries(list []providertest.Message) []messageSummary {
	messages := []messageSummary{}
	for _, message := range list {
		id, subject := headers(message.Raw)
		flags := message.Flags
		if flags == nil {
			flags = []string{}
		}
		messages = append(messages, messageSummary{UID: message.UID, Flags: flags, MessageID: id, Subject: subject})
	}
	return messages
}

// headers parses Message-ID and Subject from a raw RFC 5322 message; either is
// empty when absent or unparsable.
func headers(raw []byte) (messageID, subject string) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "", ""
	}
	subject = message.Header.Get("Subject")
	if decoded, err := new(mime.WordDecoder).DecodeHeader(subject); err == nil {
		subject = decoded
	}
	return message.Header.Get("Message-ID"), subject
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}
