package providertest

import (
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// StandInFor points a provider's fixed servers at this server until restore runs: "gmail" (provider.ProviderGmail's
// imap.gmail.com/smtp.gmail.com) or "microsoft" (outlook.office365.com/smtp.office365.com), so an OAuth account's
// session, which always signs in to its provider's own servers, reaches the fake. It is process-wide, like the
// seams it uses. The core's DebugStartIMAPFixture serveAs calls it (debugHooks and allowTestAnchors only).
func (s *Server) StandInFor(kind string) (restore func(), err error) {
	imap, smtp := s.Endpoints()
	switch kind {
	case "gmail":
		return provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp), nil
	case "microsoft":
		return provider.WithMicrosoftEndpointsForTest(imap, smtp), nil
	}
	return nil, fmt.Errorf("providertest: no fixed servers for %q", kind)
}
