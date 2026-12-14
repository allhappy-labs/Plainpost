package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Sync health (docs/plans/2026-11-20-sync-priority-and-health.md): each account's passes go through a small state
// machine, kept by the engine and stored with the account (sqlite.SyncHealthRecord), so the apps show a failure only
// when it is worth showing:
//
//	ok        the last pass succeeded
//	retrying  passes failed transiently (offline, a timeout, the server unavailable or busy, rate limited); the engine
//	          retries them itself (healthRetryDelay) and the apps show nothing
//	failing   show it: an actionable failure (the provider refused the password or the sign-in, a permission, a
//	          missing credential) at once, or a transient one (a TLS failure among them) once it has lasted
//	          FailingAfterFailures passes in a row over at least FailingAfter
//
// A pass that succeeds returns the account to ok. A pass that was stopped (a checkpoint, a cancelled pull) or that
// found the account moved to its Sync Node leaves the health as it was.

const (
	// FailingAfterFailures and FailingAfter are when a transient failure starts to show: both must hold. Three
	// passes in a row is the Node mirror's hysteresis (it calls a Node unreachable only after 3 failed passes); the
	// five minutes keep the engine's own quick retries (30 s, 1 min, 2 min) from using the count up during one short
	// outage: a network handover, a server restart, a phone waking up before its Wi-Fi.
	FailingAfterFailures = 3
	FailingAfter         = 5 * time.Minute

	// healthFirstRetry doubles per failed pass up to healthMaxRetry (IDLE's back-off).
	healthFirstRetry = 30 * time.Second
	healthMaxRetry   = 5 * time.Minute
)

// The health record's states, problems and actions (core-api-v1 syncHealth).
const (
	healthOK       = "ok"
	healthRetrying = "retrying"
	healthFailing  = "failing"

	problemOffline           = "offline"
	problemTimeout           = "timeout"
	problemServerUnavailable = "serverUnavailable"
	problemRateLimited       = "rateLimited"
	problemPasswordRefused   = "passwordRefused"
	problemSignInExpired     = "signInExpired"
	problemCertificate       = "certificate"
	problemPermission        = "permission"
	problemCredentialMissing = "credentialMissing"
	problemOther             = "other"

	actionNone                = "none"
	actionRetry               = "retry"
	actionUpdatePassword      = "updatePassword"
	actionSignInAgain         = "signInAgain"
	actionCheckServerSettings = "checkServerSettings"
	actionCheckAccount        = "checkAccount"
)

// failureClass is what one failed pass means.
type failureClass struct {
	problem    string
	actionable bool
	action     string
	reason     string
	// retryAfter is the provider's own wait (a rate limit), when longer than the back-off.
	retryAfter time.Duration
}

// classifyFailure classes a failed pass of account. ok is false for what isn't a failure of the account: the pass
// was cancelled or the account left Direct sync.
func classifyFailure(err error, account accounts.Account) (class failureClass, ok bool) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrCheckpointed) || errors.Is(err, ErrClosed) ||
		errors.Is(err, sqlite.ErrSourceChanged) || errors.Is(err, accounts.ErrUnknownAccount) {
		return failureClass{}, false
	}
	name := providerName(account)
	transient := func(problem string) failureClass {
		c := failureClass{problem: problem, action: actionRetry}
		switch problem {
		case problemOffline:
			c.reason = fmt.Sprintf("Plainpost can't reach %s. Check your internet connection.", name)
		case problemTimeout:
			c.reason = fmt.Sprintf("%s isn't answering in time.", name)
		case problemRateLimited:
			c.reason = fmt.Sprintf("%s asked Plainpost to slow down.", name)
		case problemServerUnavailable:
			c.reason = fmt.Sprintf("%s is unavailable right now.", name)
		default:
			c.reason = fmt.Sprintf("Plainpost couldn't update %s.", account.Email)
		}
		return c
	}
	refused := func() failureClass {
		if account.Auth == accounts.AuthPassword {
			password := "the password"
			if name == "Gmail" {
				password = "the app password"
			}
			return failureClass{problem: problemPasswordRefused, actionable: true, action: actionUpdatePassword,
				reason: fmt.Sprintf("%s refused %s for %s.", name, password, account.Email)}
		}
		return failureClass{problem: problemSignInExpired, actionable: true, action: actionSignInAgain,
			reason: fmt.Sprintf("%s needs you to sign in to %s again.", name, account.Email)}
	}
	// A TLS failure is retried like a transient one, since a flaky network or a captive portal can break a handshake,
	// so it shows only once it lasts; a certificate this side refused doesn't heal on its own and shows at once
	// (provider.ErrCertificateRefused, issue #51).
	certificate := failureClass{problem: problemCertificate, action: actionCheckServerSettings,
		reason: fmt.Sprintf("Plainpost couldn't make a secure connection to %s.", name)}
	if errors.Is(err, provider.ErrCertificateRefused) {
		certificate.actionable = true
		certificate.reason = fmt.Sprintf("Plainpost didn't connect to %s: its certificate isn't trusted. Check the server settings.", name)
	}
	permission := failureClass{problem: problemPermission, actionable: true, action: actionCheckAccount,
		reason: fmt.Sprintf("%s didn't let Plainpost read the mail of %s. Check that IMAP access is on.", name, account.Email)}

	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case provider.TagAuthentication:
			return refused(), true
		case provider.TagTLS:
			return certificate, true
		case provider.TagPermission:
			return permission, true
		case provider.TagRateLimited:
			c := transient(problemRateLimited)
			c.retryAfter = providerErr.RetryAfter
			return c, true
		case provider.TagUnavailable, provider.TagClosed:
			switch providerErr.Detail {
			case provider.DetailDNS, provider.DetailUnreachable:
				return transient(problemOffline), true
			case provider.DetailTimeout:
				return transient(problemTimeout), true
			case provider.DetailTLS:
				return certificate, true
			case provider.DetailRateLimited:
				return transient(problemRateLimited), true
			}
			return transient(problemServerUnavailable), true
		}
		return transient(problemOther), true
	}
	var accountErr *accounts.ProviderError
	if errors.As(err, &accountErr) && accountErr.Failure != nil {
		// A token refresh's HTTP answer (an IMAP refusal has no status): the refresh's own classification.
		if issuer, ok := oauthIssuer(account); ok && accountErr.Failure.HTTPStatus != 0 {
			switch accounts.ClassifyRefreshFailure(issuer, accountErr.Failure) {
			case accounts.RefreshClientRejected:
				// The provider refused this build's OAuth client (invalid_client): nothing the user's sign-in fixes.
				return failureClass{problem: problemOther, actionable: true, action: actionNone,
					reason: fmt.Sprintf("%s refused Plainpost's sign-in for this version of the app. Update Plainpost, or contact support if it continues.", name)}, true
			case accounts.RefreshUnavailable:
				return transient(problemServerUnavailable), true
			}
		}
		switch accountErr.Failure.Kind {
		case failure.AuthFailed, failure.InvalidCredentialCharacters:
			return refused(), true
		case failure.AuthDisabled:
			return permission, true
		case failure.TLS:
			return certificate, true
		case failure.MechanismUnavailable:
			return failureClass{problem: problemOther, actionable: true, action: actionCheckServerSettings,
				reason: fmt.Sprintf("%s doesn't offer the sign-in Plainpost uses for %s.", name, account.Email)}, true
		case failure.Timeout:
			return transient(problemTimeout), true
		case failure.Unavailable:
			return transient(problemServerUnavailable), true
		}
		return transient(problemOther), true
	}
	var credentialErr *accounts.CredentialError
	if errors.As(err, &credentialErr) {
		if errors.Is(credentialErr.Err, host.ErrSecretNotFound) {
			c := refused()
			c.problem = problemCredentialMissing
			if account.Auth == accounts.AuthPassword {
				c.reason = fmt.Sprintf("Plainpost doesn't have the password for %s.", account.Email)
			} else {
				c.reason = fmt.Sprintf("Plainpost isn't signed in to %s.", account.Email)
			}
			return c, true
		}
		// The keychain can't be read now (an iPhone before its first unlock): it will be.
		return transient(problemOther), true
	}
	switch netfailure.Of(err) {
	case netfailure.DNS, netfailure.Unreachable:
		return transient(problemOffline), true
	case netfailure.Timeout:
		return transient(problemTimeout), true
	}
	return transient(problemOther), true
}

// providerName is how a reason names the account's provider.
func providerName(account accounts.Account) string {
	host := strings.ToLower(account.IMAP.Host)
	switch {
	case account.Auth == accounts.AuthOAuthGoogle, strings.HasSuffix(host, "gmail.com"), strings.HasSuffix(host, "googlemail.com"):
		return "Gmail"
	case account.Auth == accounts.AuthOAuthMicrosoft, strings.Contains(host, "outlook"), strings.Contains(host, "office365"),
		strings.Contains(host, "hotmail"):
		return "Outlook"
	case strings.HasSuffix(host, "mail.me.com"), strings.Contains(host, "icloud"):
		return "iCloud Mail"
	case strings.Contains(host, "yahoo"):
		return "Yahoo Mail"
	case strings.Contains(host, "fastmail"):
		return "Fastmail"
	case strings.Contains(host, "aol.com"):
		return "AOL Mail"
	}
	return "The mail server"
}

// healthAfterSuccess is the record after a pass that succeeded.
func healthAfterSuccess(record sqlite.SyncHealthRecord, now time.Time) sqlite.SyncHealthRecord {
	at := unixSeconds(now)
	return sqlite.SyncHealthRecord{State: healthOK, LastSuccessAt: at, UpdatedAt: at, Activity: record.Activity}
}

// healthAfterFailure is the record after a failed pass of class, and when to retry (0: the engine doesn't; an
// actionable failure waits for the user, and the host's own passes keep trying). A transient failure after an
// actionable one (offline for a moment while the password is still wrong) leaves the actionable failure as it is:
// only a pass that succeeds, or another actionable failure, replaces it.
func healthAfterFailure(record sqlite.SyncHealthRecord, class failureClass, now time.Time) (sqlite.SyncHealthRecord, time.Duration) {
	at := unixSeconds(now)
	if record.State == healthFailing && record.Actionable && !class.actionable {
		record.Failures++
		record.UpdatedAt = at
		return record, 0
	}
	next := sqlite.SyncHealthRecord{State: healthRetrying, Since: record.Since, Failures: record.Failures + 1,
		Problem: class.problem, Reason: class.reason, Action: class.action, LastSuccessAt: record.LastSuccessAt,
		UpdatedAt: at, Activity: record.Activity}
	if record.State == healthOK || record.State == "" || record.Since == 0 {
		next.Since, next.Failures = at, 1
	}
	if class.actionable {
		next.State, next.Actionable = healthFailing, true
		return next, 0
	}
	elapsed := time.Duration((at - next.Since) * float64(time.Second))
	if next.Failures >= FailingAfterFailures && elapsed >= FailingAfter {
		next.State = healthFailing
	}
	delay := healthRetryDelay(next.Failures)
	if class.retryAfter > delay {
		delay = min(class.retryAfter, time.Hour)
	}
	next.NextRetryAt = at + delay.Seconds()
	return next, delay
}

// healthRetryDelay is the wait before the engine retries after failures passes failed in a row.
func healthRetryDelay(failures int) time.Duration {
	delay := healthFirstRetry
	for i := 1; i < failures && delay < healthMaxRetry; i++ {
		delay *= 2
	}
	return min(delay, healthMaxRetry)
}

// healthRecord is the account's record, from memory or the store.
func (e *Engine) healthRecord(ctx context.Context, accountID string) sqlite.SyncHealthRecord {
	e.mu.Lock()
	record, ok := e.health[accountID]
	e.mu.Unlock()
	if ok {
		return record
	}
	if e.cfg.Store != nil {
		if stored, found, err := e.cfg.Store.SyncHealth(ctx, accountID); err == nil && found {
			record = stored
		}
	}
	return record
}

// saveHealth keeps the account's record in memory and in the store. Nothing is written for an account forgotten
// since its pass began (ForgetAccount): a pass still running can't bring a purged record back.
func (e *Engine) saveHealth(ctx context.Context, accountID string, record sqlite.SyncHealthRecord) {
	e.mu.Lock()
	if e.forgotten[accountID] {
		e.mu.Unlock()
		return
	}
	e.health[accountID] = record
	e.mu.Unlock()
	if e.cfg.Store == nil {
		return
	}
	if err := e.cfg.Store.SetSyncHealth(context.WithoutCancel(ctx), accountID, record); err != nil &&
		!errors.Is(err, sqlite.ErrReadOnly) {
		e.log("device sync: sync health: " + err.Error())
	}
}

// recordOutcome moves the account's health on after a pass (passErr nil: it succeeded) and schedules the quiet retry
// a transient failure gets. It answers the error the pass's caller sees: none while the failure is retried quietly.
func (e *Engine) recordOutcome(ctx context.Context, account accounts.Account, passErr error) error {
	if passErr != nil && ctx.Err() != nil {
		return passErr // stopped, not failed
	}
	record := e.healthRecord(ctx, account.ID)
	if passErr == nil {
		e.cancelRetry(account.ID)
		e.saveHealth(ctx, account.ID, healthAfterSuccess(record, e.cfg.Now()))
		return nil
	}
	class, failed := classifyFailure(passErr, account)
	if !failed {
		return passErr
	}
	next, delay := healthAfterFailure(record, class, e.cfg.Now())
	e.saveHealth(ctx, account.ID, next)
	e.log(fmt.Sprintf("device sync: %s pass failed (%s, %s, %d in a row): %v", account.ID, class.problem, next.State, next.Failures, passErr))
	if delay > 0 {
		e.scheduleRetry(account.ID, delay)
	}
	if next.State == healthRetrying {
		return &RetryingError{Err: passErr}
	}
	return passErr
}

// RetryingError is a failed pass the engine retries quietly (the account's health is retrying): the ffi answers the
// pass as accepted, so the apps show no failure for it.
type RetryingError struct{ Err error }

func (e *RetryingError) Error() string { return "device sync: retrying after: " + e.Err.Error() }
func (e *RetryingError) Unwrap() error { return e.Err }

// scheduleRetry runs a background pass of the account after delay, unless one is already due sooner, the engine is
// suspended or closed by then, or a pass succeeds first (cancelRetry).
func (e *Engine) scheduleRetry(accountID string, delay time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	due := e.cfg.Now().Add(delay)
	if existing, ok := e.retries[accountID]; ok {
		if !existing.due.After(due) {
			return
		}
		existing.timer.Stop()
	}
	entry := &retryEntry{due: due}
	entry.timer = time.AfterFunc(delay, func() {
		e.mu.Lock()
		current := e.retries[accountID] == entry
		if current {
			delete(e.retries, accountID)
		}
		skip := !current || e.closed || e.journalPaused
		e.mu.Unlock()
		if skip {
			return
		}
		if err := e.SyncNow(e.lifetime, Request{AccountID: accountID, Trigger: TriggerBackground}); err != nil &&
			e.lifetime.Err() == nil {
			var retrying *RetryingError
			if !errors.As(err, &retrying) {
				e.log("device sync: retry pass: " + err.Error())
			}
		}
	})
	e.retries[accountID] = entry
}

type retryEntry struct {
	due   time.Time
	timer *time.Timer
}

func (e *Engine) cancelRetry(accountID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if existing, ok := e.retries[accountID]; ok {
		existing.timer.Stop()
		delete(e.retries, accountID)
	}
}

func (e *Engine) stopRetries() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, entry := range e.retries {
		entry.timer.Stop()
		delete(e.retries, id)
	}
}

// setActivity records what the account's running pass works on (nil: the pass ended), for the apps' status line.
func (e *Engine) setActivity(ctx context.Context, accountID string, activity *sqlite.SyncActivityRecord) {
	record := e.healthRecord(ctx, accountID)
	if activity == nil && record.Activity == nil {
		return
	}
	if activity != nil && record.Activity != nil && activity.MailboxPath == record.Activity.MailboxPath &&
		activity.Kind == record.Activity.Kind {
		return
	}
	record.Activity = activity
	e.saveHealth(ctx, accountID, record)
}

// oauthIssuer is an OAuth account's token issuer.
func oauthIssuer(account accounts.Account) (provider.OAuthProvider, bool) {
	switch account.Auth {
	case accounts.AuthOAuthGoogle:
		return provider.OAuthGoogle, true
	case accounts.AuthOAuthMicrosoft:
		return provider.OAuthMicrosoft, true
	}
	return "", false
}

// ForgetAccount drops an account's sync health and activity, in memory and in the store, with its quiet retry and
// any deferred work: the account was removed, or it left Direct sync (its Sync Node syncs it now). A pass of it still
// running writes no record again; the account's next pass (registered again, or back from the Node) starts afresh.
func (e *Engine) ForgetAccount(accountID string) {
	e.cancelRetry(accountID)
	e.mu.Lock()
	delete(e.health, accountID)
	e.forgotten[accountID] = true
	if _, running := e.continuations[accountID]; running {
		e.continuations[accountID] = []string{}
	}
	e.mu.Unlock()
	if e.cfg.Store != nil {
		if err := e.cfg.Store.DeleteSyncHealth(context.WithoutCancel(e.lifetime), accountID); err != nil &&
			!errors.Is(err, sqlite.ErrReadOnly) {
			e.log("device sync: forgetting sync health: " + err.Error())
		}
	}
}

// remember lets a pass that holds the account's lane write its record again (after ForgetAccount: an account
// registered again). A pass of the forgotten registration had the lane before this one, so it has ended.
func (e *Engine) remember(accountID string) {
	e.mu.Lock()
	delete(e.forgotten, accountID)
	e.mu.Unlock()
}
