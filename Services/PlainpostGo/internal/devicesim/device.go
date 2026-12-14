// Package devicesim is a scripted Plainpost device: it holds an account
// membership in a state directory and talks to a Node's client API the way
// the apps do (signed requests, signed operations, genesis, joins, the
// Central link and the erase authorization). End-to-end suites and the Node
// canary drive a Node through it.
//
// A state directory has a single writer: one process with one Device (or
// one PreparedGenesis or PendingJoin) at a time. The request sequence lives
// in device.json and is not locked across processes or handles; two writers
// would reuse sequences, which the Node refuses.
package devicesim

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// Config is where a device keeps its state and how it reaches its Node.
type Config struct {
	StateDir string           // must exist with mode 0700; holds device.json (0600)
	Dial     string           // optional host:port; every request goes there with Host = the origin's host
	RootCAs  *x509.CertPool   // nil: system roots
	Clock    func() time.Time // nil: time.Now
	// AllowOperatorAdmission: a genesis lets the Node's setup tool add devices.
	AllowOperatorAdmission bool
	// CentralManifest is Central's key manifest response
	// (central.bootstrap-key-manifest-response.v1), the file a Node mounts
	// (PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE). InstallLink checks its
	// root signature with CentralRootKeyID and CentralRootPublicKey (the
	// Node's PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID and the 65-byte key in
	// …_OFFLINE_ROOT_PUBLIC_KEY_FILE), as the Node does, and finds Central's
	// link key in it. Only InstallLink needs these.
	CentralManifest      []byte
	CentralRootKeyID     string
	CentralRootPublicKey []byte
	// LazyState writes device.json after each request without fsync: a load
	// generator with thousands of devices keeps its disk out of the
	// measurement. A crash may then lose the last sequences: the Node
	// refuses the next ones and names its last (FastForward).
	LazyState bool
}

// ErrNoMembership is Open on a state directory without a device.
var ErrNoMembership = errors.New("devicesim: no membership in the state directory")

var errLooseStateDirectory = errors.New("devicesim: state directory must be mode 0700")

// Response is one answer from the Node.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// ProblemError is an answer that is not the 2xx a step requires.
type ProblemError struct{ Response Response }

func (e *ProblemError) Error() string {
	body := e.Response.Body
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Sprintf("%d %s", e.Response.Status, body)
}

// problem wraps a non-2xx answer.
func problem(response Response) error { return &ProblemError{Response: response} }

// Membership is who the device is in which account, at which Node.
type Membership struct {
	AccountID identity.AccountID
	DeviceID  identity.DeviceID
	NodeID    identity.DeviceID
	Origin    string
	Platform  string
	// PersonID and Role are the device's trust record's person and role.
	PersonID account.PersonID
	Role     string
}

// Device is one member device of an account with its state directory.
type Device struct {
	config Config
	client *http.Client
	keys   deviceKeys

	mu    sync.Mutex
	state deviceState
	// ephemeral: a joining device's probe before its membership is
	// persisted; its state is never written.
	ephemeral bool
}

// deviceKeys are the device's private keys, parsed from its state.
type deviceKeys struct {
	signing   *ecdsa.PrivateKey
	agreement *ecdsa.PrivateKey
}

// The platforms the simulator speaks as.
const (
	PlatformMacOS = "macos"
	PlatformIOS   = "ios"
)

const (
	stateFileName = "device.json"
	stateKind     = "devicesim.device.v2"
)

// deviceState is device.json.
type deviceState struct {
	Kind                 string                `json:"kind"`
	AccountID            string                `json:"accountID"`
	DeviceID             string                `json:"deviceID"`
	NodeID               string                `json:"nodeID"`
	Origin               string                `json:"origin"`
	Platform             string                `json:"platform"`
	PersonID             string                `json:"personID"`
	Role                 string                `json:"role"`
	TrustEpoch           uint64                `json:"trustEpoch"`
	SigningScalar        string                `json:"signingScalar"`
	AgreementScalar      string                `json:"agreementScalar"`
	NodeSigningPublicKey string                `json:"nodeSigningPublicKey"`
	Sequence             uint64                `json:"sequence"`
	CentralOrigin        string                `json:"centralOrigin,omitempty"`
	Offers               map[string]offerState `json:"offers,omitempty"`
}

// offerState is a join offer the device registered and may approve.
type offerState struct {
	Offer  json.RawMessage `json:"offer"`
	MACKey string          `json:"macKey"`
}

var b64 = base64.RawURLEncoding

// checkStateDirectory requires an existing directory of mode 0700.
func checkStateDirectory(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("devicesim: state directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errLooseStateDirectory
	}
	return nil
}

// Open loads the device in config.StateDir.
func Open(config Config) (*Device, error) {
	if err := checkStateDirectory(config.StateDir); err != nil {
		return nil, err
	}
	path := filepath.Join(config.StateDir, stateFileName)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoMembership
	}
	if err != nil {
		return nil, fmt.Errorf("devicesim: state file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("devicesim: device.json must be mode 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("devicesim: state file: %w", err)
	}
	var state deviceState
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil || state.Kind != stateKind {
		return nil, errors.New("devicesim: device.json is not a device state")
	}
	return newDevice(config, state)
}

// newDevice checks state and builds its device.
func newDevice(config Config, state deviceState) (*Device, error) {
	if _, err := state.membership(); err != nil {
		return nil, err
	}
	signing, err := parseScalar(state.SigningScalar)
	if err != nil {
		return nil, err
	}
	agreement, err := parseScalar(state.AgreementScalar)
	if err != nil {
		return nil, err
	}
	if state.TrustEpoch == 0 {
		return nil, errors.New("devicesim: device state has no trust epoch")
	}
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), mustDecode(state.NodeSigningPublicKey)); err != nil {
		return nil, errors.New("devicesim: device state has no Node signing key")
	}
	return &Device{config: config, client: httpClient(config), keys: deviceKeys{signing: signing, agreement: agreement}, state: state}, nil
}

func mustDecode(value string) []byte {
	raw, _ := b64.DecodeString(value)
	return raw
}

func parseScalar(value string) (*ecdsa.PrivateKey, error) {
	raw, err := b64.DecodeString(value)
	if err != nil {
		return nil, errors.New("devicesim: device state key is invalid")
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, errors.New("devicesim: device state key is invalid")
	}
	return key, nil
}

func (state deviceState) membership() (Membership, error) {
	accountID, accountErr := identity.ParseAccountID(state.AccountID)
	deviceID, deviceErr := identity.ParseDeviceID(state.DeviceID)
	nodeID, nodeErr := identity.ParseDeviceID(state.NodeID)
	if accountErr != nil || deviceErr != nil || nodeErr != nil {
		return Membership{}, errors.New("devicesim: device state membership is invalid")
	}
	// A joining device's probe has no person or role until it reads them from
	// the chain; a persisted device has both.
	var personID identity.DeviceID
	if state.PersonID != "" || state.Role != "" {
		parsed, err := identity.ParseDeviceID(state.PersonID)
		if err != nil || parsed.IsZero() || (state.Role != account.RoleAdmin && state.Role != account.RoleMember) {
			return Membership{}, errors.New("devicesim: device state membership is invalid")
		}
		personID = parsed
	}
	if _, err := originAudience(state.Origin); err != nil {
		return Membership{}, err
	}
	return Membership{AccountID: accountID, DeviceID: deviceID, NodeID: nodeID, Origin: state.Origin, Platform: state.Platform, PersonID: account.PersonID(personID), Role: state.Role}, nil
}

// createState writes the first device.json; it refuses a directory that
// already holds one.
func createState(config Config, state deviceState) (*Device, error) {
	if err := checkStateDirectory(config.StateDir); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(config.StateDir, stateFileName)); err == nil {
		return nil, errors.New("devicesim: the state directory already holds a device")
	}
	state.Kind = stateKind
	if state.PersonID == "" || state.Role == "" {
		return nil, errors.New("devicesim: a device is stored only with its person and role")
	}
	device, err := newDevice(config, state)
	if err != nil {
		return nil, err
	}
	if err := writeState(config.StateDir, state, true); err != nil {
		return nil, err
	}
	return device, nil
}

// writeState replaces device.json (temp file, fsync unless !durable,
// rename; 0600).
func writeState(dir string, state deviceState, durable bool) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".device-*.json")
	if err != nil {
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	name := file.Name()
	defer os.Remove(name)
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	if _, err := file.Write(append(raw, '\n')); err != nil {
		file.Close()
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	if err := syncFile(file, durable); err != nil {
		file.Close()
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	if err := os.Rename(name, filepath.Join(dir, stateFileName)); err != nil {
		return fmt.Errorf("devicesim: write state: %w", err)
	}
	return nil
}

// saveLocked persists d.state; d.mu is held.
func (d *Device) saveLocked() error {
	if d.ephemeral {
		return nil
	}
	return writeState(d.config.StateDir, d.state, !d.config.LazyState)
}

func syncFile(file *os.File, durable bool) error {
	if !durable {
		return nil
	}
	return file.Sync()
}

// Membership is the device's membership.
func (d *Device) Membership() Membership {
	d.mu.Lock()
	defer d.mu.Unlock()
	membership, _ := d.state.membership()
	return membership
}

func (d *Device) now() time.Time { return clock(d.config)() }

func clock(config Config) func() time.Time {
	if config.Clock != nil {
		return config.Clock
	}
	return time.Now
}

// httpClient sends to Dial when set, verifying the origin's name against
// RootCAs.
func httpClient(config Config) *http.Client {
	transport := &http.Transport{
		TLSClientConfig:     &tls.Config{RootCAs: config.RootCAs, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 15 * time.Second,
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	if config.Dial != "" {
		target := config.Dial
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, target)
		}
	} else {
		transport.DialContext = dialer.DialContext
	}
	return &http.Client{Transport: transport, Timeout: 2 * time.Minute}
}

// originAudience is a canonical https origin's signed-request audience
// (host:port) and the Host header the apps send (the port omitted when 443).
func originAudience(origin string) (string, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.Port() == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("devicesim: origin %q is not a canonical https origin", origin)
	}
	return parsed.Host, nil
}

func originHost(origin string) (string, error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	if parsed.Port() == "443" {
		return parsed.Hostname(), nil
	}
	return parsed.Host, nil
}

// simulatedClient is the Plainpost-Client value of a simulated device.
var simulatedClient, _ = handshake.Client{Platform: "linux", Version: "devicesim", Level: handshake.Level}.ClientValue()

// send is one HTTP request to host (a Host header value) over client.
func send(ctx context.Context, client *http.Client, host, method, path string, body []byte, header http.Header) (Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, "https://"+host+path, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	if body == nil {
		request.Body, request.ContentLength = http.NoBody, 0
	} else {
		request.Header.Set("Content-Type", "application/json")
	}
	// The version handshake: a simulated device speaks this code's level and understands a recorded mutation.
	request.Header.Set(handshake.ClientHeader, simulatedClient)
	request.Header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
	for name, values := range header {
		request.Header[name] = values
	}
	request.Host = host
	response, err := client.Do(request)
	if err != nil {
		return Response{}, fmt.Errorf("devicesim: %s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return Response{}, fmt.Errorf("devicesim: %s %s: %w", method, path, err)
	}
	return Response{Status: response.StatusCode, Header: response.Header, Body: raw}, nil
}

// Do signs and sends one request to the device's origin. Every status is
// an answer; only a transport failure is an error.
func (d *Device) Do(ctx context.Context, method, path string, body []byte) (Response, error) {
	host, err := originHost(d.state.Origin)
	if err != nil {
		return Response{}, err
	}
	return d.DoAtHost(ctx, host, method, path, body)
}

// DoWithHeader is Do with extra unsigned request headers (such as the
// answers an app understands on POST /v1/mutations).
func (d *Device) DoWithHeader(ctx context.Context, method, path string, body []byte, header http.Header) (Response, error) {
	host, err := originHost(d.state.Origin)
	if err != nil {
		return Response{}, err
	}
	return d.doAt(ctx, host, method, path, body, header)
}

// DoAtHost is Do signed for the device's own audience and sent with
// another Host.
func (d *Device) DoAtHost(ctx context.Context, host, method, path string, body []byte) (Response, error) {
	return d.doAt(ctx, host, method, path, body, nil)
}

func (d *Device) doAt(ctx context.Context, host, method, path string, body []byte, extra http.Header) (Response, error) {
	d.mu.Lock()
	// The sequence is consumed when the Node admits the request: the lock
	// is held until the answer so no later sequence overtakes it.
	defer d.mu.Unlock()
	membership, err := d.state.membership()
	if err != nil {
		return Response{}, err
	}
	audience, err := originAudience(d.state.Origin)
	if err != nil {
		return Response{}, err
	}
	epoch, err := identity.NewTrustEpoch(d.state.TrustEpoch)
	if err != nil {
		return Response{}, err
	}
	d.state.Sequence++
	// Written before the request leaves, so a restarted device never reuses
	// a sequence.
	if err := d.saveLocked(); err != nil {
		d.state.Sequence--
		return Response{}, err
	}
	signed := nodesession.SignedRequestV1{AccountID: membership.AccountID, ClientID: membership.DeviceID, NodeID: membership.NodeID, TrustEpoch: epoch, Audience: audience, Sequence: d.state.Sequence, Method: method, Path: path, BodySHA256: sha256.Sum256(body), IssuedAt: d.now().UTC().Truncate(time.Second)}
	signature, err := lowSSignature(d.keys.signing, nodesession.RequestTranscript(signed))
	if err != nil {
		return Response{}, err
	}
	signed.Signature = signature
	header, err := sessionauth.EncodeSignedRequestHeader(signed)
	if err != nil {
		return Response{}, fmt.Errorf("devicesim: sign request: %w", err)
	}
	headers := http.Header{sessionauth.SignedRequestHeader: {header}}
	for name, values := range extra {
		headers[http.CanonicalHeaderKey(name)] = values
	}
	return send(ctx, d.client, host, method, path, body, headers)
}

// FastForward moves the device's request sequence past last, the sequence
// a Node named on a refusal (sessionauth.LastSequenceHeader); it never
// moves it back.
func (d *Device) FastForward(last uint64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if last <= d.state.Sequence {
		return nil
	}
	previous := d.state.Sequence
	d.state.Sequence = last
	if err := d.saveLocked(); err != nil {
		d.state.Sequence = previous
		return err
	}
	return nil
}

// expect is Do requiring status.
func (d *Device) expect(ctx context.Context, status int, method, path string, body []byte) (Response, error) {
	response, err := d.Do(ctx, method, path, body)
	if err != nil {
		return Response{}, err
	}
	if response.Status != status {
		return Response{}, problem(response)
	}
	return response, nil
}

// lowSSignature is a raw low-S P-256 signature over transcript's SHA-256,
// as the apps sign.
func lowSSignature(key *ecdsa.PrivateKey, transcript []byte) ([]byte, error) {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	n := elliptic.P256().Params().N
	if half := new(big.Int).Rsh(n, 1); s.Cmp(half) > 0 {
		s.Sub(n, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

// verifyLowS checks a raw low-S P-256 signature over transcript's SHA-256.
func verifyLowS(public, transcript, signature []byte) bool {
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), public)
	if err != nil || len(signature) != 64 {
		return false
	}
	r, s := new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])
	if s.Cmp(new(big.Int).Rsh(elliptic.P256().Params().N, 1)) > 0 {
		return false
	}
	digest := sha256.Sum256(transcript)
	return ecdsa.Verify(key, digest[:], r, s)
}

// newKey is a fresh P-256 key.
func newKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

func scalarOf(key *ecdsa.PrivateKey) [32]byte {
	raw, _ := key.Bytes()
	return [32]byte(raw)
}

func scalarSlice(key *ecdsa.PrivateKey) []byte {
	scalar := scalarOf(key)
	return scalar[:]
}

func publicOf(key *ecdsa.PrivateKey) []byte {
	raw, _ := key.PublicKey.Bytes()
	return raw
}
