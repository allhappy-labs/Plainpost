package actionpolicy

import "github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"

// ResultStatus is an action result's status (design, section 2.2). Only done and partial results carry data.
type ResultStatus string

const (
	StatusDone              ResultStatus = "done"
	StatusQueued            ResultStatus = "queued"
	StatusPartial           ResultStatus = "partial"
	StatusNeedsConfirmation ResultStatus = "needsConfirmation"
	StatusDenied            ResultStatus = "denied"
)

// ResultUntrusted is a result's `untrusted`: it carries third-party mail text (sender, subject, body, snippet). That
// is a done or partial result of an action whose entry says readsUntrusted (design, section 4.3); a queued,
// unconfirmed or denied result returns no mail.
func ResultUntrusted(entry mailactionsv1.ActionCatalogEntry, status ResultStatus) bool {
	return entry.ReadsUntrusted && (status == StatusDone || status == StatusPartial)
}

// RunTainted is the run's taint after a result: once tainted it stays so, an untrusted result taints it, and an
// external actor's run is always tainted, because the core can't see what else it read (design, section 4.3).
// Decide reads it as Context.Tainted on the run's next call.
func RunTainted(tainted bool, actor Actor, resultUntrusted bool) bool {
	return tainted || resultUntrusted || actor.External()
}
