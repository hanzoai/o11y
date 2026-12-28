// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/driver"
	"github.com/hanzo-ds/go/lib/proto"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/zappqtls"
)

const (
	portDatastoreZAP = "9996"

	defaultPQZAPTLSDir = "/etc/hanzo/pq-zap-tls"

	envDatastoreZAPTLSDir        = "DATASTORE_ZAP_TLS_DIR"
	envDatastoreZAPTLSCert       = "DATASTORE_ZAP_TLS_CERT"
	envDatastoreZAPTLSKey        = "DATASTORE_ZAP_TLS_KEY"
	envDatastoreZAPTLSCA         = "DATASTORE_ZAP_TLS_CA"
	envDatastoreZAPTLSServerName = "DATASTORE_ZAP_TLS_SERVER_NAME"

	envO11yDatastoreZAPTLSDir  = "O11Y_DATASTORE_ZAP_TLS_DIR"
	envO11yDatastoreZAPTLSCert = "O11Y_DATASTORE_ZAP_TLS_CERT"
	envO11yDatastoreZAPTLSKey  = "O11Y_DATASTORE_ZAP_TLS_KEY"
	envO11yDatastoreZAPTLSCA   = "O11Y_DATASTORE_ZAP_TLS_CA"

	defaultZAPLanes = 4
	maxZAPLanes     = 16
)

// Overridable in tests so host filesystems never leak into test runs.
var probePQZAPTLSDir = defaultPQZAPTLSDir

// ErrPurePQRequired is returned fail-closed when a ZAP connection fails strict
// Pure-PQ TLS 1.3 enforcement (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA mTLS).
var ErrPurePQRequired = errors.New("datastoretelemetrystore: pure post-quantum TLS 1.3 (MLKEM1024 + ML-DSA mTLS) required")

// IsZAPDSN reports whether raw addresses a Hanzo Datastore Pure-PQ ZAP endpoint
// (zap://, zap+pq://, zap+purepq://, zap+zt://, zap+pq+zt://, zap+purepq+zt://,
// or explicit ZAP port :9996).
func IsZAPDSN(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "zap://") ||
		strings.HasPrefix(lower, "zap+pq://") ||
		strings.HasPrefix(lower, "zap+purepq://") ||
		strings.HasPrefix(lower, "zap+zt://") ||
		strings.HasPrefix(lower, "zap+pq+zt://") ||
		strings.HasPrefix(lower, "zap+purepq+zt://") {
		return true
	}
	if strings.Contains(s, "://") {
		u, err := neturl.Parse(s)
		if err != nil {
			return false
		}
		return u.Port() == portDatastoreZAP
	}
	if _, port, err := net.SplitHostPort(s); err == nil {
		return port == portDatastoreZAP
	}
	return false
}

type zapOptions struct {
	Addr        string
	ZTService   string
	IsZT        bool
	Auth        zapAuthCredentials
	TLSConfig   *tls.Config
	DialTimeout time.Duration
	Lanes       int
}

func parseZAPDSN(raw string) (*zapOptions, error) {
	s := strings.TrimSpace(raw)
	if !IsZAPDSN(s) {
		return nil, fmt.Errorf("datastoretelemetrystore: not a ZAP DSN: %q", raw)
	}
	parseTarget := s
	if !strings.Contains(parseTarget, "://") {
		parseTarget = "zap+pq://" + parseTarget
	}
	u, err := neturl.Parse(parseTarget)
	if err != nil {
		return nil, fmt.Errorf("datastoretelemetrystore: parse ZAP DSN: %w", err)
	}

	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("datastoretelemetrystore: missing host in ZAP DSN %q", raw)
	}
	port := u.Port()
	if port == "" {
		port = portDatastoreZAP
	}

	schemeLower := strings.ToLower(u.Scheme)
	explicitZT := false
	for _, tok := range strings.Split(schemeLower, "+") {
		if tok == "zt" {
			explicitZT = true
			break
		}
	}
	hostLower := strings.ToLower(strings.TrimSuffix(host, "."))
	var ztSvc string
	isZT := false
	if strings.HasSuffix(hostLower, ".zt") {
		ztSvc = strings.TrimSuffix(hostLower, ".zt")
		isZT = ztSvc != ""
	} else if explicitZT {
		ztSvc = hostLower
		isZT = ztSvc != ""
		host = ztSvc + ".zt"
	}

	q := u.Query()
	var auth zapAuthCredentials
	if u.User != nil {
		auth.User = u.User.Username()
		auth.Password, _ = u.User.Password()
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		auth.Database = db
	}
	if auth.User == "" {
		auth.User = strings.TrimSpace(q.Get("username"))
	}
	if auth.Password == "" {
		auth.Password = q.Get("password")
	}
	if tok := strings.TrimSpace(q.Get("token")); tok != "" {
		auth.Token = tok
	}
	if db := strings.TrimSpace(q.Get("database")); db != "" {
		auth.Database = db
	}

	tlsParams := dsnTLSParams{
		dir:        strings.TrimSpace(q.Get("tls_dir")),
		certFile:   strings.TrimSpace(q.Get("tls_cert")),
		keyFile:    strings.TrimSpace(q.Get("tls_key")),
		caFile:     strings.TrimSpace(q.Get("tls_ca")),
		serverName: firstNonEmpty(q.Get("server_name"), q.Get("tls_server_name")),
	}

	addr := net.JoinHostPort(host, port)
	tlsCfg, certCN, err := buildPurePQZAPTLSConfig(addr, tlsParams)
	if err != nil {
		return nil, err
	}

	// When authenticating purely via mTLS certificate CN (no password/token),
	// keep auth.User empty on the wire when it matches the client cert CN so
	// ZapServer's SSLCertificateCredentials path binds the verified cert CN.
	if auth.Password == "" && auth.Token == "" && certCN != "" && (auth.User == "" || auth.User == certCN) {
		auth.User = ""
	}

	return &zapOptions{
		Addr:        addr,
		ZTService:   ztSvc,
		IsZT:        isZT,
		Auth:        auth,
		TLSConfig:   tlsCfg,
		DialTimeout: 5 * time.Second,
		Lanes:       defaultZAPLanes,
	}, nil
}

func resolveZAPPQFiles(params dsnTLSParams) (caPath, certPath, keyPath, serverName string, err error) {
	serverName = firstNonEmpty(
		params.serverName,
		os.Getenv(envO11yDatastoreTLSServerName),
		os.Getenv(envDatastoreZAPTLSServerName),
		os.Getenv(envZAPTLSServerName),
		os.Getenv(envDatastoreTLSServerName),
	)

	// 1. Explicit DSN query params.
	if params.hasExplicitFiles() {
		ca, cert, key := expandDir(params.dir, params.caFile, params.certFile, params.keyFile)
		return ca, cert, key, serverName, nil
	}

	// 2. O11y-specific ZAP or Datastore TLS env vars.
	if ca, cert, key, ok := resolveEnvGroup(
		envO11yDatastoreZAPTLSDir, envO11yDatastoreZAPTLSCA, envO11yDatastoreZAPTLSCert, envO11yDatastoreZAPTLSKey,
	); ok {
		return ca, cert, key, serverName, nil
	}
	if ca, cert, key, ok := resolveEnvGroup(
		envO11yDatastoreTLSDir, envO11yDatastoreTLSCA, envO11yDatastoreTLSCert, envO11yDatastoreTLSKey,
	); ok {
		return ca, cert, key, serverName, nil
	}

	// 3. Datastore ZAP TLS env vars.
	if ca, cert, key, ok := resolveEnvGroup(
		envDatastoreZAPTLSDir, envDatastoreZAPTLSCA, envDatastoreZAPTLSCert, envDatastoreZAPTLSKey,
	); ok {
		return ca, cert, key, serverName, nil
	}

	// 4. Shared Pure-PQ ZAP TLS env vars (HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR).
	if ca, cert, key, ok := resolveEnvGroup(
		zappqtls.EnvPQTLSDIR, zappqtls.EnvZAPTLSCA, zappqtls.EnvZAPTLSCert, zappqtls.EnvZAPTLSKey,
	); ok {
		return ca, cert, key, serverName, nil
	}

	// 5. Shared Datastore TLS env vars.
	if ca, cert, key, ok := resolveEnvGroup(
		envDatastoreTLSDir, envDatastoreTLSCA, envDatastoreTLSCert, envDatastoreTLSKey,
	); ok {
		return ca, cert, key, serverName, nil
	}

	// 6. Canonical mounted Pure-PQ ZAP secret dir, then o11y/datastore secret dirs.
	for _, dir := range []string{probePQZAPTLSDir, probeO11yTLSDir, probeDefaultTLSDir} {
		if ca, cert, key, ok := probeDir(dir); ok {
			return ca, cert, key, serverName, nil
		}
	}

	return "", "", "", serverName, fmt.Errorf(
		"%w: Pure-PQ mTLS certificates are required for zap+pq:// DSN (set HANZO_PQ_TLS_DIR, HANZO_ZAP_TLS_*, DATASTORE_ZAP_TLS_*, or O11Y_DATASTORE_TLS_*)",
		ErrPurePQRequired,
	)
}

func resolveEnvGroup(dirKey, caKey, certKey, keyKey string) (ca, cert, key string, ok bool) {
	dir := strings.TrimSpace(os.Getenv(dirKey))
	ca = strings.TrimSpace(os.Getenv(caKey))
	cert = strings.TrimSpace(os.Getenv(certKey))
	key = strings.TrimSpace(os.Getenv(keyKey))
	if dir == "" && ca == "" && cert == "" && key == "" {
		return "", "", "", false
	}
	ca, cert, key = expandDir(dir, ca, cert, key)
	return ca, cert, key, true
}

// buildPurePQZAPTLSConfig constructs a fail-closed Pure-PQ TLS 1.3 mTLS config:
//   - TLS 1.3 only (MinVersion == MaxVersion == tls.VersionTLS13)
//   - Pure FIPS 203 MLKEM1024 key exchange only (zero P-256, zero X25519, zero hybrid)
//   - FIPS 204 ML-DSA client and peer certificates required and verified
func buildPurePQZAPTLSConfig(addr string, params dsnTLSParams) (*tls.Config, string, error) {
	caPath, certPath, keyPath, serverName, err := resolveZAPPQFiles(params)
	if err != nil {
		return nil, "", err
	}
	if serverName == "" {
		serverName = resolveServerName(addr)
	}
	if strings.TrimSpace(caPath) == "" || strings.TrimSpace(certPath) == "" || strings.TrimSpace(keyPath) == "" {
		return nil, "", fmt.Errorf("%w: ca, cert, and key paths are all required (ca=%t cert=%t key=%t)",
			ErrPurePQRequired, caPath != "", certPath != "", keyPath != "")
	}

	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, "", fmt.Errorf("datastoretelemetrystore: read PQ CA %s: %w", caPath, err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, "", fmt.Errorf("datastoretelemetrystore: no valid certificates in PQ CA %s", caPath)
	}

	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, "", fmt.Errorf("datastoretelemetrystore: load PQ client keypair (%s, %s): %w", certPath, keyPath, err)
	}
	if len(pair.Certificate) == 0 {
		return nil, "", fmt.Errorf("%w: empty client certificate chain", ErrPurePQRequired)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, "", fmt.Errorf("datastoretelemetrystore: parse client leaf cert %s: %w", certPath, err)
	}
	pair.Leaf = leaf
	if err := verifyPurePQCert(leaf, "client"); err != nil {
		return nil, "", err
	}
	for i := 1; i < len(pair.Certificate); i++ {
		c, err := x509.ParseCertificate(pair.Certificate[i])
		if err != nil {
			return nil, "", fmt.Errorf("datastoretelemetrystore: parse client chain cert[%d]: %w", i, err)
		}
		if err := verifyPurePQCert(c, "client chain"); err != nil {
			return nil, "", err
		}
	}

	cfg := &tls.Config{
		RootCAs:                caPool,
		Certificates:           []tls.Certificate{pair},
		ServerName:             strings.TrimSpace(serverName),
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		VerifyConnection:       verifyPurePQZAPConnection,
	}
	return cfg, strings.TrimSpace(leaf.Subject.CommonName), nil
}

func verifyPurePQCert(cert *x509.Certificate, role string) error {
	if cert == nil {
		return fmt.Errorf("%w: nil %s certificate", ErrPurePQRequired, role)
	}
	if _, ok := cert.PublicKey.(*mldsa.PublicKey); !ok {
		return fmt.Errorf("%w: %s certificate public key is %T, want *mldsa.PublicKey (FIPS 204 ML-DSA)",
			ErrPurePQRequired, role, cert.PublicKey)
	}
	switch cert.SignatureAlgorithm {
	case x509.MLDSA44, x509.MLDSA65, x509.MLDSA87:
		return nil
	default:
		return fmt.Errorf("%w: %s certificate signature algorithm is %v, want ML-DSA",
			ErrPurePQRequired, role, cert.SignatureAlgorithm)
	}
}

func verifyPurePQZAPConnection(cs tls.ConnectionState) error {
	if cs.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: negotiated TLS version 0x%04x, want TLS 1.3", ErrPurePQRequired, cs.Version)
	}
	if cs.CurveID != tls.MLKEM1024 {
		return fmt.Errorf("%w: negotiated key exchange %v, want pure MLKEM1024", ErrPurePQRequired, cs.CurveID)
	}
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("%w: peer presented no certificate", ErrPurePQRequired)
	}
	for i, c := range cs.PeerCertificates {
		if err := verifyPurePQCert(c, fmt.Sprintf("peer[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Single Pure-PQ mTLS 1.3 Cap'n Proto Two-Party RPC lane
// ---------------------------------------------------------------------------

var errZAPClosed = errors.New("datastore zap: connection closed")

type pendingZAPResult struct {
	ret rpcReturn
	err error
}

type zapLane struct {
	conn         *tls.Conn
	tlsState     tls.ConnectionState
	bootstrapCap uint32

	writeMu sync.Mutex
	nextQID atomic.Uint32

	pendMu  sync.Mutex
	pending map[uint32]chan pendingZAPResult

	closed   atomic.Bool
	closeErr atomic.Value
	done     chan struct{}
}

func dialZAPLane(ctx context.Context, opts *zapOptions) (*zapLane, error) {
	var (
		raw net.Conn
		err error
	)
	if opts.IsZT {
		fn := registeredZTDialer()
		if fn == nil {
			return nil, errors.New("datastoretelemetrystore: zt:// dialer not registered (call RegisterZTDialer)")
		}
		dialCtx := ctx
		var cancel context.CancelFunc
		if opts.DialTimeout > 0 {
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				dialCtx, cancel = context.WithTimeout(ctx, opts.DialTimeout)
				defer cancel()
			}
		}
		raw, err = fn(dialCtx, opts.ZTService)
	} else {
		d := &net.Dialer{Timeout: opts.DialTimeout}
		raw, err = d.DialContext(ctx, "tcp", opts.Addr)
	}
	if err != nil {
		return nil, fmt.Errorf("datastore zap dial %s: %w", opts.Addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	tc := tls.Client(raw, opts.TLSConfig.Clone())
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq handshake %s: %w", opts.Addr, err)
	}
	st := tc.ConnectionState()
	if err := verifyPurePQZAPConnection(st); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq verify %s: %w", opts.Addr, err)
	}

	l := &zapLane{
		conn:     tc,
		tlsState: st,
		pending:  make(map[uint32]chan pendingZAPResult),
		done:     make(chan struct{}),
	}
	go l.readLoop()

	bootCap, err := l.bootstrap(ctx)
	if err != nil {
		_ = l.Close()
		return nil, err
	}
	l.bootstrapCap = bootCap

	if opts.Auth.User != "" || opts.Auth.Password != "" || opts.Auth.Token != "" {
		if _, err := l.authenticate(ctx, opts.Auth); err != nil {
			_ = l.Close()
			return nil, fmt.Errorf("datastore zap authenticate: %w", err)
		}
	}
	return l, nil
}

func (l *zapLane) isClosed() bool { return l.closed.Load() }

func (l *zapLane) fail(err error) {
	if err == nil {
		err = errZAPClosed
	}
	if l.closed.CompareAndSwap(false, true) {
		l.closeErr.Store(err)
		_ = l.conn.Close()
		l.pendMu.Lock()
		for id, ch := range l.pending {
			ch <- pendingZAPResult{err: err}
			delete(l.pending, id)
		}
		l.pendMu.Unlock()
	}
}

func (l *zapLane) Close() error {
	l.fail(errZAPClosed)
	<-l.done
	return nil
}

func (l *zapLane) writeFrame(frame []byte) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.closed.Load() {
		return errZAPClosed
	}
	_, err := l.conn.Write(frame)
	return err
}

func (l *zapLane) readLoop() {
	defer close(l.done)
	br := bufio.NewReaderSize(l.conn, 64<<10)
	for {
		msg, err := readCapnpMessage(br)
		if err != nil {
			l.fail(err)
			return
		}
		which, ret, abortReason, err := decodeRPCMessage(msg)
		if err != nil {
			l.fail(err)
			return
		}
		switch which {
		case rpcMsgReturn:
			l.pendMu.Lock()
			ch := l.pending[ret.answerID]
			delete(l.pending, ret.answerID)
			l.pendMu.Unlock()
			if ch != nil {
				ch <- pendingZAPResult{ret: ret}
			}
		case rpcMsgAbort:
			l.fail(fmt.Errorf("datastore zap abort: %s", abortReason))
			return
		}
	}
}

func (l *zapLane) sendQuestion(ctx context.Context, qid uint32, frame []byte, keepResultCaps bool) (rpcReturn, error) {
	if err := ctx.Err(); err != nil {
		return rpcReturn{}, err
	}
	ch := make(chan pendingZAPResult, 1)
	l.pendMu.Lock()
	if l.closed.Load() {
		l.pendMu.Unlock()
		if v := l.closeErr.Load(); v != nil {
			return rpcReturn{}, v.(error)
		}
		return rpcReturn{}, errZAPClosed
	}
	l.pending[qid] = ch
	l.pendMu.Unlock()

	if err := l.writeFrame(frame); err != nil {
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		l.fail(err)
		return rpcReturn{}, err
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return rpcReturn{}, res.err
		}
		if !res.ret.noFinishNeeded {
			_ = l.writeFrame(encodeFinishMessage(qid, !keepResultCaps))
		}
		if res.ret.which != rpcRetResults {
			return rpcReturn{}, parseDatastoreException(res.ret.errText)
		}
		return res.ret, nil
	case <-ctx.Done():
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		_ = l.writeFrame(encodeFinishMessage(qid, true))
		return rpcReturn{}, ctx.Err()
	}
}

func (l *zapLane) bootstrap(ctx context.Context) (uint32, error) {
	qid := l.nextQID.Add(1)
	ret, err := l.sendQuestion(ctx, qid, encodeBootstrapMessage(qid), true)
	if err != nil {
		return 0, fmt.Errorf("datastore zap bootstrap: %w", err)
	}
	capIdx, ok := ret.results.getCapIdx(0)
	if !ok {
		return 0, errors.New("datastore zap bootstrap: missing capability pointer")
	}
	return resolveExportedCapFromPayload(ret.results, capIdx)
}

func (l *zapLane) call(
	ctx context.Context,
	capID uint32,
	interfaceID uint64,
	methodID uint16,
	keepResultCaps bool,
	writeParams func(payload capnpStructBuilder),
) (rpcReturn, error) {
	qid := l.nextQID.Add(1)
	frame := encodeCallMessage(qid, capID, interfaceID, methodID, !keepResultCaps, writeParams)
	return l.sendQuestion(ctx, qid, frame, keepResultCaps)
}

func (l *zapLane) release(capID uint32) {
	if l == nil || l.closed.Load() {
		return
	}
	_ = l.writeFrame(encodeReleaseMessage(capID, 1))
}

func (l *zapLane) authenticate(ctx context.Context, auth zapAuthCredentials) (string, error) {
	ret, err := l.call(ctx, l.bootstrapCap, ifaceIDDatastore, methodDSAuthenticate, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeAuthCredentials(params.initStruct(0, 0, 4), auth)
	})
	if err != nil {
		return "", err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return "", errors.New("datastore zap authenticate: missing result struct")
	}
	if !res.bit(0) {
		return "", errors.New("datastore zap authenticate: authentication rejected")
	}
	return res.getText(0), nil
}

// ---------------------------------------------------------------------------
// QueryResultStream handle
// ---------------------------------------------------------------------------

type zapQueryStream struct {
	lane   *zapLane
	capID  uint32
	closed atomic.Bool
}

func (s *zapQueryStream) NextChunk(ctx context.Context, maxBytes uint32) (chunk []byte, done bool, rowsRead uint64, err error) {
	if s.closed.Load() {
		return nil, true, 0, errZAPClosed
	}
	if maxBytes == 0 {
		maxBytes = defaultQueryChunkBytes
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamNextChunk, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 1, 0)
		// NextChunkParams.maxBytes has Cap'n Proto default 1048576 (XOR on wire).
		params.setUint32(0, maxBytes^defaultQueryChunkBytes)
	})
	if err != nil {
		return nil, false, 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, true, 0, nil
	}
	return res.getData(0), res.bit(0), res.uint64(8), nil
}

func (s *zapQueryStream) Cancel(ctx context.Context) error {
	if s.closed.Load() {
		return nil
	}
	_, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamCancel, false, func(payload capnpStructBuilder) {
		payload.initStruct(0, 0, 0)
	})
	return err
}

func (s *zapQueryStream) Close() error {
	if s != nil && s.closed.CompareAndSwap(false, true) {
		s.lane.release(s.capID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Multi-lane Pure-PQ mTLS 1.3 ZAP driver.Conn (100% binary Native format)
// ---------------------------------------------------------------------------

type zapConn struct {
	opts *zapOptions

	mu     sync.Mutex
	lanes  []*zapLane
	rr     atomic.Uint64
	closed atomic.Bool

	versionMu sync.Mutex
	version   *driver.ServerVersion

	schemaMu    sync.RWMutex
	schemaCache map[string][]zapColMeta
}

var _ driver.Conn = (*zapConn)(nil)

func openZAPConn(rawDSN string, connCfg telemetrystore.ConnectionConfig) (*zapConn, error) {
	opts, err := parseZAPDSN(rawDSN)
	if err != nil {
		return nil, err
	}
	if connCfg.DialTimeout > 0 {
		opts.DialTimeout = connCfg.DialTimeout
	}
	if connCfg.MaxOpenConns > 0 {
		opts.Lanes = min(connCfg.MaxOpenConns, maxZAPLanes)
	}
	if opts.Lanes <= 0 {
		opts.Lanes = defaultZAPLanes
	}
	return &zapConn{
		opts:        opts,
		lanes:       make([]*zapLane, opts.Lanes),
		schemaCache: make(map[string][]zapColMeta),
	}, nil
}

func (c *zapConn) acquireLane(ctx context.Context) (*zapLane, error) {
	if c.closed.Load() {
		return nil, errZAPClosed
	}
	idx := int(c.rr.Add(1)-1) % len(c.lanes)

	c.mu.Lock()
	if l := c.lanes[idx]; l != nil && !l.isClosed() {
		c.mu.Unlock()
		return l, nil
	}
	c.mu.Unlock()

	lane, err := dialZAPLane(ctx, c.opts)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		_ = lane.Close()
		return nil, errZAPClosed
	}
	if existing := c.lanes[idx]; existing != nil && !existing.isClosed() {
		c.mu.Unlock()
		_ = lane.Close()
		return existing, nil
	}
	c.lanes[idx] = lane
	c.mu.Unlock()
	return lane, nil
}

func (c *zapConn) Contributors() []string { return []string{"hanzo-zap"} }

func (c *zapConn) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.mu.Lock()
	lanes := c.lanes
	c.lanes = make([]*zapLane, len(lanes))
	c.mu.Unlock()
	for _, l := range lanes {
		if l != nil {
			_ = l.Close()
		}
	}
	return nil
}

func (c *zapConn) Stats() driver.Stats {
	c.mu.Lock()
	open := 0
	for _, l := range c.lanes {
		if l != nil && !l.isClosed() {
			open++
		}
	}
	maxLanes := len(c.lanes)
	c.mu.Unlock()
	return driver.Stats{
		MaxOpenConns: maxLanes,
		MaxIdleConns: maxLanes,
		Open:         open,
		Idle:         open,
	}
}

func (c *zapConn) Ping(ctx context.Context) error {
	_, err := c.execQuery(ctx, "SELECT 1", "Native")
	return err
}

func (c *zapConn) ServerVersion() (*driver.ServerVersion, error) {
	c.versionMu.Lock()
	if c.version != nil {
		v := *c.version
		c.versionMu.Unlock()
		return &v, nil
	}
	c.versionMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), max(c.opts.DialTimeout, 5*time.Second))
	defer cancel()

	var (
		displayName string
		versionStr  string
		revision    uint32
		timezone    string
	)
	row := c.QueryRow(ctx, "SELECT displayName(), version(), revision(), timezone()")
	if err := row.Scan(&displayName, &versionStr, &revision, &timezone); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	v := &driver.ServerVersion{
		Name:        displayName,
		DisplayName: displayName,
		Revision:    uint64(revision),
		Version:     proto.ParseVersion(versionStr),
		Timezone:    loc,
	}
	c.versionMu.Lock()
	c.version = v
	c.versionMu.Unlock()
	cp := *v
	return &cp, nil
}

func (c *zapConn) serverTimezone() *time.Location {
	c.versionMu.Lock()
	v := c.version
	c.versionMu.Unlock()
	if v != nil && v.Timezone != nil {
		return v.Timezone
	}
	return time.UTC
}

func (c *zapConn) execQuery(ctx context.Context, sql, format string) ([]byte, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = "Native"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSExecQuery, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.opts.Auth != (zapAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.opts.Auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, nil
	}
	return res.getData(0), nil
}

func (c *zapConn) streamQuery(ctx context.Context, sql, format string) (*zapQueryStream, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = "Native"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSStreamQuery, true, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.opts.Auth != (zapAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.opts.Auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing result struct")
	}
	capIdx, ok := res.getCapIdx(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing stream capability")
	}
	exportID, err := resolveExportedCapFromPayload(ret.results, capIdx)
	if err != nil {
		return nil, err
	}
	return &zapQueryStream{lane: lane, capID: exportID}, nil
}

func (c *zapConn) insertColumnarBatch(ctx context.Context, batch zapColumnarBatch) (uint64, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return 0, err
	}
	if batch.Database == "" {
		batch.Database = c.opts.Auth.Database
	}
	if batch.Format == "" {
		batch.Format = "Native"
	}
	if batch.Auth == (zapAuthCredentials{}) {
		batch.Auth = c.opts.Auth
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSInsertColumnarBatch, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeColumnarBatch(params.initStruct(0, 1, 6), batch)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

func (c *zapConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	tz := c.serverTimezone()
	bound, err := bindZAPSQL(tz, query, args...)
	if err != nil {
		return nil, err
	}
	stream, err := c.streamQuery(ctx, bound, "Native")
	if err != nil {
		return nil, err
	}
	return newZAPRows(ctx, stream, tz)
}

func (c *zapConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	rows, err := c.Query(ctx, query, args...)
	if err != nil {
		return &zapRow{err: err}
	}
	return &zapRow{rows: rows.(*zapRows)}
}

func (c *zapConn) Select(ctx context.Context, dest any, query string, args ...any) error {
	return zapScanSelect(c.Query, ctx, dest, query, args...)
}

func (c *zapConn) Exec(ctx context.Context, query string, args ...any) error {
	bound, err := bindZAPSQL(c.serverTimezone(), query, args...)
	if err != nil {
		return err
	}
	_, err = c.execQuery(ctx, bound, "Native")
	return err
}

func (c *zapConn) AsyncInsert(ctx context.Context, query string, wait bool, args ...any) error {
	bound, err := bindZAPSQL(c.serverTimezone(), query, args...)
	if err != nil {
		return err
	}
	waitVal := "0"
	if wait {
		waitVal = "1"
	}
	stmt := strings.TrimSpace(bound)
	upper := strings.ToUpper(stmt)
	if strings.HasPrefix(upper, "INSERT") && !strings.Contains(upper, "ASYNC_INSERT") {
		if idx := strings.Index(upper, " VALUES"); idx > 0 {
			stmt = stmt[:idx] + fmt.Sprintf(" SETTINGS async_insert=1, wait_for_async_insert=%s", waitVal) + stmt[idx:]
		}
	}
	_, err = c.execQuery(ctx, stmt, "Native")
	return err
}

func (c *zapConn) PrepareBatch(ctx context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	db, table, requestedCols, err := parseInsertInto(query, c.opts.Auth.Database)
	if err != nil {
		return nil, err
	}
	cols, err := c.resolveInsertColumns(ctx, db, table, requestedCols)
	if err != nil {
		return nil, err
	}

	block := &proto.Block{
		ServerContext: &column.ServerContext{
			Timezone: c.serverTimezone(),
		},
	}
	for _, col := range cols {
		if err := block.AddColumn(col.name, column.Type(col.typ)); err != nil {
			return nil, fmt.Errorf("datastore zap PrepareBatch column %s (%s): %w", col.name, col.typ, err)
		}
	}
	return &zapBatch{
		ctx:       ctx,
		conn:      c,
		database:  db,
		table:     table,
		block:     block,
		structMap: &zapStructMap{},
	}, nil
}

func (c *zapConn) tableSchemaKey(db, table string) string {
	return db + "." + table
}

func (c *zapConn) invalidateTableSchema(db, table string) {
	c.schemaMu.Lock()
	delete(c.schemaCache, c.tableSchemaKey(db, table))
	c.schemaMu.Unlock()
}

func (c *zapConn) resolveInsertColumns(ctx context.Context, db, table string, requested []string) ([]zapColMeta, error) {
	key := c.tableSchemaKey(db, table)
	c.schemaMu.RLock()
	allCols, cached := c.schemaCache[key]
	c.schemaMu.RUnlock()

	if !cached {
		fetched, err := c.describeTable(ctx, db, table)
		if err != nil {
			return nil, err
		}
		allCols = fetched
		c.schemaMu.Lock()
		c.schemaCache[key] = allCols
		c.schemaMu.Unlock()
	}

	if len(requested) == 0 {
		return allCols, nil
	}
	byName := make(map[string]string, len(allCols))
	for _, col := range allCols {
		byName[col.name] = col.typ
	}
	out := make([]zapColMeta, 0, len(requested))
	for _, name := range requested {
		typ, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("datastore zap PrepareBatch: column %q not found in %s", name, formatQualifiedTable(db, table))
		}
		out = append(out, zapColMeta{name: name, typ: typ})
	}
	return out, nil
}

func (c *zapConn) describeTable(ctx context.Context, db, table string) ([]zapColMeta, error) {
	rows, err := c.Query(ctx, "DESCRIBE TABLE "+formatQualifiedTable(db, table))
	if err != nil {
		return nil, fmt.Errorf("datastore zap DESCRIBE TABLE %s: %w", formatQualifiedTable(db, table), err)
	}
	defer rows.Close()

	colCount := len(rows.Columns())
	if colCount < 2 {
		return nil, fmt.Errorf("datastore zap DESCRIBE TABLE %s: expected at least 2 columns, got %d", formatQualifiedTable(db, table), colCount)
	}
	var cols []zapColMeta
	for rows.Next() {
		var (
			name        string
			colType     string
			defaultType string
			ignore      string
		)
		dest := []any{&name, &colType}
		if colCount >= 3 {
			dest = append(dest, &defaultType)
		}
		for len(dest) < colCount {
			dest = append(dest, &ignore)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("datastore zap scan DESCRIBE TABLE %s: %w", formatQualifiedTable(db, table), err)
		}
		if defaultType == "MATERIALIZED" || defaultType == "ALIAS" || defaultType == "EPHEMERAL" {
			continue
		}
		cols = append(cols, zapColMeta{name: name, typ: colType})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("datastore zap DESCRIBE TABLE %s returned no insertable columns", formatQualifiedTable(db, table))
	}
	return cols, nil
}
