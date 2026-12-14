package main

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"
)

// certificateCheckInterval is how often a reloader looks at its files; a
// variable so tests can check at once.
var certificateCheckInterval = 10 * time.Second

// certificateReloader serves a key pair from files and reloads it when
// either file changes (its modification time or size, through any symlink),
// so a renewed certificate is served without a restart. A pair that does
// not load (a renewal half written, a key that doesn't match) keeps the
// current one in service, and is tried again at the next check.
type certificateReloader struct {
	certFile, keyFile string
	clock             func() time.Time

	mu          sync.Mutex
	certificate *tls.Certificate
	stamp       [2]fileStamp
	checked     time.Time
	failing     bool
}

type fileStamp struct {
	modified time.Time
	size     int64
}

func newCertificateReloader(certFile, keyFile string) (*certificateReloader, error) {
	reloader := &certificateReloader{certFile: certFile, keyFile: keyFile, clock: time.Now}
	stamp, err := reloader.stat()
	if err != nil {
		return nil, err
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	reloader.certificate, reloader.stamp, reloader.checked = &certificate, stamp, reloader.clock()
	return reloader, nil
}

func (reloader *certificateReloader) stat() ([2]fileStamp, error) {
	var stamp [2]fileStamp
	for index, path := range []string{reloader.certFile, reloader.keyFile} {
		info, err := os.Stat(path)
		if err != nil {
			return stamp, err
		}
		stamp[index] = fileStamp{modified: info.ModTime(), size: info.Size()}
	}
	return stamp, nil
}

// current is the pair to serve, reloaded first when a check is due and a
// file changed.
func (reloader *certificateReloader) current() (*tls.Certificate, error) {
	reloader.mu.Lock()
	defer reloader.mu.Unlock()
	now := reloader.clock()
	if now.Sub(reloader.checked) < certificateCheckInterval {
		return reloader.certificate, nil
	}
	reloader.checked = now
	stamp, err := reloader.stat()
	if err != nil || stamp == reloader.stamp {
		reloader.report(err)
		return reloader.certificate, nil
	}
	certificate, err := tls.LoadX509KeyPair(reloader.certFile, reloader.keyFile)
	if err != nil {
		reloader.report(err)
		return reloader.certificate, nil
	}
	reloader.certificate, reloader.stamp = &certificate, stamp
	reloader.report(nil)
	slog.Info("sync node serves a renewed TLS certificate")
	return reloader.certificate, nil
}

// report logs a failed reload once, until one succeeds; the caller holds mu.
func (reloader *certificateReloader) report(err error) {
	if err == nil {
		reloader.failing = false
		return
	}
	if !reloader.failing {
		slog.Warn("sync node keeps its TLS certificate: the renewed files don't load yet", "reason", certificateErrorClass(err))
	}
	reloader.failing = true
}

func certificateErrorClass(err error) string {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return "unreadable"
	}
	return "invalid"
}

// GetCertificate is tls.Config.GetCertificate for a server.
func (reloader *certificateReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return reloader.current()
}

// GetClientCertificate is tls.Config.GetClientCertificate for a client.
func (reloader *certificateReloader) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return reloader.current()
}
