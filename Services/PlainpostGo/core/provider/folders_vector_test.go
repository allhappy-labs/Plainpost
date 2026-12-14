package provider

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/folders-v1. Its Swift twin is Tests/PlainpostCoreTests/FoldersVectorTests.swift.
// Each case's mailboxes become LIST lines and go through mailboxCatalogFromList, then through what the Node
// decides itself: on Gmail every role (selectGoogleImportCatalog, Archive resolved as the archive action does:
// All Mail, else an \Archive mailbox); elsewhere only Junk (imapJunkMailbox), since the app sends the other roles
// in the import, which this reader takes from the case's expect.

type foldersVectorMailbox struct {
	Path  string   `json:"path"`
	Flags []string `json:"flags"`
}

type foldersVectorInput struct {
	Provider  string                 `json:"provider"`
	Delimiter string                 `json:"delimiter"`
	Mailboxes []foldersVectorMailbox `json:"mailboxes"`
}

type foldersVectorExpect struct {
	Sent    *string `json:"sent"`
	Trash   *string `json:"trash"`
	Junk    *string `json:"junk"`
	Archive *string `json:"archive"`
}

func TestVectorSpecialUseFolders(t *testing.T) {
	result := contracttest.Run(t, "folders-v1", "special-use-v1.json", func(t *testing.T, c contracttest.Case) {
		var input foldersVectorInput
		var want foldersVectorExpect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &want)
		lines := make([]string, 0, len(input.Mailboxes))
		for _, mailbox := range input.Mailboxes {
			lines = append(lines, "* LIST ("+strings.Join(mailbox.Flags, " ")+") "+strconv.Quote(input.Delimiter)+" "+strconv.Quote(mailbox.Path))
		}
		catalog := mailboxCatalogFromList(lines)
		if len(catalog.Mailboxes) != len(input.Mailboxes) {
			t.Fatalf("[%s] LIST parsed %d of %d mailboxes", c.ID, len(catalog.Mailboxes), len(input.Mailboxes))
		}
		if input.Provider == "gmail" {
			selected, err := selectGoogleImportCatalog(catalog)
			if err != nil {
				t.Fatalf("[%s] selectGoogleImportCatalog: %v", c.ID, err)
			}
			byRole := map[SpecialUse]string{}
			for _, mailbox := range selected.Mailboxes {
				byRole[mailbox.SpecialUse] = mailbox.ID
			}
			archive := byRole[SpecialUseAll]
			if archive == "" {
				archive = byRole[SpecialUseArchive]
			}
			got := [4]string{byRole[SpecialUseSent], byRole[SpecialUseTrash], byRole[SpecialUseJunk], archive}
			if wanted := [4]string{folderPath(want.Sent), folderPath(want.Trash), folderPath(want.Junk), folderPath(want.Archive)}; got != wanted {
				t.Fatalf("[%s] sent, trash, junk, archive = %q, want %q", c.ID, got, wanted)
			}
			return
		}
		// The roles the app sends in the import: INBOX plus the case's Sent, Trash and Archive.
		roles := []ProviderMailboxDescriptor{{ID: "INBOX", SpecialUse: SpecialUseInbox}}
		for role, path := range map[SpecialUse]*string{SpecialUseSent: want.Sent, SpecialUseTrash: want.Trash, SpecialUseArchive: want.Archive} {
			if path != nil {
				roles = append(roles, ProviderMailboxDescriptor{ID: *path, SpecialUse: role})
			}
		}
		var got *string
		if junk, found := imapJunkMailbox(catalog, roles); found {
			got = &junk.ID
		}
		if !reflect.DeepEqual(got, want.Junk) {
			t.Fatalf("[%s] junk = %q, want %q", c.ID, folderPath(got), folderPath(want.Junk))
		}
	})
	if result.Ran == 0 {
		t.Fatal("no folders-v1 case ran")
	}
}

func folderPath(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
