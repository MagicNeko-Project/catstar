package main

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

const tlsReloadCheckInterval = 60 * time.Second

type fileStamp struct {
	modTime time.Time
	size    int64
}

func statFileStamp(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{modTime: info.ModTime(), size: info.Size()}, nil
}

// reloadingCert caches a TLS key pair and reloads it automatically when either file changes on disk.
type reloadingCert struct {
	certPath      string
	keyPath       string
	checkInterval time.Duration
	now           func() time.Time
	logger        *slog.Logger

	mu        sync.RWMutex
	cert      *tls.Certificate
	certStamp fileStamp
	keyStamp  fileStamp
	lastCheck time.Time
}

func newReloadingCert(certPath, keyPath string, logger *slog.Logger) (*reloadingCert, error) {
	if logger == nil {
		logger = slog.Default()
	}
	rc := &reloadingCert{
		certPath:      certPath,
		keyPath:       keyPath,
		checkInterval: tlsReloadCheckInterval,
		now:           time.Now,
		logger:        logger,
	}
	if err := rc.loadInitial(); err != nil {
		return nil, err
	}
	return rc, nil
}

func (rc *reloadingCert) loadInitial() error {
	cs, err := statFileStamp(rc.certPath)
	if err != nil {
		return fmt.Errorf("inspect TLS certificate %s: %w", rc.certPath, err)
	}
	ks, err := statFileStamp(rc.keyPath)
	if err != nil {
		return fmt.Errorf("inspect TLS key %s: %w", rc.keyPath, err)
	}
	pair, err := tls.LoadX509KeyPair(rc.certPath, rc.keyPath)
	if err != nil {
		return fmt.Errorf("load TLS key pair: %w", err)
	}
	rc.cert = &pair
	rc.certStamp = cs
	rc.keyStamp = ks
	rc.lastCheck = rc.now()
	return nil
}

func (rc *reloadingCert) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	now := rc.now()

	rc.mu.RLock()
	cert := rc.cert
	stale := now.Sub(rc.lastCheck) >= rc.checkInterval
	rc.mu.RUnlock()
	if !stale {
		return cert, nil
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()
	if now.Sub(rc.lastCheck) < rc.checkInterval {
		return rc.cert, nil
	}
	rc.lastCheck = now

	cs, err := statFileStamp(rc.certPath)
	if err != nil {
		rc.logger.Warn("TLS cert reload stat failed; keeping previous certificate", "path", rc.certPath, "err", err)
		return rc.cert, nil
	}
	ks, err := statFileStamp(rc.keyPath)
	if err != nil {
		rc.logger.Warn("TLS key reload stat failed; keeping previous certificate", "path", rc.keyPath, "err", err)
		return rc.cert, nil
	}
	if cs == rc.certStamp && ks == rc.keyStamp {
		return rc.cert, nil
	}
	pair, err := tls.LoadX509KeyPair(rc.certPath, rc.keyPath)
	if err != nil {
		rc.logger.Warn("TLS key pair reload failed; keeping previous certificate", "err", err)
		return rc.cert, nil
	}
	rc.cert = &pair
	rc.certStamp = cs
	rc.keyStamp = ks
	rc.logger.Info("reloaded TLS certificate", "cert", rc.certPath)
	return rc.cert, nil
}
