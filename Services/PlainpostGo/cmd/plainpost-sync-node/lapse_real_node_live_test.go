package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The P2-3 gate's real-Node half. Sync Control's lapse step runs in the hosted
// module, so it runs as that module's test, against this Node's admin handler.
// Its clock moves through 30 days; the Node's own erase saga then takes over.
func TestLiveLapseAgainstARealNode(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		t.Skip("TEST_POSTGRES_URL is required")
	}
	node := newMultiConformanceNode(t).(*multiConformanceNode)
	d := node.Device(t)
	const subject = "Held by a lapse"
	draft := conformanceUnique("lapse-held")
	d.saveDraft(t, draft, subject)
	raw, err := json.Marshal(map[string]any{"draft_id": draft, "to": []string{"Grace"}, "subject": subject})
	if err != nil {
		t.Fatal(err)
	}
	if state := d.mutate(t, opScheduleSoon(conformanceUnique("lapse-held-job"), raw)); state != "applied" {
		t.Fatalf("schedule = %s", state)
	}
	admin := httptest.NewServer(node.admin)
	defer admin.Close()
	origin := "https://" + conformanceMultiHosts[1]
	command := exec.Command("go", "test", "./internal/synccontrol/saga", "-run", "^TestExternalLapseAgainstANode$", "-count=1", "-v")
	command.Dir = filepath.Join("..", "..", "..", "PlainpostHosted")
	command.Env = append(os.Environ(), "PLAINPOST_LAPSE_NODE_ADMIN="+admin.URL, "PLAINPOST_LAPSE_NODE_TENANT="+node.tenant.String(), "PLAINPOST_LAPSE_NODE_ORIGIN="+origin)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Sync Control's side: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "--- PASS: TestExternalLapseAgainstANode") {
		t.Fatalf("Sync Control's side did not run:\n%s", output)
	}
	var notices int
	if err := node.owner.QueryRow(context.Background(), "SELECT count(*) FROM node_notification_events WHERE tenant_id=$1 AND kind='service_notice'", node.tenant.String()).Scan(&notices); err != nil || notices != 2 {
		t.Fatalf("service notices = %d, %v", notices, err)
	}
	// The real erase drain keeps the held send in Drafts, unsent.
	if !fakeHas(d.server, "Drafts", "Subject: "+subject) {
		t.Fatal("the held send isn't in Drafts")
	}
	time.Sleep(2 * time.Second)
	if fakeHas(d.server, "Sent", "Subject: "+subject) {
		t.Fatal("the held send was sent")
	}
	if response := adminRequest(t, node.admin, http.MethodPost, "/admin/v1/tenants/"+node.tenant.String()+"/resume", `{"kind":"node-admin.lifecycle-request.v1"}`); response.Code != http.StatusConflict {
		t.Fatalf("resume after the erase began = %d %s", response.Code, response.Body)
	}
}
