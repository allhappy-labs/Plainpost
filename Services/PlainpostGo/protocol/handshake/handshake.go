// Package handshake is the version handshake between a client and a Sync Node (team-foundations design §3.2,
// decision D4, issue #22; Protocol/node-sync-v1/errors.md "Version handshake").
//
// Every request, signed or not, says who is asking:
//
//	Plainpost-Client: ios/1.4.0 protocol=1
//	Plainpost-Features: delta_wait.v1 mutation_recorded.v1
//
// and every answer says what answered:
//
//	Plainpost-Node: protocol=1
//
// None of it is signed: it chooses between answers the client is entitled to anyway. A Node refuses a client below
// its minimum level (client_update_required), and a client refuses a Node two levels below its own ("Update your
// Sync Node"). The protocol level is one integer for the whole node-sync surface. It rises when a strict family
// changes in a way an older reader cannot skip, or when a new signing kind or role appears.
//
// The Go core writes the request headers (core/nodeclient/transport) and judges the Node (core/nodeclient/reach);
// the Swift transport writes them too (NodeTLSClient); the Node reads them (internal/node/clientapi).
// Protocol/node-session-v1/fixtures/handshake-v1.json pins every rule here for both languages.
package handshake

import (
	"regexp"
	"strconv"
	"strings"
)

const (
	// ClientHeader and FeaturesHeader are the request headers; NodeHeader is the answer's.
	ClientHeader   = "Plainpost-Client"
	FeaturesHeader = "Plainpost-Features"
	NodeHeader     = "Plainpost-Node"
	// Level is the protocol level this code speaks. Level 1 is the first, and may change freely until the
	// clean-break cutover freezes it (design §4.6).
	Level = 1
	// MaxLevel bounds a level on the wire; MaxFeatures the features a client names.
	MaxLevel    = 9999
	MaxFeatures = 64
	// MutationRecorded is the feature a client names when it understands a mutation answered "recorded" (it was
	// the Plainpost-Mutation-Answers header before the handshake).
	MutationRecorded = "mutation_recorded.v1"
	// DeltaAccountReset is the feature a client names when it reads a mail delta page's resetAccounts (issue #84,
	// NA-1): its all-account delta cursor is then bound per account, so an account added, removed or rescoped resets
	// only that account (the device snapshots it again on its own) instead of every cursor. A client that doesn't
	// name it keeps the whole-scope binding: any scope change answers stale_cursor, and it mirrors everything again.
	DeltaAccountReset = "delta_account_reset.v1"
	// UserRecordGeneration is the feature a client names when it reads a user-record changes page's generation
	// (issue #84): the Node's restore generation, which the client keeps beside its cursor and compares, so a
	// cursor from before a restore is noticed even once new writes carried the restored head past it.
	UserRecordGeneration = "user_record_generation.v1"
	// BulkMailListingSummary is the feature a client names when it reads a bulk_mail job in a scheduled-jobs
	// listing as its payloadBytes and payloadDigest (#46): the Node then never lists a bulk_mail payload, so core
	// bulk intents of 163840 bytes each keep the listing within the 1 MiB response cap. A client that doesn't name
	// it is listed only the bulk_mail jobs whose payload holds at most 16384 bytes, with their payloads.
	BulkMailListingSummary = "bulk_mail_listing_summary.v1"
)

// Client is what a request's headers say of its client.
type Client struct {
	// Platform is the kind of client: ios, macos, android, windows, agent, linux.
	Platform string
	// Version is the client's own release, for a person reading the Node's log.
	Version string
	// Level is the client's protocol level, 1 or more.
	Level uint16
	// Features are the feature strings the client understands, ascending and distinct (name.vN).
	Features []string
}

// Has reports whether the client named feature.
func (c Client) Has(feature string) bool {
	for _, own := range c.Features {
		if own == feature {
			return true
		}
	}
	return false
}

var (
	platformPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	versionPattern  = regexp.MustCompile(`^[0-9A-Za-z.+_-]{1,32}$`)
	featurePattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}\.v[0-9]{1,4}$`)
	levelPattern    = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)
	paramPattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}=[!-~]{1,64}$`)
)

func validFeatures(features []string) bool {
	if len(features) > MaxFeatures {
		return false
	}
	for index, feature := range features {
		if !featurePattern.MatchString(feature) || index > 0 && features[index-1] >= feature {
			return false
		}
	}
	return true
}

// ClientValue is the Plainpost-Client value for c, and FeaturesValue the Plainpost-Features value (empty: the
// header is left out). ok is false for a client that cannot be written.
func (c Client) ClientValue() (value string, ok bool) {
	if !platformPattern.MatchString(c.Platform) || !versionPattern.MatchString(c.Version) || c.Level == 0 || c.Level > MaxLevel {
		return "", false
	}
	return c.Platform + "/" + c.Version + " protocol=" + strconv.FormatUint(uint64(c.Level), 10), true
}

// FeaturesValue is the Plainpost-Features value: the features, ascending, separated by single spaces.
func (c Client) FeaturesValue() (value string, ok bool) {
	if !validFeatures(c.Features) {
		return "", false
	}
	return strings.Join(c.Features, " "), true
}

// Reading is how a request's handshake headers read.
type Reading int

const (
	// Declared: the headers name a client.
	Declared Reading = iota
	// Missing: the request has no Plainpost-Client header. It is below every minimum.
	Missing
	// Malformed: a header is there and cannot be read. The request is invalid.
	Malformed
)

// ParseClient reads a request's headers; hasClient is whether Plainpost-Client was sent at all. The client value is
// "<platform>/<version> protocol=<level>"; further "name=value" words after it are for a later level and skipped.
// The features value is feature strings, ascending and distinct, separated by single spaces; no header is no
// features.
func ParseClient(client string, hasClient bool, features string) (Client, Reading) {
	if !hasClient {
		return Client{}, Missing
	}
	words := strings.Split(client, " ")
	if len(words) < 2 {
		return Client{}, Malformed
	}
	platform, version, found := strings.Cut(words[0], "/")
	level, isLevel := strings.CutPrefix(words[1], "protocol=")
	if !found || !platformPattern.MatchString(platform) || !versionPattern.MatchString(version) || !isLevel || !levelPattern.MatchString(level) {
		return Client{}, Malformed
	}
	for _, word := range words[2:] {
		if !paramPattern.MatchString(word) || strings.HasPrefix(word, "protocol=") {
			return Client{}, Malformed
		}
	}
	parsed, _ := strconv.ParseUint(level, 10, 16)
	declared := Client{Platform: platform, Version: version, Level: uint16(parsed)}
	if features != "" {
		declared.Features = strings.Split(features, " ")
		if !validFeatures(declared.Features) {
			return Client{}, Malformed
		}
	}
	return declared, Declared
}

// NodeValue is the Plainpost-Node value of a Node at level.
func NodeValue(level uint16) string { return "protocol=" + strconv.FormatUint(uint64(level), 10) }

// ParseNode reads a Plainpost-Node value. A Node that sends none, or one that cannot be read, predates the
// handshake: level 0.
func ParseNode(value string) uint16 {
	words := strings.Split(value, " ")
	level, isLevel := strings.CutPrefix(words[0], "protocol=")
	if !isLevel || !levelPattern.MatchString(level) {
		return 0
	}
	parsed, _ := strconv.ParseUint(level, 10, 16)
	return uint16(parsed)
}

// MinimumClientLevel is the lowest client level a Node at nodeLevel serves to a client on platform. A hosted Node
// requires its own level of our Apple apps, which ship with the managed tier, and one below of everything else
// (Android, Windows, agents); a self-hosted Node accepts one below from everyone. Level 1 is the lowest there is.
func MinimumClientLevel(nodeLevel uint16, hosted bool, platform string) uint16 {
	if hosted && (platform == "ios" || platform == "macos") {
		return max(nodeLevel, 1)
	}
	return max(nodeLevel, 2) - 1
}

// Admission is a Node's answer to a request's handshake.
type Admission int

const (
	// Served: the client is at or above the Node's minimum for it.
	Served Admission = iota
	// InvalidRequest: a handshake header cannot be read.
	InvalidRequest
	// ClientUpdateRequired: the client is below the minimum, or sent no Plainpost-Client at all.
	ClientUpdateRequired
)

// Admit decides a request for a Node at nodeLevel: the client it names, the answer, and the minimum level the Node
// serves that client (what client_update_required carries as minimumProtocol).
func Admit(nodeLevel uint16, hosted bool, client string, hasClient bool, features string) (Client, Admission, uint16) {
	declared, reading := ParseClient(client, hasClient, features)
	switch reading {
	case Missing:
		return Client{}, ClientUpdateRequired, MinimumClientLevel(nodeLevel, hosted, "")
	case Malformed:
		return Client{}, InvalidRequest, 0
	}
	minimum := MinimumClientLevel(nodeLevel, hosted, declared.Platform)
	if declared.Level < minimum {
		return declared, ClientUpdateRequired, minimum
	}
	return declared, Served, minimum
}

// NodeStanding is how a client reads the level of the Node it talks to.
type NodeStanding int

const (
	// NodeCurrent: the Node is at the client's level or above. A Node above decides for itself whether it still
	// serves this client.
	NodeCurrent NodeStanding = iota
	// NodeOneBelow: the client uses its path for the level before its own.
	NodeOneBelow
	// NodeUpdateRequired: two levels below or more. The person has to update the Sync Node.
	NodeUpdateRequired
)

// JudgeNode is the client's window: a Node at its level or one below is used, one further below is not.
func JudgeNode(clientLevel, nodeLevel uint16) NodeStanding {
	switch {
	case nodeLevel >= clientLevel:
		return NodeCurrent
	case nodeLevel+1 == clientLevel:
		return NodeOneBelow
	}
	return NodeUpdateRequired
}

// Failure is how a client reads an answer it could not decode.
type Failure int

const (
	// InvalidResponse: the Node sent something this client should have been able to read.
	InvalidResponse Failure = iota
	// UpdateClient: the Node is at a higher level than the client, so the answer is one a newer client reads. The
	// person has to update Plainpost; it is not the Node being unavailable.
	UpdateClient
)

// JudgeDecodeFailure reads a strict decode failure against the Node's level.
func JudgeDecodeFailure(clientLevel, nodeLevel uint16) Failure {
	if nodeLevel > clientLevel {
		return UpdateClient
	}
	return InvalidResponse
}
