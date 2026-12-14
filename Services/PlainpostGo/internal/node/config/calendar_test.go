package config

import (
	"os"
	"strings"
	"testing"
)

func TestCalendarOAuthConfigurationIsSeparateFromMail(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", "mail-client")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", "https://node.example/mail")
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "calendar-client")
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.GoogleCalendarOAuthClientID != "calendar-client" || got.GoogleOAuthClientID != "mail-client" || got.GoogleOAuthRedirectURI != "https://node.example/mail" {
		t.Fatal("mail and calendar config mixed")
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "")
	got, err = Load()
	if err != nil || got.GoogleCalendarOAuthClientID != "" || got.GoogleOAuthClientID != "mail-client" {
		t.Fatal("disabled calendar inherited or erased mail config")
	}
}
func TestCalendarOAuthRejectsUnsafeClient(t *testing.T) {
	for _, client := range []string{"bad\nclient", "bad client", " calendar-client", strings.Repeat("c", 513)} {
		t.Run(client, func(t *testing.T) {
			validEnvironment(t)
			t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", client)
			if _, err := Load(); err == nil {
				t.Fatal("unsafe calendar client accepted")
			}
		})
	}
}

// The Desktop-app client uses per-authorization loopback redirects, so the
// retired fixed redirect variable is ignored whatever its value: an upgraded
// Node that still sets it starts, with or without a calendar client.
func TestCalendarConfigIgnoresRetiredRedirectVariable(t *testing.T) {
	for _, client := range []string{"", "calendar-client"} {
		for _, value := range []string{"https://mail.plainpost.app/oauth/calendar/google", "http://node.example/calendar?override=1", "garbage\n", ""} {
			validEnvironment(t)
			t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", client)
			t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_REDIRECT_URI", value)
			got, err := Load()
			if err != nil || got.GoogleCalendarOAuthClientID != client {
				t.Fatalf("retired redirect %q with client %q: %+v, %v", value, client, got.GoogleCalendarOAuthClientID, err)
			}
		}
	}
}

// Calendar availability follows Node assembly; no environment switch gates it.
// The retired switch variable left in an old deployment environment is ignored,
// whatever its value, so an upgraded Node still starts.
func TestCalendarConfigIgnoresRetiredSwitchVariable(t *testing.T) {
	validEnvironment(t)
	for _, value := range []string{"", "false", "true", "TRUE", "1", "garbage", " true", "false\n"} {
		t.Setenv("PLAINPOST_CALENDAR_ENABLED", value)
		if _, err := Load(); err != nil {
			t.Fatalf("retired calendar switch %q rejected Node startup: %v", value, err)
		}
	}
}

// The Desktop-app OAuth client authenticates its code exchange and refreshes
// with a Node-held secret file that requires a configured client.
func TestCalendarOAuthClientSecretIsMountedAndPairedWithClient(t *testing.T) {
	validEnvironment(t)
	dir := t.TempDir()
	path := dir + "/calendar-secret"
	if err := os.WriteFile(path, []byte("calendar-desktop-client-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "calendar-client")
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE", path)
	got, err := Load()
	if err != nil || got.GoogleCalendarOAuthClientSecretFile != path {
		t.Fatalf("calendar secret file = %q, %v", got.GoogleCalendarOAuthClientSecretFile, err)
	}
	secret, err := got.LoadGoogleCalendarOAuthClientSecret()
	if err != nil || string(secret) != "calendar-desktop-client-secret" {
		t.Fatalf("calendar secret = %v", err)
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "")
	if _, err := Load(); err == nil {
		t.Fatal("calendar secret accepted without a configured calendar client")
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "calendar-client")
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE", "")
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET", "inline")
	if _, err := Load(); err == nil {
		t.Fatal("inline calendar client secret accepted")
	}
}
