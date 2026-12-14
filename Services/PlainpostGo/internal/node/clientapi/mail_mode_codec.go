package clientapi

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	mailCapabilitiesKind              = "node-sync.mail-capabilities.v1"
	mailAccountsResultKind            = "node-sync.mail-accounts-result.v1"
	googleTokenImportRequestKind      = "node-sync.google-token-import-request.v1"
	imapProviderImportKind            = "node-sync.imap-provider-import-request.v1"
	providerImportResultKind          = "node-sync.provider-import-result.v1"
	providerRemoveRequestKind         = "node-sync.provider-remove-request.v1"
	providerRemoveResultKind          = "node-sync.provider-remove-result.v1"
	accountSnapshotRequestKind        = "node-sync.account-snapshot-request.v1"
	mirrorCoordinatesRequestKind      = "node-sync.mirror-coordinates-request.v1"
	mirrorCoordinatesResultKind       = "node-sync.mirror-coordinates-result.v1"
	mailDeltaPageKind                 = "node-sync.mail-delta-page.v1"
	googleProviderCapabilitiesKind    = "node-sync.google-provider-capabilities.v1"
	googleAuthorizeRequestKind        = "node-sync.google-authorize-request.v1"
	gmailPasswordImportRequestKind    = "node-sync.gmail-password-import-request.v1"
	microsoftProviderCapabilitiesKind = "node-sync.microsoft-provider-capabilities.v1"
	microsoftAuthorizeRequestKind     = "node-sync.microsoft-authorize-request.v1"
	mailCapabilitiesVersion           = "1"

	maxProviderIdentityBytes  = nodesyncv1.MailModeProviderIdentityMaxUTF8Bytes
	maxCredentialSecretBytes  = nodesyncv1.MailModeCredentialSecretMaxUTF8Bytes
	maxMailUsernameBytes      = nodesyncv1.MailModeUsernameMaxUTF8Bytes
	maxMailHostBytes          = nodesyncv1.MailModeHostMaxUTF8Bytes
	maxMailboxPathBytes       = nodesyncv1.MailModeMailboxPathMaxUTF8Bytes
	maxAuthorizationCodeBytes = nodesyncv1.MailModeAuthorizationCodeMaxUTF8Bytes
	maxGmailAppPasswordBytes  = nodesyncv1.MailModeGmailAppPasswordMaxUTF8Bytes
)

// Wire structs declare fields in sorted key order: canonicalJSON emits
// declaration order and decodeCanonical compares bytes.
type mailCapabilitiesWire struct {
	GoogleImport      bool   `json:"googleImport"`
	IMAPImport        bool   `json:"imapImport"`
	Kind              string `json:"kind"`
	MailboxLimit      int    `json:"mailboxLimit,omitempty"`
	MirrorCoordinates bool   `json:"mirrorCoordinates"`
	MultiAccount      bool   `json:"multiAccount"`
	Version           string `json:"version"`
}

type mailAccountWire struct {
	Assignments      []discoveredMailboxWire `json:"assignments"`
	LogicalMailboxID string                  `json:"logicalMailboxID"`
	Primary          bool                    `json:"primary"`
	ProviderIdentity string                  `json:"providerIdentity"`
	ProviderKind     string                  `json:"providerKind"`
	Reason           ProblemReason           `json:"reason,omitempty"`
	State            MailAccountState        `json:"state"`
}

type mailAccountsResultWire struct {
	Accounts     []mailAccountWire `json:"accounts"`
	Kind         string            `json:"kind"`
	PrimaryState MailPrimaryState  `json:"primaryState"`
	// Pointers, so a member that is present and empty or null is told from one left out: only the last is valid.
	Removed     *[]string `json:"removed,omitempty"`
	Unavailable *[]string `json:"unavailable,omitempty"`
}

type mailDeltaPageWire struct {
	Changes          []changeWire `json:"changes"`
	Kind             string       `json:"kind"`
	NextCursor       string       `json:"nextCursor"`
	ResetAccounts    *[]string    `json:"resetAccounts,omitempty"`
	Revision         string       `json:"revision"`
	TrustHeadChanged bool         `json:"trustHeadChanged,omitempty"`
	WaitingAccounts  []string     `json:"waitingAccounts"`
}

type googleTokenImportRequestWire struct {
	ExpectedProviderIdentity string `json:"expectedProviderIdentity"`
	Kind                     string `json:"kind"`
	LogicalMailboxID         string `json:"logicalMailboxID"`
	RefreshToken             string `json:"refreshToken"`
}

type googleProviderCapabilitiesWire struct {
	GoogleAuthorize bool   `json:"googleAuthorize"`
	Kind            string `json:"kind"`
}

type googleAuthorizeRequestWire struct {
	AuthorizationCode        string `json:"authorizationCode"`
	CodeVerifier             string `json:"codeVerifier"`
	ExpectedProviderIdentity string `json:"expectedProviderIdentity"`
	Kind                     string `json:"kind"`
	LogicalMailboxID         string `json:"logicalMailboxID"`
	RedirectURI              string `json:"redirectURI"`
}

type microsoftProviderCapabilitiesWire struct {
	Authorize bool     `json:"authorize"`
	ClientID  string   `json:"clientID,omitempty"`
	Kind      string   `json:"kind"`
	Scopes    []string `json:"scopes"`
}

type microsoftAuthorizeRequestWire struct {
	AuthorizationCode        string `json:"authorizationCode"`
	CodeVerifier             string `json:"codeVerifier"`
	ExpectedProviderIdentity string `json:"expectedProviderIdentity"`
	Kind                     string `json:"kind"`
	LogicalMailboxID         string `json:"logicalMailboxID"`
	RedirectURI              string `json:"redirectURI"`
}

type mailEndpointWire struct {
	Host     string `json:"host"`
	Port     string `json:"port"`
	Security string `json:"security"`
}

type mailboxRolePathsWire struct {
	Archive *string `json:"archive,omitempty"`
	Drafts  string  `json:"drafts"`
	Inbox   string  `json:"inbox"`
	Sent    string  `json:"sent"`
	Trash   string  `json:"trash"`
}

type imapProviderImportRequestWire struct {
	ExpectedProviderIdentity string               `json:"expectedProviderIdentity"`
	IMAP                     mailEndpointWire     `json:"imap"`
	Kind                     string               `json:"kind"`
	LogicalMailboxID         string               `json:"logicalMailboxID"`
	Password                 string               `json:"password"`
	Roles                    mailboxRolePathsWire `json:"roles"`
	SMTP                     mailEndpointWire     `json:"smtp"`
	Username                 string               `json:"username"`
}

type gmailPasswordImportRequestWire struct {
	ExpectedProviderIdentity string               `json:"expectedProviderIdentity"`
	Kind                     string               `json:"kind"`
	LogicalMailboxID         string               `json:"logicalMailboxID"`
	Password                 string               `json:"password"`
	Roles                    mailboxRolePathsWire `json:"roles"`
}

type providerImportResultWire struct {
	Assignments      []discoveredMailboxWire `json:"assignments"`
	Kind             string                  `json:"kind"`
	LogicalMailboxID string                  `json:"logicalMailboxID"`
	ProviderIdentity string                  `json:"providerIdentity"`
	State            ProviderImportState     `json:"state"`
}

type providerRemoveRequestWire struct {
	ExpectedProviderIdentity string `json:"expectedProviderIdentity"`
	Kind                     string `json:"kind"`
	LogicalMailboxID         string `json:"logicalMailboxID"`
}

type providerRemoveResultWire struct {
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	State            string `json:"state"`
}

type accountSnapshotRequestWire struct {
	After            string `json:"after"`
	Kind             string `json:"kind"`
	Limit            uint16 `json:"limit"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}

type mirrorCoordinatesRequestWire struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
}

type mirrorMembershipWire struct {
	Flags            []string `json:"flags"`
	LogicalMailboxID string   `json:"logicalMailboxID"`
	MailboxPath      string   `json:"mailboxPath"`
	UID              string   `json:"uid"`
	UIDValidity      string   `json:"uidValidity"`
}

type mirrorCoordinateWire struct {
	Memberships  []mirrorMembershipWire `json:"memberships"`
	MessageID    string                 `json:"messageID"`
	RFCMessageID *string                `json:"rfcMessageID"`
}

type mirrorCoordinatesResultWire struct {
	Kind    string                 `json:"kind"`
	Records []mirrorCoordinateWire `json:"records"`
}

func DecodeMailCapabilitiesV1(raw []byte) (MailCapabilities, error) {
	var w mailCapabilitiesWire
	if err := decodeMailModeFamily(raw, mailCapabilitiesKind, &w); err != nil || w.Kind != mailCapabilitiesKind || w.Version != mailCapabilitiesVersion || !validMailboxLimit(w.MailboxLimit) {
		return MailCapabilities{}, invalid("mail capabilities")
	}
	return MailCapabilities{GoogleImport: w.GoogleImport, IMAPImport: w.IMAPImport, MirrorCoordinates: w.MirrorCoordinates, MultiAccount: w.MultiAccount, MailboxLimit: w.MailboxLimit}, nil
}

func EncodeMailCapabilitiesV1(v MailCapabilities) ([]byte, error) {
	if !validMailboxLimit(v.MailboxLimit) {
		return nil, invalid("mail capabilities")
	}
	return encodeMailModeFamily(mailCapabilitiesKind, mailCapabilitiesWire{GoogleImport: v.GoogleImport, IMAPImport: v.IMAPImport, Kind: mailCapabilitiesKind, MailboxLimit: v.MailboxLimit, MirrorCoordinates: v.MirrorCoordinates, MultiAccount: v.MultiAccount, Version: mailCapabilitiesVersion})
}

// maxMailboxLimit is the mail-accounts listing bound: a cap above it could
// not be listed.
const maxMailboxLimit = nodesyncv1.MailModeMailCapabilitiesMailboxLimitMaximum

// validMailboxLimit: zero is no cap (omitted); a cap is 1...200. An explicit
// zero on the wire is not canonical, so decodeCanonical refuses it first.
func validMailboxLimit(limit int) bool { return limit >= 0 && limit <= maxMailboxLimit }

func DecodeMailAccountsResultV1(raw []byte) (MailAccountsResult, error) {
	var w mailAccountsResultWire
	if err := decodeMailModeFamily(raw, mailAccountsResultKind, &w); err != nil || w.Kind != mailAccountsResultKind {
		return MailAccountsResult{}, invalid("mail accounts result")
	}
	v := MailAccountsResult{Accounts: make([]MailAccount, len(w.Accounts)), PrimaryState: w.PrimaryState}
	for index, account := range w.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return MailAccountsResult{}, err
		}
		assignments, err := decodeDiscoveredMailboxesV1(account.Assignments)
		if err != nil {
			return MailAccountsResult{}, err
		}
		v.Accounts[index] = MailAccount{Assignments: assignments, LogicalMailboxID: logical, Primary: account.Primary, ProviderIdentity: account.ProviderIdentity, ProviderKind: account.ProviderKind, Reason: account.Reason, State: account.State}
	}
	var err error
	if v.Removed, err = decodeNamedMailAccountsV1(w.Removed); err != nil {
		return MailAccountsResult{}, err
	}
	if v.Unavailable, err = decodeNamedMailAccountsV1(w.Unavailable); err != nil {
		return MailAccountsResult{}, err
	}
	return v, v.validate()
}

// decodeNamedMailAccountsV1 reads the catalog's removed or unavailable member: left out, or a list that is not empty.
func decodeNamedMailAccountsV1(wire *[]string) ([]identity.LogicalMailboxID, error) {
	if wire == nil {
		return nil, nil
	}
	if len(*wire) == 0 {
		return nil, invalid("an empty mail accounts list is left out")
	}
	named := make([]identity.LogicalMailboxID, len(*wire))
	for index, value := range *wire {
		var err error
		if named[index], err = DecodeLogicalMailboxIDV1(value); err != nil {
			return nil, err
		}
	}
	return named, nil
}

func encodeNamedMailAccountsV1(named []identity.LogicalMailboxID) (*[]string, error) {
	if len(named) == 0 {
		return nil, nil
	}
	wire := make([]string, len(named))
	for index, value := range named {
		var err error
		if wire[index], err = encodeLogicalMailboxIDV1(value); err != nil {
			return nil, err
		}
	}
	return &wire, nil
}

func EncodeMailAccountsResultV1(v MailAccountsResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	w := mailAccountsResultWire{Accounts: make([]mailAccountWire, len(v.Accounts)), Kind: mailAccountsResultKind, PrimaryState: v.PrimaryState}
	for index, account := range v.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		assignments, err := encodeDiscoveredMailboxesV1(account.Assignments)
		if err != nil {
			return nil, err
		}
		w.Accounts[index] = mailAccountWire{Assignments: assignments, LogicalMailboxID: logical, Primary: account.Primary, ProviderIdentity: account.ProviderIdentity, ProviderKind: account.ProviderKind, Reason: account.Reason, State: account.State}
	}
	var err error
	if w.Removed, err = encodeNamedMailAccountsV1(v.Removed); err != nil {
		return nil, err
	}
	if w.Unavailable, err = encodeNamedMailAccountsV1(v.Unavailable); err != nil {
		return nil, err
	}
	return encodeMailModeFamily(mailAccountsResultKind, w)
}

func DecodeGoogleTokenImportRequestV1(raw []byte) (GoogleTokenImportRequest, error) {
	var w googleTokenImportRequestWire
	if err := decodeMailModeFamily(raw, googleTokenImportRequestKind, &w); err != nil || w.Kind != googleTokenImportRequestKind {
		return GoogleTokenImportRequest{}, invalid("google token import request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return GoogleTokenImportRequest{}, err
	}
	v := GoogleTokenImportRequest{ExpectedProviderIdentity: w.ExpectedProviderIdentity, LogicalMailboxID: logical, RefreshToken: w.RefreshToken}
	if err := v.validate(); err != nil {
		return GoogleTokenImportRequest{}, err
	}
	return v, nil
}

func EncodeGoogleTokenImportRequestV1(v GoogleTokenImportRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(googleTokenImportRequestKind, googleTokenImportRequestWire{ExpectedProviderIdentity: v.ExpectedProviderIdentity, Kind: googleTokenImportRequestKind, LogicalMailboxID: logical, RefreshToken: v.RefreshToken})
}

func DecodeGoogleProviderCapabilitiesV1(raw []byte) (GoogleProviderCapabilities, error) {
	var w googleProviderCapabilitiesWire
	if err := decodeMailModeFamily(raw, googleProviderCapabilitiesKind, &w); err != nil || w.Kind != googleProviderCapabilitiesKind {
		return GoogleProviderCapabilities{}, invalid("google provider capabilities")
	}
	return GoogleProviderCapabilities{GoogleAuthorize: w.GoogleAuthorize}, nil
}

func EncodeGoogleProviderCapabilitiesV1(v GoogleProviderCapabilities) ([]byte, error) {
	return encodeMailModeFamily(googleProviderCapabilitiesKind, googleProviderCapabilitiesWire{GoogleAuthorize: v.GoogleAuthorize, Kind: googleProviderCapabilitiesKind})
}

func DecodeMicrosoftProviderCapabilitiesV1(raw []byte) (MicrosoftProviderCapabilities, error) {
	var w microsoftProviderCapabilitiesWire
	if err := decodeMailModeFamily(raw, microsoftProviderCapabilitiesKind, &w); err != nil || w.Kind != microsoftProviderCapabilitiesKind {
		return MicrosoftProviderCapabilities{}, invalid("microsoft provider capabilities")
	}
	v := MicrosoftProviderCapabilities{Authorize: w.Authorize, ClientID: w.ClientID, Scopes: w.Scopes}
	if err := v.validate(); err != nil {
		return MicrosoftProviderCapabilities{}, err
	}
	return v, nil
}

func EncodeMicrosoftProviderCapabilitiesV1(v MicrosoftProviderCapabilities) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return encodeMailModeFamily(microsoftProviderCapabilitiesKind, microsoftProviderCapabilitiesWire{Authorize: v.Authorize, ClientID: v.ClientID, Kind: microsoftProviderCapabilitiesKind, Scopes: v.Scopes})
}

func DecodeMicrosoftAuthorizeRequestV1(raw []byte) (MicrosoftAuthorizeRequest, error) {
	var w microsoftAuthorizeRequestWire
	if err := decodeMailModeFamily(raw, microsoftAuthorizeRequestKind, &w); err != nil || w.Kind != microsoftAuthorizeRequestKind {
		return MicrosoftAuthorizeRequest{}, invalid("microsoft authorize request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return MicrosoftAuthorizeRequest{}, err
	}
	v := MicrosoftAuthorizeRequest{AuthorizationCode: w.AuthorizationCode, CodeVerifier: w.CodeVerifier, ExpectedProviderIdentity: w.ExpectedProviderIdentity, LogicalMailboxID: logical, RedirectURI: w.RedirectURI}
	if err := v.validate(); err != nil {
		return MicrosoftAuthorizeRequest{}, err
	}
	return v, nil
}

func EncodeMicrosoftAuthorizeRequestV1(v MicrosoftAuthorizeRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(microsoftAuthorizeRequestKind, microsoftAuthorizeRequestWire{
		AuthorizationCode: v.AuthorizationCode, CodeVerifier: v.CodeVerifier, ExpectedProviderIdentity: v.ExpectedProviderIdentity,
		Kind: microsoftAuthorizeRequestKind, LogicalMailboxID: logical, RedirectURI: v.RedirectURI,
	})
}

func DecodeGoogleAuthorizeRequestV1(raw []byte) (GoogleAuthorizeRequest, error) {
	var w googleAuthorizeRequestWire
	if err := decodeMailModeFamily(raw, googleAuthorizeRequestKind, &w); err != nil || w.Kind != googleAuthorizeRequestKind {
		return GoogleAuthorizeRequest{}, invalid("google authorize request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return GoogleAuthorizeRequest{}, err
	}
	v := GoogleAuthorizeRequest{AuthorizationCode: w.AuthorizationCode, CodeVerifier: w.CodeVerifier, ExpectedProviderIdentity: w.ExpectedProviderIdentity, LogicalMailboxID: logical, RedirectURI: w.RedirectURI}
	if err := v.validate(); err != nil {
		return GoogleAuthorizeRequest{}, err
	}
	return v, nil
}

func EncodeGoogleAuthorizeRequestV1(v GoogleAuthorizeRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(googleAuthorizeRequestKind, googleAuthorizeRequestWire{
		AuthorizationCode: v.AuthorizationCode, CodeVerifier: v.CodeVerifier, ExpectedProviderIdentity: v.ExpectedProviderIdentity,
		Kind: googleAuthorizeRequestKind, LogicalMailboxID: logical, RedirectURI: v.RedirectURI,
	})
}

func DecodeIMAPProviderImportRequestV1(raw []byte) (IMAPProviderImportRequest, error) {
	var w imapProviderImportRequestWire
	if err := decodeMailModeFamily(raw, imapProviderImportKind, &w); err != nil || w.Kind != imapProviderImportKind {
		return IMAPProviderImportRequest{}, invalid("imap provider import request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return IMAPProviderImportRequest{}, err
	}
	imap, err := decodeMailEndpointV1(w.IMAP)
	if err != nil {
		return IMAPProviderImportRequest{}, err
	}
	smtp, err := decodeMailEndpointV1(w.SMTP)
	if err != nil {
		return IMAPProviderImportRequest{}, err
	}
	v := IMAPProviderImportRequest{
		ExpectedProviderIdentity: w.ExpectedProviderIdentity, IMAP: imap, SMTP: smtp, LogicalMailboxID: logical,
		Password: w.Password, Username: w.Username,
		Roles: MailboxRolePaths{Archive: w.Roles.Archive, Drafts: w.Roles.Drafts, Inbox: w.Roles.Inbox, Sent: w.Roles.Sent, Trash: w.Roles.Trash},
	}
	if err := v.validate(); err != nil {
		return IMAPProviderImportRequest{}, err
	}
	return v, nil
}

func EncodeIMAPProviderImportRequestV1(v IMAPProviderImportRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(imapProviderImportKind, imapProviderImportRequestWire{
		ExpectedProviderIdentity: v.ExpectedProviderIdentity, IMAP: encodeMailEndpointV1(v.IMAP), Kind: imapProviderImportKind,
		LogicalMailboxID: logical, Password: v.Password,
		Roles: mailboxRolePathsWire{Archive: v.Roles.Archive, Drafts: v.Roles.Drafts, Inbox: v.Roles.Inbox, Sent: v.Roles.Sent, Trash: v.Roles.Trash},
		SMTP:  encodeMailEndpointV1(v.SMTP), Username: v.Username,
	})
}

func DecodeGmailPasswordImportRequestV1(raw []byte) (GmailPasswordImportRequest, error) {
	var w gmailPasswordImportRequestWire
	if err := decodeMailModeFamily(raw, gmailPasswordImportRequestKind, &w); err != nil || w.Kind != gmailPasswordImportRequestKind {
		return GmailPasswordImportRequest{}, invalid("gmail password import request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return GmailPasswordImportRequest{}, err
	}
	v := GmailPasswordImportRequest{
		ExpectedProviderIdentity: w.ExpectedProviderIdentity, LogicalMailboxID: logical, Password: w.Password,
		Roles: MailboxRolePaths{Archive: w.Roles.Archive, Drafts: w.Roles.Drafts, Inbox: w.Roles.Inbox, Sent: w.Roles.Sent, Trash: w.Roles.Trash},
	}
	if err := v.validate(); err != nil {
		return GmailPasswordImportRequest{}, err
	}
	return v, nil
}

func EncodeGmailPasswordImportRequestV1(v GmailPasswordImportRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(gmailPasswordImportRequestKind, gmailPasswordImportRequestWire{
		ExpectedProviderIdentity: v.ExpectedProviderIdentity, Kind: gmailPasswordImportRequestKind, LogicalMailboxID: logical, Password: v.Password,
		Roles: mailboxRolePathsWire{Archive: v.Roles.Archive, Drafts: v.Roles.Drafts, Inbox: v.Roles.Inbox, Sent: v.Roles.Sent, Trash: v.Roles.Trash},
	})
}

func DecodeProviderImportResultV1(raw []byte) (ProviderImportResult, error) {
	var w providerImportResultWire
	if err := decodeMailModeFamily(raw, providerImportResultKind, &w); err != nil || w.Kind != providerImportResultKind {
		return ProviderImportResult{}, invalid("provider import result")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return ProviderImportResult{}, err
	}
	assignments, err := decodeDiscoveredMailboxesV1(w.Assignments)
	if err != nil {
		return ProviderImportResult{}, err
	}
	v := ProviderImportResult{Assignments: assignments, LogicalMailboxID: logical, ProviderIdentity: w.ProviderIdentity, State: w.State}
	return v, v.validate()
}

func EncodeProviderImportResultV1(v ProviderImportResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	assignments, err := encodeDiscoveredMailboxesV1(v.Assignments)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(providerImportResultKind, providerImportResultWire{Assignments: assignments, Kind: providerImportResultKind, LogicalMailboxID: logical, ProviderIdentity: v.ProviderIdentity, State: v.State})
}

func DecodeProviderRemoveRequestV1(raw []byte) (ProviderRemoveRequest, error) {
	var w providerRemoveRequestWire
	if err := decodeMailModeFamily(raw, providerRemoveRequestKind, &w); err != nil || w.Kind != providerRemoveRequestKind {
		return ProviderRemoveRequest{}, invalid("provider remove request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return ProviderRemoveRequest{}, err
	}
	v := ProviderRemoveRequest{ExpectedProviderIdentity: w.ExpectedProviderIdentity, LogicalMailboxID: logical}
	return v, v.validate()
}

func EncodeProviderRemoveRequestV1(v ProviderRemoveRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(providerRemoveRequestKind, providerRemoveRequestWire{ExpectedProviderIdentity: v.ExpectedProviderIdentity, Kind: providerRemoveRequestKind, LogicalMailboxID: logical})
}

func DecodeProviderRemoveResultV1(raw []byte) (ProviderRemoveResult, error) {
	var w providerRemoveResultWire
	if err := decodeMailModeFamily(raw, providerRemoveResultKind, &w); err != nil || w.Kind != providerRemoveResultKind {
		return ProviderRemoveResult{}, invalid("provider remove result")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return ProviderRemoveResult{}, err
	}
	v := ProviderRemoveResult{LogicalMailboxID: logical, State: w.State}
	return v, v.validate()
}

func EncodeProviderRemoveResultV1(v ProviderRemoveResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(providerRemoveResultKind, providerRemoveResultWire{Kind: providerRemoveResultKind, LogicalMailboxID: logical, State: v.State})
}

func DecodeAccountSnapshotRequestV1(raw []byte) (AccountSnapshotRequest, error) {
	var w accountSnapshotRequestWire
	if err := decodeMailModeFamily(raw, accountSnapshotRequestKind, &w); err != nil || w.Kind != accountSnapshotRequestKind {
		return AccountSnapshotRequest{}, invalid("account snapshot request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return AccountSnapshotRequest{}, err
	}
	v := AccountSnapshotRequest{After: w.After, Limit: w.Limit, LogicalMailboxID: logical}
	return v, v.validate()
}

func EncodeAccountSnapshotRequestV1(v AccountSnapshotRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	return encodeMailModeFamily(accountSnapshotRequestKind, accountSnapshotRequestWire{After: v.After, Kind: accountSnapshotRequestKind, Limit: v.Limit, LogicalMailboxID: logical})
}

func DecodeMirrorCoordinatesRequestV1(raw []byte) (MirrorCoordinatesRequest, error) {
	var w mirrorCoordinatesRequestWire
	if err := decodeMailModeFamily(raw, mirrorCoordinatesRequestKind, &w); err != nil || w.Kind != mirrorCoordinatesRequestKind {
		return MirrorCoordinatesRequest{}, invalid("mirror coordinates request")
	}
	v := MirrorCoordinatesRequest{MessageIDs: w.MessageIDs}
	return v, v.validate()
}

func EncodeMirrorCoordinatesRequestV1(v MirrorCoordinatesRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	return encodeMailModeFamily(mirrorCoordinatesRequestKind, mirrorCoordinatesRequestWire{Kind: mirrorCoordinatesRequestKind, MessageIDs: v.MessageIDs})
}

func DecodeMirrorCoordinatesResultV1(raw []byte) (MirrorCoordinatesResult, error) {
	var w mirrorCoordinatesResultWire
	if err := decodeMailModeFamily(raw, mirrorCoordinatesResultKind, &w); err != nil || w.Kind != mirrorCoordinatesResultKind {
		return MirrorCoordinatesResult{}, invalid("mirror coordinates result")
	}
	v := MirrorCoordinatesResult{Records: make([]MirrorCoordinate, len(w.Records))}
	for index, record := range w.Records {
		memberships := make([]MirrorMembership, len(record.Memberships))
		for position, membership := range record.Memberships {
			logical, err := DecodeLogicalMailboxIDV1(membership.LogicalMailboxID)
			if err != nil {
				return MirrorCoordinatesResult{}, err
			}
			uid, uidOK := decodeUint32DecimalV1(membership.UID)
			uidValidity, validityOK := decodeUint32DecimalV1(membership.UIDValidity)
			if !uidOK || !validityOK {
				return MirrorCoordinatesResult{}, invalid("mirror membership coordinate")
			}
			memberships[position] = MirrorMembership{Flags: membership.Flags, LogicalMailboxID: logical, MailboxPath: membership.MailboxPath, UID: uid, UIDValidity: uidValidity}
		}
		v.Records[index] = MirrorCoordinate{Memberships: memberships, MessageID: record.MessageID, RFCMessageID: record.RFCMessageID}
	}
	return v, v.validate()
}

func EncodeMirrorCoordinatesResultV1(v MirrorCoordinatesResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	w := mirrorCoordinatesResultWire{Kind: mirrorCoordinatesResultKind, Records: make([]mirrorCoordinateWire, len(v.Records))}
	for index, record := range v.Records {
		memberships := make([]mirrorMembershipWire, len(record.Memberships))
		for position, membership := range record.Memberships {
			logical, err := encodeLogicalMailboxIDV1(membership.LogicalMailboxID)
			if err != nil {
				return nil, err
			}
			flags := membership.Flags
			if flags == nil {
				flags = []string{}
			}
			memberships[position] = mirrorMembershipWire{Flags: flags, LogicalMailboxID: logical, MailboxPath: membership.MailboxPath, UID: strconv.FormatUint(uint64(membership.UID), 10), UIDValidity: strconv.FormatUint(uint64(membership.UIDValidity), 10)}
		}
		w.Records[index] = mirrorCoordinateWire{Memberships: memberships, MessageID: record.MessageID, RFCMessageID: record.RFCMessageID}
	}
	return encodeMailModeFamily(mirrorCoordinatesResultKind, w)
}

func DecodeMailDeltaPageV1(raw []byte) (MailDeltaPage, error) {
	var w mailDeltaPageWire
	if err := decodeMailModeFamily(raw, mailDeltaPageKind, &w); err != nil || w.Kind != mailDeltaPageKind {
		return MailDeltaPage{}, invalid("mail delta page")
	}
	changes, err := decodeChangesV1(w.Changes)
	if err != nil {
		return MailDeltaPage{}, err
	}
	v := MailDeltaPage{Changes: changes, NextCursor: w.NextCursor, Revision: w.Revision, WaitingAccounts: make([]identity.LogicalMailboxID, len(w.WaitingAccounts)), TrustHeadChanged: w.TrustHeadChanged}
	for index, value := range w.WaitingAccounts {
		if v.WaitingAccounts[index], err = DecodeLogicalMailboxIDV1(value); err != nil {
			return MailDeltaPage{}, err
		}
	}
	if w.ResetAccounts != nil {
		// Present only when non-empty: an empty list is never written.
		if len(*w.ResetAccounts) == 0 {
			return MailDeltaPage{}, invalid("reset accounts")
		}
		v.ResetAccounts = make([]identity.LogicalMailboxID, len(*w.ResetAccounts))
		for index, value := range *w.ResetAccounts {
			if v.ResetAccounts[index], err = DecodeLogicalMailboxIDV1(value); err != nil {
				return MailDeltaPage{}, err
			}
		}
	}
	return v, v.validate()
}

func EncodeMailDeltaPageV1(v MailDeltaPage) ([]byte, error) {
	if v.Changes == nil {
		v.Changes = []Change{}
	}
	if err := v.validate(); err != nil {
		return nil, err
	}
	changes, err := encodeChangesV1(v.Changes)
	if err != nil {
		return nil, err
	}
	w := mailDeltaPageWire{Changes: changes, Kind: mailDeltaPageKind, NextCursor: v.NextCursor, Revision: v.Revision, TrustHeadChanged: v.TrustHeadChanged, WaitingAccounts: make([]string, len(v.WaitingAccounts))}
	for index, value := range v.WaitingAccounts {
		if w.WaitingAccounts[index], err = encodeLogicalMailboxIDV1(value); err != nil {
			return nil, err
		}
	}
	if len(v.ResetAccounts) > 0 {
		reset := make([]string, len(v.ResetAccounts))
		for index, value := range v.ResetAccounts {
			if reset[index], err = encodeLogicalMailboxIDV1(value); err != nil {
				return nil, err
			}
		}
		w.ResetAccounts = &reset
	}
	return encodeMailModeFamily(mailDeltaPageKind, w)
}

func decodeMailEndpointV1(w mailEndpointWire) (MailEndpoint, error) {
	port, err := strconv.ParseUint(w.Port, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != w.Port {
		return MailEndpoint{}, invalid("mail endpoint port")
	}
	return MailEndpoint{Host: w.Host, Port: uint16(port), Security: w.Security}, nil
}

func encodeMailEndpointV1(v MailEndpoint) mailEndpointWire {
	return mailEndpointWire{Host: v.Host, Port: strconv.FormatUint(uint64(v.Port), 10), Security: v.Security}
}

func decodeUint32DecimalV1(value string) (uint32, bool) {
	parsed, err := strconv.ParseUint(value, 10, 32)
	return uint32(parsed), err == nil && parsed != 0 && strconv.FormatUint(parsed, 10) == value
}

func (v MailAccountsResult) validate() error {
	if len(v.Accounts) > int(MaxPageSize) {
		return invalid("mail accounts")
	}
	logical := make(map[identity.LogicalMailboxID]struct{}, len(v.Accounts))
	identities := make(map[string]struct{}, len(v.Accounts))
	primaries := 0
	for _, account := range v.Accounts {
		if err := account.validate(); err != nil {
			return err
		}
		if _, duplicate := logical[account.LogicalMailboxID]; duplicate {
			return invalid("duplicate mail account logical mailbox")
		}
		if _, duplicate := identities[account.ProviderIdentity]; duplicate {
			return invalid("duplicate mail account identity")
		}
		logical[account.LogicalMailboxID] = struct{}{}
		identities[account.ProviderIdentity] = struct{}{}
		if account.Primary {
			primaries++
		}
	}
	switch v.PrimaryState {
	case MailPrimaryAvailable:
		if primaries != 1 {
			return invalid("an available primary is exactly one listed primary account")
		}
	case MailPrimaryUnavailable:
		if primaries != 0 {
			return invalid("an unavailable primary is not listed")
		}
	case MailPrimaryNone:
		if len(v.Accounts) != 0 {
			return invalid("no primary account means no provider accounts")
		}
	default:
		return invalid("mail accounts primary state")
	}
	// Removed and Unavailable: each sorted by logical mailbox bytes, and no logical mailbox named twice anywhere in
	// the catalog.
	for _, named := range [][]identity.LogicalMailboxID{v.Removed, v.Unavailable} {
		if len(named) > int(MaxPageSize) {
			return invalid("mail accounts")
		}
		for index, value := range named {
			if value == (identity.LogicalMailboxID{}) || index > 0 && bytes.Compare(named[index-1][:], value[:]) >= 0 {
				return invalid("named mail accounts are sorted by logical mailbox")
			}
			if _, duplicate := logical[value]; duplicate {
				return invalid("duplicate mail account logical mailbox")
			}
			logical[value] = struct{}{}
		}
	}
	return nil
}

func (v MailDeltaPage) validate() error {
	if err := (DeltaPage{Changes: v.Changes, NextCursor: v.NextCursor, Revision: v.Revision}).validateChanges(true); err != nil {
		return err
	}
	if len(v.WaitingAccounts) > int(MaxPageSize) {
		return invalid("waiting accounts")
	}
	waiting := make(map[identity.LogicalMailboxID]struct{}, len(v.WaitingAccounts))
	for index, logical := range v.WaitingAccounts {
		if logical == (identity.LogicalMailboxID{}) || index > 0 && bytes.Compare(v.WaitingAccounts[index-1][:], logical[:]) >= 0 {
			return invalid("waiting accounts are not sorted")
		}
		waiting[logical] = struct{}{}
	}
	if len(v.ResetAccounts) > int(MaxPageSize) {
		return invalid("reset accounts")
	}
	reset := make(map[identity.LogicalMailboxID]struct{}, len(v.ResetAccounts))
	for index, logical := range v.ResetAccounts {
		if logical == (identity.LogicalMailboxID{}) || index > 0 && bytes.Compare(v.ResetAccounts[index-1][:], logical[:]) >= 0 {
			return invalid("reset accounts are not sorted")
		}
		if _, isWaiting := waiting[logical]; isWaiting {
			return invalid("a waiting account is not reset")
		}
		reset[logical] = struct{}{}
	}
	for _, change := range v.Changes {
		if _, isWaiting := waiting[change.LogicalMailboxID]; isWaiting {
			return invalid("a waiting account contributes no change")
		}
		if _, isReset := reset[change.LogicalMailboxID]; isReset {
			return invalid("a reset account contributes no change")
		}
	}
	return nil
}

func (v MailAccount) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ProviderIdentity) {
		return invalid("mail account")
	}
	if !slices.Contains(nodesyncv1.MailModeProviderKindValues(), v.ProviderKind) {
		return invalid("mail account provider kind")
	}
	if !slices.Contains(nodesyncv1.MailModeMailAccountStateValues(), string(v.State)) {
		return invalid("mail account state")
	}
	if v.Reason != "" && !v.Reason.validForAccount() {
		return invalid("mail account reason")
	}
	return validateOwnedAssignments(v.Assignments, v.LogicalMailboxID)
}

func (v GoogleTokenImportRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) || !validCredentialText(v.RefreshToken, maxCredentialSecretBytes) {
		return invalid("google token import request")
	}
	return nil
}

func (v GoogleAuthorizeRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) ||
		!validCredentialText(v.AuthorizationCode, maxAuthorizationCodeBytes) || !validPKCECodeVerifier(v.CodeVerifier) || !provider.ValidGoogleLoopbackRedirectURI(v.RedirectURI) {
		return invalid("google authorize request")
	}
	return nil
}

func (v MicrosoftAuthorizeRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) ||
		!validCredentialText(v.AuthorizationCode, maxAuthorizationCodeBytes) || !validPKCECodeVerifier(v.CodeVerifier) || !provider.ValidMicrosoftRedirectURI(v.RedirectURI) {
		return invalid("microsoft authorize request")
	}
	return nil
}

func (v MicrosoftProviderCapabilities) validate() error {
	if v.Authorize != provider.ValidMicrosoftClientID(v.ClientID) || (!v.Authorize && v.ClientID != "") || !slices.Equal(v.Scopes, provider.MicrosoftConsentScopes()) {
		return invalid("microsoft provider capabilities")
	}
	return nil
}

func (v IMAPProviderImportRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) ||
		!validCredentialText(v.Password, maxCredentialSecretBytes) || !validCredentialText(v.Username, maxMailUsernameBytes) ||
		!v.IMAP.valid() || !v.SMTP.valid() || !v.Roles.valid() {
		return invalid("imap provider import request")
	}
	return nil
}

func (v GmailPasswordImportRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) || !validGmailAppPassword(v.Password) || !v.Roles.valid() {
		return invalid("gmail password import request")
	}
	return nil
}

// validGmailAppPassword is a Google app password: exactly 16 lower-case ASCII
// letters, optionally separated by spaces (Google shows four groups of four).
// The schema pattern is the same rule.
func validGmailAppPassword(value string) bool {
	if len(value) > maxGmailAppPasswordBytes {
		return false
	}
	letters := 0
	for index := range len(value) {
		switch character := value[index]; {
		case character == ' ':
		case character >= 'a' && character <= 'z':
			letters++
		default:
			return false
		}
	}
	return letters == 16
}

func (v MailEndpoint) valid() bool {
	return v.Port != 0 && validMailHost(v.Host) && (v.Security == "implicit_tls" || v.Security == "starttls")
}

func (v MailboxRolePaths) valid() bool {
	paths := []string{v.Drafts, v.Inbox, v.Sent, v.Trash}
	if v.Archive != nil {
		paths = append(paths, *v.Archive)
	}
	for index, path := range paths {
		if !validIdentifierBound(path, maxMailboxPathBytes) {
			return false
		}
		for _, earlier := range paths[:index] {
			if earlier == path {
				return false
			}
		}
	}
	return true
}

func (v ProviderImportResult) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ProviderIdentity) {
		return invalid("provider import result")
	}
	if !slices.Contains(nodesyncv1.MailModeProviderImportResultStateValues(), string(v.State)) {
		return invalid("provider import state")
	}
	return validateOwnedAssignments(v.Assignments, v.LogicalMailboxID)
}

func (v ProviderRemoveRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validProviderIdentity(v.ExpectedProviderIdentity) {
		return invalid("provider remove request")
	}
	return nil
}

func (v ProviderRemoveResult) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || (v.State != "removed" && v.State != "absent") {
		return invalid("provider remove result")
	}
	return nil
}

func (v AccountSnapshotRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) {
		return invalid("account snapshot request")
	}
	return SnapshotRequest{After: v.After, Limit: v.Limit}.validate()
}

func (v MirrorCoordinatesRequest) validate() error {
	return validateNonemptySortedIdentifiers(v.MessageIDs)
}

func (v MirrorCoordinatesResult) validate() error {
	if len(v.Records) > int(MaxPageSize) {
		return invalid("mirror coordinate records")
	}
	for index, record := range v.Records {
		if !validIdentifier(record.MessageID) || (record.RFCMessageID != nil && !validMessageReference(*record.RFCMessageID)) || len(record.Memberships) > int(MaxPageSize) {
			return invalid("mirror coordinate record")
		}
		if index > 0 && v.Records[index-1].MessageID >= record.MessageID {
			return invalid("mirror coordinate records are not sorted")
		}
		for position, membership := range record.Memberships {
			if membership.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validIdentifierBound(membership.MailboxPath, maxMailboxPathBytes) || membership.UID == 0 || membership.UIDValidity == 0 {
				return invalid("mirror membership")
			}
			if err := validateSortedFlags(membership.Flags); err != nil {
				return err
			}
			if position > 0 {
				previous := record.Memberships[position-1]
				order := bytes.Compare(previous.LogicalMailboxID[:], membership.LogicalMailboxID[:])
				if order > 0 || order == 0 && previous.MailboxPath >= membership.MailboxPath {
					return invalid("mirror memberships are not sorted")
				}
			}
		}
	}
	return nil
}

func validateOwnedAssignments(values []DiscoveredMailbox, owner identity.LogicalMailboxID) error {
	if len(values) > int(MaxPageSize) {
		return invalid("mail account assignments")
	}
	for _, value := range values {
		if value.LogicalMailboxID != nil && *value.LogicalMailboxID != owner {
			return invalid("assignment belongs to another logical mailbox")
		}
	}
	return validateDiscoveredMailboxes(values)
}

// validProviderIdentity accepts a lower-case ASCII dot-atom addr-spec of at
// most 320 bytes: exactly one @, a nonempty local part and domain.
func validProviderIdentity(value string) bool {
	if len(value) < nodesyncv1.MailModeProviderIdentityMinLength || len(value) > maxProviderIdentityBytes {
		return false
	}
	local, domain, found := strings.Cut(value, "@")
	if !found || local == "" || domain == "" {
		return false
	}
	for index := range len(local) {
		character := local[index]
		if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || strings.IndexByte("!#$%&'*+/=?^_`{|}~.-", character) >= 0) {
			return false
		}
	}
	for index := range len(domain) {
		character := domain[index]
		if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '.' || character == '-') {
			return false
		}
	}
	return true
}

// validCredentialText bounds secret and login text; CR, LF and NUL would let
// a value alter IMAP/SMTP command framing.
func validCredentialText(value string, maximum int) bool {
	return validIdentifierBound(value, maximum) && !strings.ContainsAny(value, "\r\n")
}

// validMailHost accepts a lower-case DNS name or IPv4 address.
func validMailHost(value string) bool {
	if value == "" || len(value) > maxMailHostBytes {
		return false
	}
	for index := range len(value) {
		character := value[index]
		alphanumeric := character >= 'a' && character <= 'z' || character >= '0' && character <= '9'
		if !alphanumeric && (index == 0 || index == len(value)-1 || character != '.' && character != '-') {
			return false
		}
	}
	return true
}
