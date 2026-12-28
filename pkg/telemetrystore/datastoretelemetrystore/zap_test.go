// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/proto"
	chproto "github.com/hanzo-ds/native/proto"
	o11yerrors "hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/instrumentation/instrumentationtest"
	"hanzo.ai/o11y/pkg/telemetrystore"
	"hanzo.ai/o11y/pkg/zappqtls"
)

func isolateZAPTLSEnv(t *testing.T) {
	t.Helper()
	isolateTLSEnv(t)
	origPQ := probePQZAPTLSDir
	probePQZAPTLSDir = ""
	t.Cleanup(func() { probePQZAPTLSDir = origPQ })
	for _, k := range []string{
		envDatastoreZAPTLSDir, envDatastoreZAPTLSCert, envDatastoreZAPTLSKey, envDatastoreZAPTLSCA, envDatastoreZAPTLSServerName,
		envO11yDatastoreZAPTLSDir, envO11yDatastoreZAPTLSCert, envO11yDatastoreZAPTLSKey, envO11yDatastoreZAPTLSCA,
	} {
		t.Setenv(k, "")
	}
}

// ---------------------------------------------------------------------------
// In-process Pure-PQ mTLS 1.3 Cap'n Proto v2 ZAP test server (Native binary)
// ---------------------------------------------------------------------------

type mockZAPServer struct {
	ln          net.Listener
	mu          sync.Mutex
	authCalls   []zapAuthCredentials
	execCalls   []struct{ sql, format string }
	streamCalls []struct{ sql, format string }
	inserts     []zapColumnarBatch
	cancels     atomic.Int32
	onExec      func(sql, format string) ([]byte, string)
	onStream    func(sql, format string) ([][]byte, string)
	onInsert    func(batch zapColumnarBatch) (uint64, string)
	wg          sync.WaitGroup
}

func startMockPurePQZAPServer(t *testing.T, srvTLS *tls.Config) *mockZAPServer {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	s := &mockZAPServer{ln: ln}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *mockZAPServer) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(conn net.Conn) {
			defer s.wg.Done()
			defer conn.Close()
			s.serveConn(conn.(*tls.Conn))
		}(c)
	}
}

func (s *mockZAPServer) serveConn(tc *tls.Conn) {
	if err := tc.Handshake(); err != nil {
		return
	}
	br := bufio.NewReaderSize(tc, 64<<10)
	var nextExport uint32 = 10
	type streamState struct {
		chunks [][]byte
		idx    int
	}
	streams := make(map[uint32]*streamState)

	for {
		msg, err := readCapnpMessage(br)
		if err != nil {
			return
		}
		root, ok := msg.rootStruct()
		if !ok {
			return
		}
		switch root.uint16(0) {
		case rpcMsgBootstrap:
			bs, _ := root.getStruct(0)
			qid := bs.uint32(0)
			_, _ = tc.Write(mockReturnCap(qid, 1))
		case rpcMsgFinish, rpcMsgRelease:
			continue
		case rpcMsgCall:
			call, _ := root.getStruct(0)
			qid := call.uint32(0)
			methodID := call.uint16(4)
			ifaceID := call.uint64(8)
			target, _ := call.getStruct(0)
			capID := target.uint32(0)
			payload, _ := call.getStruct(1)
			params, _ := payload.getStruct(0)

			switch ifaceID {
			case ifaceIDDatastore:
				switch methodID {
				case methodDSAuthenticate:
					authS, _ := params.getStruct(0)
					creds := readMockAuth(authS)
					s.mu.Lock()
					s.authCalls = append(s.authCalls, creds)
					s.mu.Unlock()
					_, _ = tc.Write(mockReturnAuthenticate(qid, true, creds.User))
				case methodDSExecQuery:
					sqlText := params.getText(0)
					format := params.getText(1)
					s.mu.Lock()
					s.execCalls = append(s.execCalls, struct{ sql, format string }{sqlText, format})
					fn := s.onExec
					s.mu.Unlock()
					var data []byte
					var errText string
					if fn != nil {
						data, errText = fn(sqlText, format)
					}
					if errText != "" {
						_, _ = tc.Write(mockReturnException(qid, errText))
					} else {
						_, _ = tc.Write(mockReturnBytes(qid, data))
					}
				case methodDSStreamQuery:
					sqlText := params.getText(0)
					format := params.getText(1)
					s.mu.Lock()
					s.streamCalls = append(s.streamCalls, struct{ sql, format string }{sqlText, format})
					fn := s.onStream
					s.mu.Unlock()
					var chunks [][]byte
					var errText string
					if fn != nil {
						chunks, errText = fn(sqlText, format)
					}
					if errText != "" {
						_, _ = tc.Write(mockReturnException(qid, errText))
						continue
					}
					nextExport++
					streams[nextExport] = &streamState{chunks: chunks}
					_, _ = tc.Write(mockReturnStreamCap(qid, nextExport))
				case methodDSInsertColumnarBatch:
					batchS, _ := params.getStruct(0)
					batch := readMockBatch(batchS)
					s.mu.Lock()
					s.inserts = append(s.inserts, batch)
					fn := s.onInsert
					s.mu.Unlock()
					written := batch.RowCount
					var errText string
					if fn != nil {
						written, errText = fn(batch)
					}
					if errText != "" {
						_, _ = tc.Write(mockReturnException(qid, errText))
					} else {
						_, _ = tc.Write(mockReturnUint64(qid, written))
					}
				}
			case ifaceIDQueryResultStream:
				st := streams[capID]
				switch methodID {
				case methodQueryStreamNextChunk:
					if st == nil || st.idx >= len(st.chunks) {
						_, _ = tc.Write(mockReturnChunk(qid, nil, true, 0))
					} else {
						chunk := st.chunks[st.idx]
						st.idx++
						done := st.idx >= len(st.chunks)
						_, _ = tc.Write(mockReturnChunk(qid, chunk, done, uint64(st.idx)))
					}
				case methodQueryStreamCancel:
					s.cancels.Add(1)
					delete(streams, capID)
					_, _ = tc.Write(mockReturnEmpty(qid))
				}
			}
		}
	}
}

func readMockAuth(s capnpStructReader) zapAuthCredentials {
	return zapAuthCredentials{
		User:     s.getText(0),
		Password: s.getText(1),
		Token:    s.getText(2),
		Database: s.getText(3),
	}
}

func readMockBatch(s capnpStructReader) zapColumnarBatch {
	b := zapColumnarBatch{
		RowCount: s.uint64(0),
		Database: s.getText(0),
		Table:    s.getText(1),
		Format:   s.getText(2),
		Payload:  s.getData(4),
	}
	for _, c := range s.getStructList(3) {
		b.Columns = append(b.Columns, zapColumnChunk{
			Name: c.getText(0),
			Type: c.getText(1),
			Data: c.getData(2),
		})
	}
	if authS, ok := s.getStruct(5); ok {
		b.Auth = readMockAuth(authS)
	}
	return b
}

func mockReturnCap(answerID, exportID uint32) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	payload.b.words[payload.ptrWord(0)] = 3 | (0 << 32) // capIdx 0
	caps := payload.initStructList(1, 1, 1, 1)
	caps[0].setUint16(0, rpcCapSenderHosted)
	caps[0].setUint32(4, exportID)
	return b.marshalFramed()
}

func mockReturnStreamCap(answerID, exportID uint32) []byte {
	b := newCapnpBuilder(18)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	res := payload.initStruct(0, 0, 1)
	res.b.words[res.ptrWord(0)] = 3 | (0 << 32) // capIdx 0
	caps := payload.initStructList(1, 1, 1, 1)
	caps[0].setUint16(0, rpcCapSenderHosted)
	caps[0].setUint32(4, exportID)
	return b.marshalFramed()
}

func mockReturnAuthenticate(answerID uint32, ok bool, user string) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	res := payload.initStruct(0, 1, 1)
	res.setBit(0, ok)
	res.setText(0, user)
	return b.marshalFramed()
}

func mockReturnBytes(answerID uint32, data []byte) []byte {
	b := newCapnpBuilder(16 + len(data)/8)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	res := payload.initStruct(0, 0, 1)
	res.setData(0, data)
	return b.marshalFramed()
}

func mockReturnUint64(answerID uint32, val uint64) []byte {
	b := newCapnpBuilder(16)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	res := payload.initStruct(0, 1, 0)
	res.setUint64(0, val)
	return b.marshalFramed()
}

func mockReturnChunk(answerID uint32, chunk []byte, done bool, rowsRead uint64) []byte {
	b := newCapnpBuilder(16 + len(chunk)/8)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	res := payload.initStruct(0, 2, 1)
	res.setBit(0, done)
	res.setUint64(8, rowsRead)
	res.setData(0, chunk)
	return b.marshalFramed()
}

func mockReturnEmpty(answerID uint32) []byte {
	b := newCapnpBuilder(12)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetResults)
	payload := ret.initStruct(0, 0, 2)
	payload.initStruct(0, 0, 0)
	return b.marshalFramed()
}

func mockReturnException(answerID uint32, reason string) []byte {
	b := newCapnpBuilder(16 + len(reason)/8)
	msg := b.initRootStruct(1, 1)
	msg.setUint16(0, rpcMsgReturn)
	ret := msg.initStruct(0, 2, 1)
	ret.setUint32(0, answerID)
	ret.setUint16(6, rpcRetException)
	ex := ret.initStruct(0, 1, 1)
	ex.setText(0, reason)
	return b.marshalFramed()
}

func encodeTestNativeBlock(t *testing.T, cols []zapColMeta, rows [][]any) []byte {
	t.Helper()
	blk := &proto.Block{
		ServerContext: &column.ServerContext{Timezone: time.UTC},
	}
	for _, c := range cols {
		if err := blk.AddColumn(c.name, column.Type(c.typ)); err != nil {
			t.Fatalf("AddColumn(%s, %s): %v", c.name, c.typ, err)
		}
	}
	for _, r := range rows {
		if err := blk.Append(r...); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	buf := new(chproto.Buffer)
	if err := blk.Encode(buf, 0); err != nil {
		t.Fatalf("Encode Native block: %v", err)
	}
	return buf.Buf
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestIsZAPDSNAndParseZAPDSN(t *testing.T) {
	isolateZAPTLSEnv(t)
	dir, _, _, _ := generateTestMLDSAPKI(t, "o11y", []string{
		"datastore.hanzo.svc.cluster.local",
		"datastore.zt",
		"hanzo-pq-zap.internal",
	})
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(envZAPTLSServerName, "hanzo-pq-zap.internal")

	for _, raw := range []string{
		"zap+pq://datastore.hanzo.svc.cluster.local:9996",
		"zap://datastore.hanzo.svc.cluster.local",
		"zap+purepq://hanzo:pw@datastore.hanzo.svc.cluster.local:9996/o11y",
		"zap+pq+zt://datastore",
		"zap+pq://datastore.zt:9996",
		"datastore.hanzo.svc.cluster.local:9996",
	} {
		if !IsZAPDSN(raw) {
			t.Fatalf("IsZAPDSN(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{
		"tcp://datastore.hanzo.svc.cluster.local:9010",
		"http://datastore.hanzo.svc.cluster.local:8123",
		"tcps://datastore.hanzo.svc.cluster.local:9440",
		"localhost:9000",
	} {
		if IsZAPDSN(raw) {
			t.Fatalf("IsZAPDSN(%q) = true, want false", raw)
		}
	}

	opts, err := parseZAPDSN("zap+pq://hanzo:secret@datastore.hanzo.svc.cluster.local:9996/signoz_traces")
	if err != nil {
		t.Fatalf("parseZAPDSN: %v", err)
	}
	if opts.Addr != "datastore.hanzo.svc.cluster.local:9996" {
		t.Fatalf("Addr = %q", opts.Addr)
	}
	if opts.Auth.User != "hanzo" || opts.Auth.Password != "secret" || opts.Auth.Database != "signoz_traces" {
		t.Fatalf("Auth = %+v", opts.Auth)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.MinVersion != tls.VersionTLS13 || opts.TLSConfig.MaxVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 Pure-PQ config, got %+v", opts.TLSConfig)
	}
	if len(opts.TLSConfig.CurvePreferences) != 1 || opts.TLSConfig.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("CurvePreferences = %v, want [MLKEM1024]", opts.TLSConfig.CurvePreferences)
	}
	if opts.TLSConfig.ServerName != "hanzo-pq-zap.internal" {
		t.Fatalf("ServerName = %q, want hanzo-pq-zap.internal", opts.TLSConfig.ServerName)
	}

	// ZT service extraction.
	ztOpts, err := parseZAPDSN("zap+pq+zt://datastore/signoz_logs?server_name=datastore.zt")
	if err != nil {
		t.Fatalf("parseZAPDSN zt: %v", err)
	}
	if !ztOpts.IsZT || ztOpts.ZTService != "datastore" || ztOpts.Addr != "datastore.zt:9996" {
		t.Fatalf("ztOpts = %+v", ztOpts)
	}
	if ztOpts.TLSConfig.ServerName != "datastore.zt" {
		t.Fatalf("zt ServerName = %q, want datastore.zt", ztOpts.TLSConfig.ServerName)
	}
	// Matching CN without password keeps Auth.User empty so ZapServer uses SSLCertificateCredentials.
	if ztOpts.Auth.User != "" {
		t.Fatalf("expected empty Auth.User for cert-CN mTLS auth, got %q", ztOpts.Auth.User)
	}
}

func TestPurePQZAPFailClosed(t *testing.T) {
	isolateZAPTLSEnv(t)

	// 1. Missing certs fails closed.
	if _, err := parseZAPDSN("zap+pq://datastore.hanzo.svc.cluster.local:9996"); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired without certs, got: %v", err)
	}

	// 2. Classical P-256 cert fails closed.
	p256Dir := generateTestP256PKI(t)
	t.Setenv(zappqtls.EnvPQTLSDIR, p256Dir)
	if _, err := parseZAPDSN("zap+pq://datastore.hanzo.svc.cluster.local:9996"); !errors.Is(err, ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for P-256 cert, got: %v", err)
	}

	// 3. HANZO_ZAP_REQUIRE_PQ=true rejects plaintext :9010 / :8123 via New().
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
	ps := instrumentationtest.New().ToProviderSettings()
	for _, raw := range []string{
		"tcp://datastore.hanzo.svc.cluster.local:9010",
		"http://datastore.hanzo.svc.cluster.local:8123",
	} {
		cfg := telemetrystore.Config{
			Provider: "datastore",
			Datastore: telemetrystore.DatastoreConfig{
				DSN: raw,
			},
		}
		if _, err := New(context.Background(), ps, cfg); err == nil {
			t.Fatalf("expected HANZO_ZAP_REQUIRE_PQ=true to reject plaintext DSN %q", raw)
		}
	}

	// 4. Server offering hybrid-only X25519MLKEM768 (no pure MLKEM1024) is rejected fail-closed.
	dir, caPath, certPath, keyPath := generateTestMLDSAPKI(t, "o11y", []string{"localhost", "127.0.0.1"})
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	hybridSrvTLS, err := zappqtls.LoadServerConfig(certPath, keyPath, caPath)
	if err != nil {
		t.Fatal(err)
	}
	hybridSrvTLS.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	hybridSrv := startMockPurePQZAPServer(t, hybridSrvTLS)

	conn, err := openZAPConn("zap+pq://"+hybridSrv.ln.Addr().String(), telemetrystore.ConnectionConfig{DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("openZAPConn: %v", err)
	}
	defer conn.Close()
	if err := conn.Ping(context.Background()); err == nil {
		t.Fatal("expected pure-PQ ZAP client to reject non-MLKEM1024 server fail-closed")
	}
}

func TestPurePQZAPEndToEndBinaryNativeAndProvider(t *testing.T) {
	isolateZAPTLSEnv(t)
	dir, caPath, certPath, keyPath := generateTestMLDSAPKI(t, "o11y", []string{
		"hanzo-pq-zap.internal",
		"datastore.zt",
		"localhost",
	})
	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(envZAPTLSServerName, "hanzo-pq-zap.internal")

	srvTLS, err := zappqtls.LoadServerConfig(certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	srvTLS.CurvePreferences = []tls.CurveID{tls.MLKEM1024}

	srv := startMockPurePQZAPServer(t, srvTLS)

	// Prepare binary ClickHouse Native responses for all query types.
	now := time.Date(2026, 12, 28, 12, 34, 56, 0, time.UTC)
	block1 := encodeTestNativeBlock(t,
		[]zapColMeta{
			{name: "service", typ: "String"},
			{name: "count", typ: "UInt64"},
			{name: "latency", typ: "Float64"},
			{name: "ts", typ: "DateTime"},
			{name: "note", typ: "Nullable(String)"},
		},
		[][]any{
			{"cloud-api", uint64(42), 12.5, now, new("ok")},
		},
	)
	block2 := encodeTestNativeBlock(t,
		[]zapColMeta{
			{name: "service", typ: "String"},
			{name: "count", typ: "UInt64"},
			{name: "latency", typ: "Float64"},
			{name: "ts", typ: "DateTime"},
			{name: "note", typ: "Nullable(String)"},
		},
		[][]any{
			{"o11y-ingest", uint64(99), 3.25, now.Add(time.Minute), (*string)(nil)},
		},
	)
	describeBlock := encodeTestNativeBlock(t,
		[]zapColMeta{
			{name: "name", typ: "String"},
			{name: "type", typ: "String"},
			{name: "default_type", typ: "String"},
		},
		[][]any{
			{"trace_id", "String", ""},
			{"duration_ns", "UInt64", ""},
			{"computed_col", "String", "MATERIALIZED"},
		},
	)
	versionBlock := encodeTestNativeBlock(t,
		[]zapColMeta{
			{name: "displayName()", typ: "String"},
			{name: "version()", typ: "String"},
			{name: "revision()", typ: "UInt32"},
			{name: "timezone()", typ: "String"},
		},
		[][]any{
			{"hanzo-datastore", "26.11.23.10", uint32(54460), "UTC"},
		},
	)
	estimateBlock := encodeTestNativeBlock(t,
		[]zapColMeta{
			{name: "database", typ: "String"},
			{name: "table", typ: "String"},
			{name: "parts", typ: "UInt64"},
			{name: "rows", typ: "UInt64"},
			{name: "marks", typ: "UInt64"},
		},
		[][]any{
			{"signoz_traces", "signoz_index_v3", uint64(3), uint64(1500), uint64(8)},
		},
	)

	srv.onExec = func(sqlText, format string) ([]byte, string) {
		if format != "Native" {
			return nil, "unexpected non-Native format: " + format
		}
		if strings.Contains(sqlText, "UNKNOWN_TABLE_TRIGGER") {
			return nil, "Code: 60. DB::Exception: Table default.missing doesn't exist. (UNKNOWN_TABLE)"
		}
		return nil, ""
	}
	srv.onStream = func(sqlText, format string) ([][]byte, string) {
		if format != "Native" {
			return nil, "unexpected non-Native format: " + format
		}
		switch {
		case strings.HasPrefix(sqlText, "DESCRIBE TABLE"):
			return [][]byte{describeBlock}, ""
		case strings.Contains(sqlText, "displayName()"):
			return [][]byte{versionBlock}, ""
		case strings.HasPrefix(sqlText, "EXPLAIN ESTIMATE"):
			return [][]byte{estimateBlock}, ""
		case strings.HasPrefix(sqlText, "SELECT database, name FROM system.tables"):
			return nil, ""
		case strings.Contains(sqlText, "BAD_SYNTAX_TRIGGER"):
			return nil, "Code: 62. DB::Exception: Syntax error near BAD. (SYNTAX_ERROR)"
		case strings.Contains(sqlText, "MULTI_CHUNK_CANCEL"):
			return [][]byte{block1, block2}, ""
		default:
			return [][]byte{block1, block2}, ""
		}
	}

	var decodedInsertRows int
	var decodedTraceIDs []string
	var decodedDurations []uint64
	srv.onInsert = func(batch zapColumnarBatch) (uint64, string) {
		if batch.Format != "Native" {
			return 0, "expected Native format, got " + batch.Format
		}
		blk := &proto.Block{ServerContext: &column.ServerContext{Timezone: time.UTC}}
		r := chproto.NewReader(bufio.NewReader(strings.NewReader(string(batch.Payload))))
		if err := blk.Decode(r, 0); err != nil {
			return 0, "decode Native insert block: " + err.Error()
		}
		decodedInsertRows = blk.Rows()
		for i := range blk.Rows() {
			var tid string
			var dur uint64
			if err := blk.Columns[0].ScanRow(&tid, i); err != nil {
				return 0, err.Error()
			}
			if err := blk.Columns[1].ScanRow(&dur, i); err != nil {
				return 0, err.Error()
			}
			decodedTraceIDs = append(decodedTraceIDs, tid)
			decodedDurations = append(decodedDurations, dur)
		}
		return uint64(blk.Rows()), ""
	}

	// Open via provider.New with zap+pq:// DSN + HANZO_ZAP_REQUIRE_PQ=true!
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
	ps := instrumentationtest.New().ToProviderSettings()
	cfg := telemetrystore.Config{
		Provider: "datastore",
		Connection: telemetrystore.ConnectionConfig{
			MaxOpenConns: 4,
			MaxIdleConns: 2,
			DialTimeout:  3 * time.Second,
		},
		Datastore: telemetrystore.DatastoreConfig{
			DSN:     "zap+pq://hanzo:pq-secret@" + srv.ln.Addr().String() + "/signoz_traces",
			Cluster: "hanzo",
		},
	}
	store, err := New(context.Background(), ps, cfg)
	if err != nil {
		t.Fatalf("New(zap+pq): %v", err)
	}
	defer store.Datastore().Close()

	ctx := context.Background()

	// 1. Ping over Pure-PQ ZAP (Native binary).
	if err := store.Datastore().Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// 2. ServerVersion over binary Native.
	ver, err := store.Datastore().ServerVersion()
	if err != nil {
		t.Fatalf("ServerVersion: %v", err)
	}
	if ver.DisplayName != "hanzo-datastore" || ver.Revision != 54460 {
		t.Fatalf("ServerVersion = %+v", ver)
	}

	// 3. Query with named parameters + multi-block Native streaming + ColumnTypes.
	rows, err := store.Datastore().Query(ctx,
		"SELECT service, count, latency, ts, note FROM spans WHERE org = @org AND code = @code",
		datastore.Named("org", "hanzo"),
		datastore.Named("code", 200),
	)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	colTypes := rows.ColumnTypes()
	if len(colTypes) != 5 || colTypes[0].Name() != "service" || !colTypes[4].Nullable() {
		t.Fatalf("unexpected ColumnTypes: %+v", colTypes)
	}
	type metricRow struct {
		Service string    `ch:"service"`
		Count   uint64    `ch:"count"`
		Latency float64   `ch:"latency"`
		TS      time.Time `ch:"ts"`
		Note    *string   `ch:"note"`
	}
	var got []metricRow
	for rows.Next() {
		var r metricRow
		if err := rows.ScanStruct(&r); err != nil {
			t.Fatalf("ScanStruct: %v", err)
		}
		got = append(got, r)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if len(got) != 2 || got[0].Service != "cloud-api" || got[0].Count != 42 || got[0].Note == nil || *got[0].Note != "ok" || got[1].Service != "o11y-ingest" || got[1].Note != nil {
		t.Fatalf("unexpected scanned rows: %+v", got)
	}

	// 4. Select into slice of structs with positional ? args.
	var selected []metricRow
	if err := store.Datastore().Select(ctx, &selected, "SELECT * FROM spans WHERE service = ? AND min_count > ?", "cloud-api", 10); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(selected) != 2 || selected[0].Service != "cloud-api" {
		t.Fatalf("unexpected Select result: %+v", selected)
	}

	// 5. QueryRow with numeric $1 arg.
	var svc string
	var cnt uint64
	var lat float64
	var ts time.Time
	var note *string
	if err := store.Datastore().QueryRow(ctx, "SELECT * FROM spans WHERE id = $1", "abc").Scan(&svc, &cnt, &lat, &ts, &note); err != nil {
		t.Fatalf("QueryRow.Scan: %v", err)
	}
	if svc != "cloud-api" || cnt != 42 {
		t.Fatalf("QueryRow got (%q, %d)", svc, cnt)
	}

	// 6. Early close triggers remote QueryResultStream.cancel.
	cancelRows, err := store.Datastore().Query(ctx, "SELECT * FROM MULTI_CHUNK_CANCEL")
	if err != nil {
		t.Fatalf("Query(MULTI_CHUNK_CANCEL): %v", err)
	}
	if !cancelRows.Next() {
		t.Fatal("expected first row before early close")
	}
	_ = cancelRows.Close()
	if srv.cancels.Load() < 1 {
		t.Fatal("expected early Close() to call QueryResultStream.cancel")
	}

	// 7. PrepareBatch -> DESCRIBE TABLE -> binary Native block -> insertColumnarBatch.
	batch, err := store.Datastore().PrepareBatch(ctx, "INSERT INTO signoz_traces.spans (trace_id, duration_ns) VALUES ($1, $2)")
	if err != nil {
		t.Fatalf("PrepareBatch: %v", err)
	}
	if err := batch.Append("trace-001", uint64(12345)); err != nil {
		t.Fatalf("batch.Append: %v", err)
	}
	type spanInsert struct {
		TraceID    string `ch:"trace_id"`
		DurationNS uint64 `ch:"duration_ns"`
	}
	if err := batch.AppendStruct(&spanInsert{TraceID: "trace-002", DurationNS: 67890}); err != nil {
		t.Fatalf("batch.AppendStruct: %v", err)
	}
	if err := batch.Send(); err != nil {
		t.Fatalf("batch.Send: %v", err)
	}
	if decodedInsertRows != 2 || len(decodedTraceIDs) != 2 || decodedTraceIDs[0] != "trace-001" || decodedTraceIDs[1] != "trace-002" || decodedDurations[1] != 67890 {
		t.Fatalf("decoded Native batch mismatch: rows=%d ids=%v durs=%v", decodedInsertRows, decodedTraceIDs, decodedDurations)
	}

	// 8. AsyncInsert injects async_insert settings and runs over Native ZAP.
	if err := store.Datastore().AsyncInsert(ctx, "INSERT INTO signoz_logs.logs (body) VALUES (?)", true, "hello"); err != nil {
		t.Fatalf("AsyncInsert: %v", err)
	}

	// 9. Estimate (EXPLAIN ESTIMATE) via TelemetryStore interface.
	est, err := store.Estimate(ctx, "SELECT * FROM signoz_traces.signoz_index_v3")
	if err != nil {
		t.Fatalf("Estimate: %v", err)
	}
	if len(est) != 1 || est[0].Rows != 1500 || est[0].Parts != 3 {
		t.Fatalf("Estimate = %+v", est)
	}

	// 10. Exception code mapping through castError.
	err = store.Datastore().Exec(ctx, "SELECT * FROM UNKNOWN_TABLE_TRIGGER")
	if err == nil || !o11yerrors.Ast(err, o11yerrors.TypeNotFound) {
		t.Fatalf("expected TypeNotFound for Code 60, got: %v", err)
	}
	_, err = store.Datastore().Query(ctx, "SELECT * FROM BAD_SYNTAX_TRIGGER")
	if err == nil || !o11yerrors.Ast(err, o11yerrors.TypeInvalidInput) {
		t.Fatalf("expected TypeInvalidInput for Code 62, got: %v", err)
	}

	// 11. Verify ZT fabric dialer integration for zap+pq+zt://datastore.
	var dialedSvc string
	RegisterZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		dialedSvc = service
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.ln.Addr().String())
	})
	ztConn, err := openZAPConn("zap+pq+zt://datastore?server_name=datastore.zt", telemetrystore.ConnectionConfig{DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("openZAPConn zt: %v", err)
	}
	defer ztConn.Close()
	if err := ztConn.Ping(ctx); err != nil {
		t.Fatalf("ztConn.Ping: %v", err)
	}
	if dialedSvc != "datastore" {
		t.Fatalf("ZT dialed service = %q, want datastore", dialedSvc)
	}
}
