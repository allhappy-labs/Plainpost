package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// The control API the e2e drives: readiness, state, inject (once), deliver, offline and shutdown.
func TestFixtureControlAPI(t *testing.T) {
	readiness := filepath.Join(t.TempDir(), "readiness.json")
	done := make(chan error, 1)
	go func() { done <- run(readiness) }()
	var ready struct {
		ControlPort, IMAPPort, SMTPPort int
		Anchor, SMTPAnchor              string
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if raw, err := os.ReadFile(readiness); err == nil && json.Unmarshal(raw, &ready) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no readiness file")
		}
	}
	if ready.IMAPPort == 0 || ready.SMTPPort == 0 || ready.Anchor == "" || ready.Anchor != ready.SMTPAnchor {
		t.Fatalf("readiness = %+v", ready)
	}
	get := func(path string) map[string]any {
		t.Helper()
		response, err := http.Get("http://127.0.0.1:" + strconv.Itoa(ready.ControlPort) + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var state map[string]any
		if err := json.NewDecoder(response.Body).Decode(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	inbox := func(state map[string]any) int { return len(state["mailboxes"].(map[string]any)["INBOX"].([]any)) }
	if state := get("/state"); inbox(state) != 1 || state["smtpDataCount"].(float64) != 0 || state["deletedCount"].(float64) != 0 {
		t.Fatalf("initial state = %v", state)
	}
	get("/inject")
	if state := get("/inject"); inbox(state) != 2 || state["injected"] != true {
		t.Fatalf("after two injects = %v", state)
	}
	if state := get("/deliver?subject=Later"); inbox(state) != 3 {
		t.Fatalf("after deliver = %v", state)
	}
	if state := get("/offline"); state["offline"] != true {
		t.Fatalf("after offline = %v", state)
	}
	if state := get("/shutdown"); state["status"] != "stopping" {
		t.Fatalf("shutdown = %v", state)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fixture did not stop")
	}
}
