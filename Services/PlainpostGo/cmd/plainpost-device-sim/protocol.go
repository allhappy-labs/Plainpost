package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// deviceAPI is what the devicesim.v1 ops drive: the library, holding the
// device (and a genesis or join in progress) between requests.
type deviceAPI interface {
	Genesis(ctx context.Context, bootstrap []byte, label string) (devicesim.Membership, error)
	PrepareGenesis(ctx context.Context, bootstrap []byte, label string) ([]byte, error)
	SendGenesis(ctx context.Context, body []byte) (devicesim.Response, error)
	CommitGenesis() (devicesim.Membership, error)
	Request(ctx context.Context, method, path string, body []byte, host string) (devicesim.Response, error)
	ImportIMAP(ctx context.Context, a devicesim.IMAPAccount) (identity.LogicalMailboxID, error)
	ImportGmailAppPassword(ctx context.Context, address, password string) (identity.LogicalMailboxID, error)
	SaveDraft(ctx context.Context, draft devicesim.Draft) (string, error)
	ScheduleJob(ctx context.Context, job devicesim.Job) (string, error)
	Jobs(ctx context.Context, logical identity.LogicalMailboxID, kind string) ([]devicesim.JobState, error)
	FindMessage(ctx context.Context, logical identity.LogicalMailboxID, subject string) (devicesim.MessageLocation, bool, error)
	ProviderSync(ctx context.Context, logical identity.LogicalMailboxID) error
	CreateJoinOffer(ctx context.Context) (devicesim.JoinCode, error)
	SubmitJoin(ctx context.Context, code devicesim.JoinCode, label string, platform string) error
	WaitJoin(ctx context.Context) (devicesim.Membership, error)
	ApproveJoin(ctx context.Context, offerID string) error
	LinkChallenge(ctx context.Context) (json.RawMessage, error)
	InstallLink(ctx context.Context, link json.RawMessage) error
	DeletionOrder(ctx context.Context) (json.RawMessage, error)
	EraseAuthorization(ctx context.Context) (json.RawMessage, error)
	Membership() (devicesim.Membership, error)
}

// request is one devicesim.v1 stdin line.
type request struct {
	ID   json.RawMessage `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

// answer is one stdout line; its members are in key order.
type answer struct {
	Error  *answerError    `json:"error,omitempty"`
	ID     json.RawMessage `json:"id"`
	OK     bool            `json:"ok"`
	Result any             `json:"result,omitempty"`
}

type answerError struct {
	Message string `json:"message"`
	Status  int    `json:"status,omitempty"`
	Body    string `json:"body,omitempty"`
}

// opTimeout bounds one op (an import or a join waits inside it).
const opTimeout = 10 * time.Minute

// serve answers each stdin line in order, one at a time.
func serve(ctx context.Context, in io.Reader, out io.Writer, api deviceAPI) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	encoder := json.NewEncoder(out)
	// Bodies pass through verbatim (a genesis body is sent back byte for
	// byte), so nothing is HTML-escaped.
	encoder.SetEscapeHTML(false)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req request
		var reply answer
		if err := json.Unmarshal(line, &req); err != nil {
			reply = answer{ID: json.RawMessage("null"), Error: &answerError{Message: "malformed request: " + err.Error()}}
		} else {
			if len(req.ID) == 0 {
				req.ID = json.RawMessage("null")
			}
			opCtx, cancel := context.WithTimeout(ctx, opTimeout)
			result, err := dispatch(opCtx, api, req.Op, req.Args)
			cancel()
			reply = answer{ID: req.ID}
			if err != nil {
				reply.Error = errorAnswer(err)
			} else {
				reply.OK, reply.Result = true, result
			}
		}
		if err := encoder.Encode(reply); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func errorAnswer(err error) *answerError {
	reply := &answerError{Message: err.Error()}
	var problem *devicesim.ProblemError
	if errors.As(err, &problem) {
		reply.Status, reply.Body = problem.Response.Status, string(problem.Response.Body)
	}
	return reply
}

// body is an HTTP body on the wire: a JSON body as itself, any other as a
// base64url string.
func body(raw []byte) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if json.Valid(raw) {
		return json.RawMessage(raw)
	}
	encoded, _ := json.Marshal(base64.RawURLEncoding.EncodeToString(raw))
	return encoded
}

// bodyBytes is the inverse of body: a string is base64url, any other JSON
// value is the body itself; absent is no body.
func bodyBytes(value json.RawMessage) ([]byte, error) {
	if len(value) == 0 || string(value) == "null" {
		return nil, nil
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		return base64.RawURLEncoding.DecodeString(text)
	}
	return []byte(value), nil
}

type membershipWire struct {
	AccountID string `json:"accountID"`
	DeviceID  string `json:"deviceID"`
	NodeID    string `json:"nodeID"`
	Origin    string `json:"origin"`
	Platform  string `json:"platform"`
}

func membership(value devicesim.Membership) membershipWire {
	return membershipWire{AccountID: value.AccountID.String(), DeviceID: value.DeviceID.String(), NodeID: value.NodeID.String(), Origin: value.Origin, Platform: string(value.Platform)}
}

type endpointWire struct {
	Host     string `json:"host"`
	Port     uint16 `json:"port"`
	Security string `json:"security"`
}

type rolesWire struct {
	Inbox   string `json:"inbox"`
	Sent    string `json:"sent"`
	Drafts  string `json:"drafts"`
	Trash   string `json:"trash"`
	Archive string `json:"archive,omitempty"`
}

type responseWire struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type empty struct{}

func logicalText(id identity.LogicalMailboxID) string { return identity.EncodeLogicalMailboxID(id) }

// decodeArgs strictly decodes an op's args into target.
func decodeArgs(raw json.RawMessage, target any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("invalid args: %w", err)
	}
	return nil
}

func parseLogical(value string) (identity.LogicalMailboxID, error) {
	id, err := identity.ParseLogicalMailboxID(value)
	if err != nil {
		return identity.LogicalMailboxID{}, fmt.Errorf("invalid logicalMailboxID %q", value)
	}
	return id, nil
}

func dispatch(ctx context.Context, api deviceAPI, op string, raw json.RawMessage) (any, error) {
	switch op {
	case "genesis", "genesis-prepare":
		var args struct {
			Bootstrap json.RawMessage `json:"bootstrap"`
			Label     string          `json:"label"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		bootstrap, err := bodyBytes(args.Bootstrap)
		if err != nil || len(bootstrap) == 0 {
			return nil, errors.New("invalid bootstrap")
		}
		if op == "genesis" {
			value, err := api.Genesis(ctx, bootstrap, args.Label)
			if err != nil {
				return nil, err
			}
			return membership(value), nil
		}
		prepared, err := api.PrepareGenesis(ctx, bootstrap, args.Label)
		if err != nil {
			return nil, err
		}
		return struct {
			Body json.RawMessage `json:"body"`
		}{json.RawMessage(prepared)}, nil
	case "genesis-send":
		var args struct {
			Body json.RawMessage `json:"body"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		var compact bytes.Buffer
		if len(args.Body) == 0 || json.Compact(&compact, args.Body) != nil {
			return nil, errors.New("invalid body")
		}
		response, err := api.SendGenesis(ctx, compact.Bytes())
		if err != nil {
			return nil, err
		}
		return responseWire{Status: response.Status, Body: body(response.Body)}, nil
	case "genesis-commit":
		value, err := api.CommitGenesis()
		if err != nil {
			return nil, err
		}
		return membership(value), nil
	case "request":
		var args struct {
			Method string          `json:"method"`
			Path   string          `json:"path"`
			Body   json.RawMessage `json:"body"`
			Host   string          `json:"host"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		payload, err := bodyBytes(args.Body)
		if err != nil {
			return nil, errors.New("invalid body")
		}
		response, err := api.Request(ctx, args.Method, args.Path, payload, args.Host)
		if err != nil {
			return nil, err
		}
		return responseWire{Status: response.Status, Body: body(response.Body)}, nil
	case "import-imap":
		var args struct {
			IMAP     endpointWire `json:"imap"`
			SMTP     endpointWire `json:"smtp"`
			User     string       `json:"user"`
			Password string       `json:"password"`
			Address  string       `json:"address"`
			Roles    *rolesWire   `json:"roles"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		account := devicesim.IMAPAccount{
			IMAP: devicesim.Endpoint(args.IMAP), SMTP: devicesim.Endpoint(args.SMTP),
			User: args.User, Password: args.Password, Address: args.Address,
		}
		if args.Roles != nil {
			account.Roles = devicesim.MailboxRoles{Inbox: args.Roles.Inbox, Sent: args.Roles.Sent, Drafts: args.Roles.Drafts, Trash: args.Roles.Trash, Archive: args.Roles.Archive}
		}
		logical, err := api.ImportIMAP(ctx, account)
		if err != nil {
			return nil, err
		}
		return logicalResult(logical), nil
	case "import-gmail-app-password":
		var args struct {
			Address  string `json:"address"`
			Password string `json:"password"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := api.ImportGmailAppPassword(ctx, args.Address, args.Password)
		if err != nil {
			return nil, err
		}
		return logicalResult(logical), nil
	case "save-draft":
		var args struct {
			Logical string   `json:"logicalMailboxID"`
			DraftID string   `json:"draftID"`
			From    string   `json:"from"`
			To      []string `json:"to"`
			Subject string   `json:"subject"`
			Body    string   `json:"body"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := parseLogical(args.Logical)
		if err != nil {
			return nil, err
		}
		revision, err := api.SaveDraft(ctx, devicesim.Draft{Logical: logical, ID: args.DraftID, From: args.From, To: args.To, Subject: args.Subject, Body: args.Body})
		if err != nil {
			return nil, err
		}
		return struct {
			Revision string `json:"revision"`
		}{revision}, nil
	case "schedule-job":
		var args struct {
			Logical string          `json:"logicalMailboxID"`
			JobID   string          `json:"jobID"`
			JobKind string          `json:"jobKind"`
			DueAt   time.Time       `json:"dueAt"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := parseLogical(args.Logical)
		if err != nil {
			return nil, err
		}
		state, err := api.ScheduleJob(ctx, devicesim.Job{Logical: logical, ID: args.JobID, Kind: args.JobKind, DueAt: args.DueAt, Payload: args.Payload})
		if err != nil {
			return nil, err
		}
		return struct {
			State string `json:"state"`
		}{state}, nil
	case "jobs":
		var args struct {
			Logical string `json:"logicalMailboxID"`
			JobKind string `json:"jobKind"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := parseLogical(args.Logical)
		if err != nil {
			return nil, err
		}
		jobs, err := api.Jobs(ctx, logical, args.JobKind)
		if err != nil {
			return nil, err
		}
		type jobWire struct {
			ID            string    `json:"id"`
			Kind          string    `json:"kind"`
			State         string    `json:"state"`
			DueAt         time.Time `json:"dueAt"`
			LateBySeconds *int64    `json:"lateBySeconds"`
		}
		wire := make([]jobWire, 0, len(jobs))
		for _, job := range jobs {
			wire = append(wire, jobWire{ID: job.ID, Kind: job.Kind, State: job.State, DueAt: job.DueAt.UTC(), LateBySeconds: job.LateBySeconds})
		}
		return struct {
			Jobs []jobWire `json:"jobs"`
		}{wire}, nil
	case "find-message":
		var args struct {
			Logical string `json:"logicalMailboxID"`
			Subject string `json:"subject"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := parseLogical(args.Logical)
		if err != nil {
			return nil, err
		}
		location, found, err := api.FindMessage(ctx, logical, args.Subject)
		if err != nil {
			return nil, err
		}
		paths := location.MailboxPaths
		if paths == nil {
			paths = []string{}
		}
		return struct {
			Found        bool     `json:"found"`
			MessageID    string   `json:"messageID"`
			MailboxPaths []string `json:"mailboxPaths"`
		}{found, location.MessageID, paths}, nil
	case "provider-sync":
		var args struct {
			Logical string `json:"logicalMailboxID"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		logical, err := parseLogical(args.Logical)
		if err != nil {
			return nil, err
		}
		return empty{}, api.ProviderSync(ctx, logical)
	case "join-offer":
		code, err := api.CreateJoinOffer(ctx)
		if err != nil {
			return nil, err
		}
		return struct {
			Code devicesim.JoinCode `json:"code"`
		}{code}, nil
	case "join-submit":
		var args struct {
			Code     devicesim.JoinCode `json:"code"`
			Label    string             `json:"label"`
			Platform string             `json:"platform"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		return empty{}, api.SubmitJoin(ctx, args.Code, args.Label, args.Platform)
	case "join-wait":
		value, err := api.WaitJoin(ctx)
		if err != nil {
			return nil, err
		}
		return membership(value), nil
	case "join-approve":
		var args struct {
			OfferID string `json:"offerID"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		return empty{}, api.ApproveJoin(ctx, args.OfferID)
	case "link-challenge":
		challenge, err := api.LinkChallenge(ctx)
		if err != nil {
			return nil, err
		}
		return struct {
			Challenge json.RawMessage `json:"challenge"`
		}{challenge}, nil
	case "link-install":
		var args struct {
			Link json.RawMessage `json:"link"`
		}
		if err := decodeArgs(raw, &args); err != nil {
			return nil, err
		}
		return empty{}, api.InstallLink(ctx, args.Link)
	case "deletion-order":
		order, err := api.DeletionOrder(ctx)
		if err != nil {
			return nil, err
		}
		return struct {
			Order json.RawMessage `json:"order"`
		}{order}, nil
	case "erase-authorization":
		authorization, err := api.EraseAuthorization(ctx)
		if err != nil {
			return nil, err
		}
		return struct {
			Authorization json.RawMessage `json:"authorization"`
		}{authorization}, nil
	case "membership":
		value, err := api.Membership()
		if err != nil {
			return nil, err
		}
		return membership(value), nil
	default:
		return nil, fmt.Errorf("unknown op %q", op)
	}
}

func logicalResult(id identity.LogicalMailboxID) any {
	return struct {
		LogicalMailboxID string `json:"logicalMailboxID"`
	}{logicalText(id)}
}
