package linkwire

// StateStopped is a link Central refused for good (its credential can't be
// resumed: the link was deleted or replaced at Central). Push through the
// link has stopped; the Node falls back to the push it had before the link
// where it still has one (a moved Central account), and a member device
// turns notifications on again. It is reported in node.central-link-state.v1
// and /v1/status's "centralLink" as {"features":[],"state":"stopped"}.
const StateStopped = "stopped"
