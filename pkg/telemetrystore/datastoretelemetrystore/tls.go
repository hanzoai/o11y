// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/o11y/pkg/zappqtls"
)

const (
	defaultO11yDatastoreTLSDir = "/etc/hanzo/o11y-datastore-tls"
	defaultDatastoreTLSDir     = "/etc/hanzo/datastore-tls"

	envDatastoreTLS = "DATASTORE_TLS"

	envO11yDatastoreTLSDir        = "O11Y_DATASTORE_TLS_DIR"
	envO11yDatastoreTLSCert       = "O11Y_DATASTORE_TLS_CERT"
	envO11yDatastoreTLSKey        = "O11Y_DATASTORE_TLS_KEY"
	envO11yDatastoreTLSCA         = "O11Y_DATASTORE_TLS_CA"
	envO11yDatastoreTLSServerName = "O11Y_DATASTORE_TLS_SERVER_NAME"

	envDatastoreTLSDir        = "HANZO_DATASTORE_TLS_DIR"
	envDatastoreTLSCert       = "HANZO_DATASTORE_TLS_CERT"
	envDatastoreTLSKey        = "HANZO_DATASTORE_TLS_KEY"
	envDatastoreTLSCA         = "HANZO_DATASTORE_TLS_CA"
	envDatastoreTLSServerName = "HANZO_DATASTORE_TLS_SERVER_NAME"

	envZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"

	portNativePlain = "9010"
	portNativeTLS   = "9440"
	portHTTP        = "8123"
	portHTTPS       = "8443"
)

// Overridable in unit tests so host filesystems never leak into test runs.
var (
	probeO11yTLSDir    = defaultO11yDatastoreTLSDir
	probeDefaultTLSDir = defaultDatastoreTLSDir
)

type dsnTLSParams struct {
	dir        string
	certFile   string
	keyFile    string
	caFile     string
	serverName string
}

func (p dsnTLSParams) hasExplicitFiles() bool {
	return strings.TrimSpace(p.dir) != "" ||
		strings.TrimSpace(p.certFile) != "" ||
		strings.TrimSpace(p.keyFile) != "" ||
		strings.TrimSpace(p.caFile) != ""
}

// extractDSNTLSParams strips Hanzo TLS query parameters before github.com/hanzo-ds/go
// parses the DSN (preventing unknown query params from being sent as ClickHouse
// settings) and normalizes tcps://, clickhouses://, tcps+zt://, clickhouses+zt://,
// https://, and :9440/:8443 addresses.
func extractDSNTLSParams(raw string) (cleaned, defPort string, forceTLS bool, params dsnTLSParams) {
	trimmed := strings.TrimSpace(raw)
	defPort = portNativePlain
	if trimmed == "" || !strings.Contains(trimmed, "://") {
		if _, port, err := net.SplitHostPort(trimmed); err == nil {
			switch port {
			case portNativeTLS:
				return trimmed, portNativeTLS, true, params
			case portHTTPS:
				return trimmed, portHTTPS, true, params
			case portHTTP:
				return trimmed, portHTTP, false, params
			}
		}
		return trimmed, defPort, false, params
	}

	u, err := neturl.Parse(trimmed)
	if err != nil {
		return trimmed, defPort, false, params
	}

	q := u.Query()
	strip := func(k string) string {
		v := strings.TrimSpace(q.Get(k))
		q.Del(k)
		return v
	}
	params.dir = strip("tls_dir")
	params.certFile = strip("tls_cert")
	params.keyFile = strip("tls_key")
	params.caFile = strip("tls_ca")
	params.serverName = strip("tls_server_name")

	if params.hasExplicitFiles() {
		forceTLS = true
	}
	if v := strings.TrimSpace(q.Get("secure")); v != "" {
		if b, parseErr := strconv.ParseBool(v); parseErr == nil && b {
			forceTLS = true
		}
	} else if q.Has("secure") {
		forceTLS = true
	}

	switch strings.ToLower(u.Scheme) {
	case "http", "http+zt":
		defPort = portHTTP
	case "https", "https+zt":
		defPort = portHTTPS
		forceTLS = true
		if !q.Has("secure") {
			q.Set("secure", "true")
		}
	case "tcps", "clickhouses":
		u.Scheme = "tcp"
		defPort = portNativeTLS
		forceTLS = true
		if !q.Has("secure") {
			q.Set("secure", "true")
		}
	case "tcps+zt", "clickhouses+zt":
		u.Scheme = "tcp+zt"
		defPort = portNativeTLS
		forceTLS = true
		if !q.Has("secure") {
			q.Set("secure", "true")
		}
	default:
		switch u.Port() {
		case portNativeTLS:
			defPort = portNativeTLS
			forceTLS = true
		case portHTTPS:
			defPort = portHTTPS
			forceTLS = true
		case portHTTP:
			defPort = portHTTP
		}
	}

	u.RawQuery = q.Encode()
	return u.String(), defPort, forceTLS, params
}

// configurePurePQTLS attaches fail-closed Pure-PQ TLS 1.3 mTLS (MLKEM1024 /
// X25519MLKEM768 + FIPS 204 ML-DSA-65/87 client & server certificates) to opt
// whenever TLS is requested via DSN, :9440/:8443, DATASTORE_TLS=true, or
// explicit tls_* parameters.
//
// When HANZO_ZAP_REQUIRE_PQ=true is set, plaintext Datastore DSNs fail closed
// rather than connecting unencrypted.
func configurePurePQTLS(rawDSN string, opt *datastore.Options, forceTLS bool, params dsnTLSParams) error {
	if opt == nil {
		return nil
	}
	wantTLS := forceTLS || opt.TLS != nil || parseBoolEnv(envDatastoreTLS)
	if !wantTLS {
		if parseBoolEnv(zappqtls.EnvZAPRequirePQ) {
			return fmt.Errorf("datastoretelemetrystore: %s=true refuses plaintext datastore DSN (use tcps://...:9440, secure=true, or DATASTORE_TLS=true with Pure-PQ mTLS)", zappqtls.EnvZAPRequirePQ)
		}
		return nil
	}

	caPath, certPath, keyPath, serverName, err := resolveDatastorePQFiles(params)
	if err != nil {
		return err
	}
	if serverName == "" {
		target := rawDSN
		if len(opt.Addr) > 0 && opt.Addr[0] != "" {
			target = opt.Addr[0]
		}
		serverName = resolveServerName(target)
	}

	tlsCfg, err := zappqtls.LoadClientConfig(caPath, certPath, keyPath, serverName)
	if err != nil {
		return fmt.Errorf("datastoretelemetrystore: pure-pq mTLS config: %w", err)
	}
	opt.TLS = tlsCfg

	if len(tlsCfg.Certificates) > 0 && tlsCfg.Certificates[0].Leaf != nil {
		applyAuthForMTLS(&opt.Auth, strings.TrimSpace(tlsCfg.Certificates[0].Leaf.Subject.CommonName))
	}

	// github.com/hanzo-ds/go native conn.go skips tls.DialWithDialer when
	// DialContext is set (e.g. ZT fabric dialer). Wrap DialContext so Pure-PQ
	// TLS 1.3 mTLS runs over the underlying net.Conn.
	if opt.DialContext != nil && opt.Protocol == datastore.Native {
		baseDial := opt.DialContext
		opt.DialContext = func(ctx context.Context, dialAddr string) (net.Conn, error) {
			rawConn, err := baseDial(ctx, dialAddr)
			if err != nil {
				return nil, err
			}
			cfg := tlsCfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = resolveServerName(dialAddr)
			}
			tlsConn := tls.Client(rawConn, cfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				return nil, err
			}
			return tlsConn, nil
		}
	}
	return nil
}

func resolveDatastorePQFiles(params dsnTLSParams) (caPath, certPath, keyPath, serverName string, err error) {
	serverName = firstNonEmpty(
		params.serverName,
		os.Getenv(envO11yDatastoreTLSServerName),
		os.Getenv(envDatastoreTLSServerName),
		os.Getenv(envZAPTLSServerName),
	)

	// 1. Explicit DSN query params.
	if params.hasExplicitFiles() {
		ca, cert, key := expandDir(params.dir, params.caFile, params.certFile, params.keyFile)
		return ca, cert, key, serverName, nil
	}

	// 2. O11y-specific datastore TLS env vars.
	oDir := strings.TrimSpace(os.Getenv(envO11yDatastoreTLSDir))
	oCA := strings.TrimSpace(os.Getenv(envO11yDatastoreTLSCA))
	oCert := strings.TrimSpace(os.Getenv(envO11yDatastoreTLSCert))
	oKey := strings.TrimSpace(os.Getenv(envO11yDatastoreTLSKey))
	if oDir != "" || oCA != "" || oCert != "" || oKey != "" {
		ca, cert, key := expandDir(oDir, oCA, oCert, oKey)
		return ca, cert, key, serverName, nil
	}

	// 3. Default mounted o11y datastore TLS secret dir.
	if ca, cert, key, ok := probeDir(probeO11yTLSDir); ok {
		return ca, cert, key, serverName, nil
	}

	// 4. Shared datastore TLS env vars.
	dDir := strings.TrimSpace(os.Getenv(envDatastoreTLSDir))
	dCA := strings.TrimSpace(os.Getenv(envDatastoreTLSCA))
	dCert := strings.TrimSpace(os.Getenv(envDatastoreTLSCert))
	dKey := strings.TrimSpace(os.Getenv(envDatastoreTLSKey))
	if dDir != "" || dCA != "" || dCert != "" || dKey != "" {
		ca, cert, key := expandDir(dDir, dCA, dCert, dKey)
		return ca, cert, key, serverName, nil
	}

	// 5. Default mounted cluster datastore TLS secret dir.
	if ca, cert, key, ok := probeDir(probeDefaultTLSDir); ok {
		return ca, cert, key, serverName, nil
	}

	// 6. Shared Pure-PQ ZAP TLS env vars (HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR).
	ca, cert, key, configured := zappqtls.ResolveEnvPaths("", "", "")
	if configured {
		return ca, cert, key, serverName, nil
	}

	return "", "", "", serverName, errors.New("datastoretelemetrystore: Pure-PQ mTLS certificates are required for secure datastore DSN (set O11Y_DATASTORE_TLS_*, HANZO_DATASTORE_TLS_*, HANZO_ZAP_TLS_*, or HANZO_PQ_TLS_DIR)")
}

func expandDir(dir, ca, cert, key string) (string, string, string) {
	dir = strings.TrimSpace(dir)
	ca = strings.TrimSpace(ca)
	cert = strings.TrimSpace(cert)
	key = strings.TrimSpace(key)
	if dir != "" {
		if ca == "" {
			ca = filepath.Join(dir, "ca.crt")
		}
		if cert == "" {
			cert = filepath.Join(dir, "tls.crt")
		}
		if key == "" {
			key = filepath.Join(dir, "tls.key")
		}
	}
	return ca, cert, key
}

func probeDir(dir string) (ca, cert, key string, ok bool) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", "", "", false
	}
	ca = filepath.Join(dir, "ca.crt")
	cert = filepath.Join(dir, "tls.crt")
	key = filepath.Join(dir, "tls.key")
	if !fileExists(ca) || !fileExists(cert) || !fileExists(key) {
		return "", "", "", false
	}
	return ca, cert, key, true
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func resolveServerName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	host := s
	if strings.Contains(s, "://") {
		if u, err := neturl.Parse(s); err == nil {
			host = u.Hostname()
		}
	} else if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	return host
}

// applyAuthForMTLS reconciles ClickHouse username/password with a verified
// ML-DSA client certificate CN so ssl_certificates users authenticate cleanly.
func applyAuthForMTLS(auth *datastore.Auth, certCN string) {
	if auth == nil || certCN == "" {
		return
	}
	user := strings.TrimSpace(auth.Username)
	if (user == "" || user == "default") && auth.Password == "" {
		auth.Username = certCN
		return
	}
	if user == certCN {
		auth.Password = ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseBoolEnv(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
