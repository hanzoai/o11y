// Copyright (C) 2025-2026, Hanzo Industries Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package iamauthz

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	zaphttp "zap-proto.io/http"

	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/zappqtls"
)

func generateTestMLDSAPKI(t *testing.T) (dir, caPath, certPath, keyPath string) {
	t.Helper()
	dir = t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Test Pure-PQ ML-DSA-65 CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "hanzo-pq-zap.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", "hanzo-pq-zap.internal"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}

	caPath = filepath.Join(dir, "ca.crt")
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, caPath, certPath, keyPath
}

func startPurePQZAPServer(t *testing.T, serverTLS *tls.Config, handler fasthttp.RequestHandler) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	srv := &zaphttp.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return ln.Addr().String()
}

func TestIAMClientPurePQZAPPreferredOverHTTP(t *testing.T) {
	dir, caPath, certPath, keyPath := generateTestMLDSAPKI(t)
	serverTLS, err := zappqtls.LoadServerConfig(certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}

	var zapHits atomic.Int32
	var gotAuthHeader atomic.Value
	addr := startPurePQZAPServer(t, serverTLS, func(ctx *fasthttp.RequestCtx) {
		zapHits.Add(1)
		gotAuthHeader.Store(string(ctx.Request.Header.Peek("Authorization")))

		switch string(ctx.Path()) {
		case "/v1/iam/batch-enforce":
			var reqs [][]string
			if err := json.Unmarshal(ctx.PostBody(), &reqs); err != nil {
				ctx.SetStatusCode(fasthttp.StatusBadRequest)
				return
			}
			out, _ := json.Marshal(map[string]any{"status": "ok", "data": [][]bool{{true}}})
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetBody(out)
		case "/v1/iam/add-policy", "/v1/iam/remove-policy":
			out, _ := json.Marshal(map[string]any{"status": "ok", "data": true})
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetBody(out)
		case "/v1/iam/get-policies":
			out, _ := json.Marshal(map[string]any{
				"status": "ok",
				"data": []authzRule{
					{Ptype: "p", V0: "user:alice", V1: "dashboard:1", V2: "read"},
				},
			})
			ctx.SetStatusCode(fasthttp.StatusOK)
			ctx.SetBody(out)
		default:
			ctx.SetStatusCode(fasthttp.StatusNotFound)
		}
	})

	t.Setenv(zappqtls.EnvPQTLSDIR, dir)
	t.Setenv(envIAMZAPURL, "")
	t.Setenv(envHanzoIAMZAPURL, "")
	t.Setenv("O11Y_IAM_CLIENT_ID", "")
	t.Setenv("O11Y_IAM_CLIENT_SECRET", "")

	// Plaintext URL points to an unreachable address; ZAPEndpoint must be preferred.
	cli := newIAMClient(authz.IAMConfig{
		URL:         "http://127.0.0.1:1",
		ZAPEndpoint: "zap+pq://" + addr,
		EnforcerID:  "hanzo/o11y",
	})
	defer cli.close()

	p := &provider{iam: cli}
	ctx := context.Background()

	resp, err := p.BatchCheck(ctx, map[string]*authtypes.TupleKey{
		"txn-1": {User: "user:alice", Relation: "read", Object: "dashboard:1"},
	})
	if err != nil {
		t.Fatalf("BatchCheck over zap+pq://: %v", err)
	}
	if !resp["txn-1"].Authorized {
		t.Fatalf("txn-1 Authorized = false, want true")
	}
	if got := gotAuthHeader.Load(); got != "" {
		t.Fatalf("unexpected BasicAuth header on mTLS ZAP request: %q", got)
	}

	if err := p.Write(ctx, []*authtypes.TupleKey{
		{User: "user:alice", Relation: "read", Object: "dashboard:1"},
	}, []*authtypes.TupleKey{
		{User: "user:bob", Relation: "read", Object: "dashboard:2"},
	}); err != nil {
		t.Fatalf("Write over zap+pq://: %v", err)
	}

	tuples, err := p.ReadTuples(ctx, &authtypes.ReadRequestTupleKey{User: "user:alice"})
	if err != nil {
		t.Fatalf("ReadTuples over zap+pq://: %v", err)
	}
	if len(tuples) != 1 || tuples[0].Object != "dashboard:1" {
		t.Fatalf("tuples = %+v, want [dashboard:1]", tuples)
	}
	if zapHits.Load() != 4 {
		t.Fatalf("zapHits = %d, want 4", zapHits.Load())
	}
}

func TestIAMClientPurePQZAPFailsClosedWithoutBundle(t *testing.T) {
	t.Setenv(zappqtls.EnvPQTLSDIR, "")
	t.Setenv(zappqtls.EnvZAPTLSCA, "")
	t.Setenv(zappqtls.EnvZAPTLSCert, "")
	t.Setenv(zappqtls.EnvZAPTLSKey, "")
	t.Setenv(envIAMZAPURL, "zap+pq://127.0.0.1:9653")

	cli := newIAMClient(authz.IAMConfig{URL: "https://iam.hanzo.ai"})
	defer cli.close()

	// Only assert fail-closed when the host does not happen to have a live
	// /etc/hanzo/pq-zap-tls bundle mounted.
	if hasDefaultPQTLSBundle(defaultPQTLSBundle) {
		t.Skip("host has /etc/hanzo/pq-zap-tls mounted")
	}
	_, err := cli.batchEnforce(context.Background(), [][]string{{"u", "o", "r"}})
	if err == nil || !strings.Contains(err.Error(), "Pure-PQ ZAP mTLS bundle required") {
		t.Fatalf("expected fail-closed Pure-PQ error, got %v", err)
	}
}

func TestIAMClientRejectsPlainZAPWhenRequirePQ(t *testing.T) {
	t.Setenv(zappqtls.EnvZAPRequirePQ, "true")
	t.Setenv(envIAMZAPURL, "zap://127.0.0.1:9653")

	cli := newIAMClient(authz.IAMConfig{})
	defer cli.close()

	_, err := cli.batchEnforce(context.Background(), [][]string{{"u", "o", "r"}})
	if err == nil || !strings.Contains(err.Error(), "plain zap://") {
		t.Fatalf("expected plain zap:// rejection, got %v", err)
	}
}
