package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// The startup doctor runs once at boot, in the background, and only warns:
// it never blocks or fails startup. Its report is logged (one summary line,
// one Warn per problem) and shown in the admin /readyz detail. Details are
// closed words and numbers; they never carry a host name or address.
const (
	doctorOK      = "ok"
	doctorWarning = "warning"
	doctorSkipped = "skipped"

	doctorPublicHost          = "imap.gmail.com"
	doctorCheckTimeout        = 5 * time.Second
	doctorCertificateWarning  = 14 * 24 * time.Hour
	doctorClockSkewWarning    = 2 * time.Minute
	doctorFreeSpaceWarning    = 1 << 30
	doctorCentralDefaultPort  = "443"
	doctorCentralResponseBody = 4096
)

type doctorResult struct{ status, detail string }

type startupDoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type startupDoctorReport struct {
	CompletedAt string               `json:"completed_at"`
	Warnings    int                  `json:"warnings"`
	Checks      []startupDoctorCheck `json:"checks"`
}

// startupDoctor holds the checked configuration and the network, clock and
// filesystem functions, which tests replace.
type startupDoctor struct {
	CentralURL                    string
	DataDir                       string
	AttachmentRoot                string
	GmailOAuthClientID            string
	GmailOAuthClientSecretFile    string
	CalendarOAuthClientID         string
	CalendarOAuthClientSecretFile string
	Timeout                       time.Duration

	Now        func() time.Time
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// CentralCertificate returns Central's leaf certificate and, separately,
	// the error verifying it, so an expired or untrusted certificate is still
	// reported with its expiry.
	CentralCertificate func(ctx context.Context, address, serverName string) (*x509.Certificate, error, error)
	CentralDate        func(ctx context.Context, rawURL string) (time.Time, error)
	FreeBytes          func(path string) (uint64, error)
}

func newStartupDoctor(cfg config.Config) startupDoctor {
	attachmentRoot := ""
	if cfg.AttachmentStorage == "filesystem" {
		attachmentRoot = cfg.AttachmentDirectory
	}
	return startupDoctor{
		CentralURL: cfg.CentralAPIURL, DataDir: cfg.DataDir, AttachmentRoot: attachmentRoot,
		GmailOAuthClientID: cfg.GoogleOAuthClientID, GmailOAuthClientSecretFile: cfg.GoogleOAuthClientSecretFile,
		CalendarOAuthClientID: cfg.GoogleCalendarOAuthClientID, CalendarOAuthClientSecretFile: cfg.GoogleCalendarOAuthClientSecretFile,
		Timeout: doctorCheckTimeout, Now: time.Now,
		LookupHost: net.DefaultResolver.LookupHost, CentralCertificate: dialCentralCertificate,
		CentralDate: fetchCentralDate, FreeBytes: filesystemFreeBytes,
	}
}

// runStartupDoctor runs the doctor and publishes its report to status.
func runStartupDoctor(ctx context.Context, cfg config.Config, status *nodeStartupStatus) {
	report := newStartupDoctor(cfg).Run(ctx)
	status.observeDoctor(report)
}

// Run performs every check, each bounded by its own timeout, and logs.
func (doctor startupDoctor) Run(ctx context.Context) startupDoctorReport {
	if doctor.Now == nil {
		doctor.Now = time.Now
	}
	if doctor.Timeout <= 0 {
		doctor.Timeout = doctorCheckTimeout
	}
	var checks []startupDoctorCheck
	add := func(name string, result doctorResult) {
		checks = append(checks, startupDoctorCheck{Name: name, Status: result.status, Detail: result.detail})
	}
	centralHost, centralPort := "", ""
	if parsed, err := url.Parse(doctor.CentralURL); err == nil && parsed.Hostname() != "" {
		centralHost, centralPort = parsed.Hostname(), parsed.Port()
		if centralPort == "" {
			centralPort = doctorCentralDefaultPort
		}
	}

	if centralHost == "" {
		add("dns_central", doctorResult{doctorSkipped, "central_not_configured"})
	} else {
		add("dns_central", doctor.resolve(ctx, centralHost))
	}
	add("dns_public", doctor.resolve(ctx, doctorPublicHost))
	if centralHost == "" {
		add("central_tls", doctorResult{doctorSkipped, "central_not_configured"})
		add("clock_skew", doctorResult{doctorSkipped, "central_not_configured"})
	} else {
		add("central_tls", doctor.centralTLS(ctx, net.JoinHostPort(centralHost, centralPort), centralHost))
		add("clock_skew", doctor.clockSkew(ctx))
	}
	add("disk_data_dir", doctor.freeSpace(doctor.DataDir))
	add("disk_attachment_root", doctor.freeSpace(doctor.AttachmentRoot))
	add("attachment_root", doctor.attachmentRoot())
	add("gmail_oauth", doctor.oauthClient(doctor.GmailOAuthClientID, doctor.GmailOAuthClientSecretFile, false))
	add("google_calendar_oauth", doctor.oauthClient(doctor.CalendarOAuthClientID, doctor.CalendarOAuthClientSecretFile, true))

	report := startupDoctorReport{CompletedAt: doctor.Now().UTC().Format(time.RFC3339), Checks: checks}
	for _, check := range checks {
		if check.Status == doctorWarning {
			report.Warnings++
			slog.Warn("startup doctor warning", "check", check.Name, "detail", check.Detail)
		}
	}
	slog.Info("startup doctor finished", "warnings", report.Warnings, "checks", len(checks))
	return report
}

func (doctor startupDoctor) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, doctor.Timeout)
}

func (doctor startupDoctor) resolve(ctx context.Context, host string) doctorResult {
	if doctor.LookupHost == nil {
		return doctorResult{doctorSkipped, "unavailable"}
	}
	ctx, cancel := doctor.bounded(ctx)
	defer cancel()
	addresses, err := doctor.LookupHost(ctx, host)
	if err != nil || len(addresses) == 0 {
		return doctorResult{doctorWarning, "resolve_failed"}
	}
	return doctorResult{doctorOK, ""}
}

func (doctor startupDoctor) centralTLS(ctx context.Context, address, serverName string) doctorResult {
	if doctor.CentralCertificate == nil {
		return doctorResult{doctorSkipped, "unavailable"}
	}
	ctx, cancel := doctor.bounded(ctx)
	defer cancel()
	leaf, verifyErr, err := doctor.CentralCertificate(ctx, address, serverName)
	if err != nil || leaf == nil {
		return doctorResult{doctorWarning, "connect_failed class=" + classifyStartupError(err)}
	}
	remaining := leaf.NotAfter.Sub(doctor.Now())
	detail := "not_after=" + leaf.NotAfter.UTC().Format(time.RFC3339)
	status := doctorOK
	switch {
	case remaining <= 0:
		status, detail = doctorWarning, "expired "+detail
	case remaining < doctorCertificateWarning:
		status, detail = doctorWarning, fmt.Sprintf("expires_in_days=%d %s", int(remaining/(24*time.Hour)), detail)
	}
	if verifyErr != nil {
		status = doctorWarning
		detail = "verification_failed reason=" + certificateFailureReason(verifyErr) + " " + detail
	}
	return doctorResult{status, detail}
}

func certificateFailureReason(err error) string {
	var invalid x509.CertificateInvalidError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	switch {
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "expired"
	case errors.As(err, &invalid):
		return "invalid"
	case errors.As(err, &unknown):
		return "unknown_authority"
	case errors.As(err, &hostname):
		return "hostname_mismatch"
	default:
		return "other"
	}
}

func (doctor startupDoctor) clockSkew(ctx context.Context) doctorResult {
	if doctor.CentralDate == nil {
		return doctorResult{doctorSkipped, "unavailable"}
	}
	ctx, cancel := doctor.bounded(ctx)
	defer cancel()
	started := doctor.Now()
	remote, err := doctor.CentralDate(ctx, doctor.CentralURL)
	if err != nil || remote.IsZero() {
		return doctorResult{doctorWarning, "central_date_unavailable"}
	}
	finished := doctor.Now()
	// The Date header was written somewhere within the round trip.
	local := started.Add(finished.Sub(started) / 2)
	skew := local.Sub(remote)
	if skew < 0 {
		skew = -skew
	}
	detail := fmt.Sprintf("skew_seconds=%d", int(skew.Round(time.Second)/time.Second))
	if skew > doctorClockSkewWarning {
		return doctorResult{doctorWarning, detail}
	}
	return doctorResult{doctorOK, detail}
}

func (doctor startupDoctor) freeSpace(path string) doctorResult {
	if path == "" {
		return doctorResult{doctorSkipped, "not_configured"}
	}
	if doctor.FreeBytes == nil {
		return doctorResult{doctorSkipped, "unavailable"}
	}
	free, err := doctor.FreeBytes(path)
	if err != nil {
		return doctorResult{doctorWarning, "statfs_failed"}
	}
	detail := fmt.Sprintf("free_mib=%d", free>>20)
	if free < doctorFreeSpaceWarning {
		return doctorResult{doctorWarning, detail}
	}
	return doctorResult{doctorOK, detail}
}

// attachmentRoot checks only that the root is a directory. Its ownership,
// permissions and mount shape are validated by the attachment store when it
// starts (startup stage attachment-start); the doctor does not repeat that.
func (doctor startupDoctor) attachmentRoot() doctorResult {
	if doctor.AttachmentRoot == "" {
		return doctorResult{doctorSkipped, "not_filesystem_storage"}
	}
	info, err := os.Stat(doctor.AttachmentRoot)
	if err != nil {
		return doctorResult{doctorWarning, "missing"}
	}
	if !info.IsDir() {
		return doctorResult{doctorWarning, "not_a_directory"}
	}
	return doctorResult{doctorOK, "ownership_and_mount_checked_by_attachment_store"}
}

// oauthClient reports whether a Google OAuth client is configured. It never
// reads the secret; it only checks the mounted file is present.
func (doctor startupDoctor) oauthClient(clientID, secretFile string, required bool) doctorResult {
	if clientID == "" {
		if required {
			return doctorResult{doctorWarning, "client_id_missing"}
		}
		return doctorResult{doctorSkipped, "not_configured"}
	}
	if secretFile == "" {
		return doctorResult{doctorWarning, "client_secret_missing"}
	}
	if info, err := os.Stat(secretFile); err != nil || !info.Mode().IsRegular() {
		return doctorResult{doctorWarning, "client_secret_unreadable"}
	}
	return doctorResult{doctorOK, ""}
}

// dialCentralCertificate completes a TLS handshake without verification so
// an expired or untrusted certificate can still be inspected, then verifies
// the chain against the system roots for the report. Nothing is sent.
func dialCentralCertificate(ctx context.Context, address, serverName string) (*x509.Certificate, error, error) {
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}} //nolint:gosec // inspection only; no request is sent
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, err
	}
	defer connection.Close()
	state := connection.(*tls.Conn).ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return nil, nil, errors.New("central presented no certificate")
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range state.PeerCertificates[1:] {
		intermediates.AddCert(certificate)
	}
	leaf := state.PeerCertificates[0]
	_, verifyErr := leaf.Verify(x509.VerifyOptions{DNSName: serverName, Intermediates: intermediates})
	return leaf, verifyErr, nil
}

// fetchCentralDate reads the Date header of an unauthenticated GET of
// Central's base URL. Verification is skipped because only the header is
// read and no credential is sent; the TLS check reports trust separately.
func fetchCentralDate(ctx context.Context, rawURL string) (time.Time, error) {
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, DisableKeepAlives: true} //nolint:gosec // reads only the Date header
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return time.Time{}, err
	}
	response, err := (&http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(request)
	if err != nil {
		return time.Time{}, err
	}
	defer response.Body.Close()
	_, _ = io.CopyN(io.Discard, response.Body, doctorCentralResponseBody)
	return http.ParseTime(response.Header.Get("Date"))
}

func filesystemFreeBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil //nolint:gosec,unconvert // Bsize is positive; its type differs by OS
}
