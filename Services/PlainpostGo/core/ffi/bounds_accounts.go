package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The registry calls' schema bounds (CR-5): AddAccount, UpdateAccount and DeleteAccount. Accounts has none.

func init() {
	registerBounds("addAccount", func(r api.Request, b *bounds) {
		a := r.AddAccount
		if a == nil {
			return
		}
		p := a.Profile
		b.text("profile.email", p.Email, api.AccountProfileEmailMinLength, api.AccountProfileEmailMaxLength)
		b.optionalText("profile.displayName", p.DisplayName, 0, api.AccountProfileDisplayNameMaxLength)
		b.text("profile.username", p.Username, api.AccountProfileUsernameMinLength, api.AccountProfileUsernameMaxLength)
		b.optionalText("profile.sentMailbox", p.SentMailbox, api.AccountProfileSentMailboxMinLength, api.AccountProfileSentMailboxMaxLength)
		b.optionalText("profile.scope", p.Scope, api.AccountProfileScopeMinLength, api.AccountProfileScopeMaxLength)
		profileServersBounds("profile.servers", p.Servers, b)
		credentialsBounds(a.Credentials, b)
		registryAnchorsBounds(a.TrustAnchorsDER, api.AddAccountTrustAnchorsDERMaxItems, api.AddAccountTrustAnchorsDERItemMinLength,
			api.AddAccountTrustAnchorsDERItemMaxLength, b)
		b.optionalNumber("timeoutSeconds", a.TimeoutSeconds, api.AddAccountTimeoutSecondsMinimum, api.AddAccountTimeoutSecondsMaximum)
	})
	registerBounds("updateAccount", func(r api.Request, b *bounds) {
		u := r.UpdateAccount
		if u == nil {
			return
		}
		b.text("accountID", u.AccountID, api.UpdateAccountAccountIDMinLength, api.UpdateAccountAccountIDMaxLength)
		b.optionalText("displayName", u.DisplayName, 0, api.UpdateAccountDisplayNameMaxLength)
		b.optionalText("sentMailbox", u.SentMailbox, 0, api.UpdateAccountSentMailboxMaxLength)
		if u.Servers != nil {
			profileServersBounds("servers", *u.Servers, b)
		}
		if u.Credentials != nil {
			credentialsBounds(*u.Credentials, b)
		}
		registryAnchorsBounds(u.TrustAnchorsDER, api.UpdateAccountTrustAnchorsDERMaxItems, api.UpdateAccountTrustAnchorsDERItemMinLength,
			api.UpdateAccountTrustAnchorsDERItemMaxLength, b)
		b.optionalNumber("timeoutSeconds", u.TimeoutSeconds, api.UpdateAccountTimeoutSecondsMinimum, api.UpdateAccountTimeoutSecondsMaximum)
	})
	registerBounds("deleteAccount", func(r api.Request, b *bounds) {
		if d := r.DeleteAccount; d != nil {
			b.text("accountID", d.AccountID, api.DeleteAccountAccountIDMinLength, api.DeleteAccountAccountIDMaxLength)
		}
	})
}

func profileServersBounds(name string, s api.AccountProfileServers, b *bounds) {
	b.text(name+".imap.host", s.IMAP.Host, api.ProfileIMAPServerHostMinLength, api.ProfileIMAPServerHostMaxLength)
	b.number(name+".imap.port", s.IMAP.Port, api.ProfileIMAPServerPortMinimum, api.ProfileIMAPServerPortMaximum)
	b.text(name+".smtp.host", s.SMTP.Host, api.ProfileSMTPServerHostMinLength, api.ProfileSMTPServerHostMaxLength)
	b.number(name+".smtp.port", s.SMTP.Port, api.ProfileSMTPServerPortMinimum, api.ProfileSMTPServerPortMaximum)
}

func credentialsBounds(c api.AccountCredentials, b *bounds) {
	if p := c.PasswordCredentials; p != nil {
		b.text("credentials.imapPassword", p.IMAPPassword, api.PasswordCredentialsIMAPPasswordMinLength, api.PasswordCredentialsIMAPPasswordMaxLength)
		b.optionalText("credentials.smtpPassword", p.SMTPPassword, api.PasswordCredentialsSMTPPasswordMinLength, api.PasswordCredentialsSMTPPasswordMaxLength)
	}
	if m := c.MicrosoftOAuthCredentials; m != nil {
		b.text("credentials.refreshToken", m.RefreshToken, api.MicrosoftOAuthCredentialsRefreshTokenMinLength, api.MicrosoftOAuthCredentialsRefreshTokenMaxLength)
		b.optionalText("credentials.accessToken", m.AccessToken, api.MicrosoftOAuthCredentialsAccessTokenMinLength, api.MicrosoftOAuthCredentialsAccessTokenMaxLength)
	}
}

func registryAnchorsBounds(anchors []string, maxItems, itemMin, itemMax int, b *bounds) {
	b.items("trustAnchorsDER", len(anchors), 0, maxItems)
	for _, anchor := range anchors {
		b.text("trustAnchorsDER item", anchor, itemMin, itemMax)
	}
}
