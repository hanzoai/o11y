// Copyright (C) 2025-2026, Hanzo Industries Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package iamauthz

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	zaphttp "zap-proto.io/http"

	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/zappqtls"
)

const (
	envIAMZAPURL       = "O11Y_IAM_ZAP_URL"
	envHanzoIAMZAPURL  = "HANZO_IAM_ZAP_URL"
	envZAPServerName   = "HANZO_ZAP_TLS_SERVER_NAME"
	defaultPQTLSBundle = "/etc/hanzo/pq-zap-tls"
	defaultZAPSNI      = "hanzo-pq-zap.internal"
)

// iamClient is a minimal client for the Hanzo IAM Casbin API.
//
// It speaks the canonical Hanzo IAM surface under /v1/iam/: batch-enforce for
// authorization decisions, and add-policy / remove-policy / get-policies for
// relationship-tuple storage. Zero gRPC, zero protobuf.
//
// Transport preference: when a Pure-PQ ZAP endpoint is configured (via
// O11Y_IAM_ZAP_URL, HANZO_IAM_ZAP_URL, IAMConfig.ZAPEndpoint, or a zap+pq:// /
// zap+purepq:// / zap:// / zap+unix:// IAMConfig.URL), requests ride binary
// ZAP-HTTP (zap-proto.io/http) over Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204
// ML-DSA via pkg/zappqtls) instead of plaintext HTTP/JSON BasicAuth.
//
// A relationship tuple (User, Relation, Object) maps directly onto a Casbin
// request/policy triple (sub, obj, act) = (User, Object, Relation).
type iamClient struct {
	endpoint     string // HTTP base URL fallback, e.g. https://iam.hanzo.ai (no trailing slash)
	enforcerID   string // IAM enforcer id in "owner/name" form
	clientID     string
	clientSecret string
	httpc        *http.Client

	// Pure-PQ ZAP transport fields (preferred when zapAddr != "").
	zapAddr       string
	zapNet        string // "tcp" or "unix"
	zapRequirePQ  bool
	zapServerName string
	zapTLS        *tls.Config // optional explicit Pure-PQ TLS config (tests / custom wiring)

	zapMu       sync.Mutex
	zapInitDone bool
	zapTr       *zaphttp.Transport
	zapInitErr  error
}

// newIAMClient builds the client from config plus secret credentials pulled from
// the environment (O11Y_IAM_CLIENT_ID / O11Y_IAM_CLIENT_SECRET) so that secrets
// never live in config files. Pure-PQ ZAP endpoints (O11Y_IAM_ZAP_URL,
// HANZO_IAM_ZAP_URL, config.ZAPEndpoint, or zap*:// config.URL) are preferred
// over plaintext HTTP/JSON.
func newIAMClient(config authz.IAMConfig) *iamClient {
	enforcerID := config.EnforcerID
	if enforcerID == "" {
		enforcerID = "hanzo/o11y"
	}

	c := &iamClient{
		endpoint:      strings.TrimRight(config.URL, "/"),
		enforcerID:    enforcerID,
		clientID:      os.Getenv("O11Y_IAM_CLIENT_ID"),
		clientSecret:  os.Getenv("O11Y_IAM_CLIENT_SECRET"),
		httpc:         &http.Client{Timeout: 10 * time.Second},
		zapServerName: strings.TrimSpace(os.Getenv(envZAPServerName)),
	}
	if c.endpoint == "" {
		c.endpoint = "https://iam.hanzo.ai"
	}

	zapRaw := firstNonEmptyIAM(
		os.Getenv(envIAMZAPURL),
		os.Getenv(envHanzoIAMZAPURL),
		config.ZAPEndpoint,
	)
	if zapRaw == "" && isZAPScheme(config.URL) {
		zapRaw = config.URL
	}
	if zapRaw != "" {
		c.configureZAP(zapRaw)
	}
	return c
}

func (c *iamClient) configureZAP(raw string) {
	network, addr, requirePQ, err := parseIAMZAPEndpoint(raw)
	if err != nil {
		c.zapInitDone = true
		c.zapInitErr = err
		c.zapAddr = raw
		return
	}
	c.zapNet = network
	c.zapAddr = addr
	c.zapRequirePQ = requirePQ
}

func isZAPScheme(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "zap+pq://") ||
		strings.HasPrefix(low, "zap+purepq://") ||
		strings.HasPrefix(low, "zap+unix://") ||
		strings.HasPrefix(low, "zap://")
}

func parseIAMZAPEndpoint(raw string) (network, addr string, requirePQ bool, err error) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	envRequirePQ := envBoolIAM(zappqtls.EnvZAPRequirePQ)

	switch {
	case strings.HasPrefix(low, "zap+purepq://"):
		addr = strings.TrimRight(strings.TrimSpace(s[len("zap+purepq://"):]), "/")
		network, requirePQ = "tcp", true
	case strings.HasPrefix(low, "zap+pq://"):
		addr = strings.TrimRight(strings.TrimSpace(s[len("zap+pq://"):]), "/")
		network, requirePQ = "tcp", true
	case strings.HasPrefix(low, "zap+unix://"):
		addr = strings.TrimSpace(s[len("zap+unix://"):])
		network, requirePQ = "unix", false
	case strings.HasPrefix(low, "zap://"):
		addr = strings.TrimRight(strings.TrimSpace(s[len("zap://"):]), "/")
		if strings.HasPrefix(addr, "/") {
			network, requirePQ = "unix", false
		} else {
			network = "tcp"
			if envRequirePQ {
				return "", "", true, fmt.Errorf("iam: plain zap:// %q forbidden when %s=true; use zap+pq://", raw, zappqtls.EnvZAPRequirePQ)
			}
			requirePQ = false
		}
	default:
		// Bare host:port or unix path provided via explicit ZAP endpoint setting:
		// default TCP dials to Pure-PQ mTLS 1.3.
		if strings.HasPrefix(s, "/") {
			network, addr, requirePQ = "unix", s, false
		} else {
			network, addr, requirePQ = "tcp", strings.TrimRight(s, "/"), true
		}
	}

	if addr == "" {
		return "", "", requirePQ, fmt.Errorf("iam: empty ZAP endpoint %q", raw)
	}
	if network == "tcp" {
		if idx := strings.IndexByte(addr, '/'); idx >= 0 {
			addr = addr[:idx]
		}
	}
	return network, addr, requirePQ, nil
}

func (c *iamClient) resolveZAPTLS() (*tls.Config, error) {
	if c.zapNet == "unix" {
		return nil, nil
	}
	if c.zapTLS != nil {
		cfg := c.zapTLS.Clone()
		cfg.MinVersion = tls.VersionTLS13
		cfg.MaxVersion = tls.VersionTLS13
		cfg.SessionTicketsDisabled = true
		cfg.CurvePreferences = append([]tls.CurveID(nil), zappqtls.PQCurves...)
		cfg.VerifyConnection = zappqtls.VerifyPQConnection
		if len(cfg.Certificates) == 0 {
			return nil, errors.New("iam: Pure-PQ ZAP mTLS requires an ML-DSA client certificate")
		}
		for _, cert := range cfg.Certificates {
			if err := zappqtls.ValidateMLDSACertificate(cert); err != nil {
				return nil, fmt.Errorf("iam: %w", err)
			}
		}
		return cfg, nil
	}

	caPath, certPath, keyPath, configured := zappqtls.ResolveEnvPaths("", "", "")
	if !configured {
		if hasDefaultPQTLSBundle(defaultPQTLSBundle) {
			caPath = filepath.Join(defaultPQTLSBundle, "ca.crt")
			certPath = filepath.Join(defaultPQTLSBundle, "tls.crt")
			keyPath = filepath.Join(defaultPQTLSBundle, "tls.key")
			configured = true
		}
	}
	if configured {
		serverName := c.zapServerName
		if serverName == "" {
			serverName = defaultZAPSNI
		}
		return zappqtls.LoadClientConfig(caPath, certPath, keyPath, serverName)
	}
	if c.zapRequirePQ || envBoolIAM(zappqtls.EnvZAPRequirePQ) {
		return nil, fmt.Errorf("iam: Pure-PQ ZAP mTLS bundle required for %s (set %s or %s/%s/%s)",
			c.zapAddr, zappqtls.EnvPQTLSDIR, zappqtls.EnvZAPTLSCA, zappqtls.EnvZAPTLSCert, zappqtls.EnvZAPTLSKey)
	}
	return nil, nil
}

func hasDefaultPQTLSBundle(dir string) bool {
	for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func (c *iamClient) ensureZAPTransport() (*zaphttp.Transport, error) {
	c.zapMu.Lock()
	defer c.zapMu.Unlock()

	if c.zapInitDone {
		return c.zapTr, c.zapInitErr
	}
	c.zapInitDone = true

	tlsCfg, err := c.resolveZAPTLS()
	if err != nil {
		c.zapInitErr = err
		return nil, err
	}

	tr := zaphttp.Dial(c.zapNet, c.zapAddr)
	tr.SetDialTimeout(5 * time.Second)
	tr.SetReadTimeout(10 * time.Second)
	if tlsCfg != nil {
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: 5 * time.Second},
			Config:    tlsCfg,
		}
		tr.SetDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		})
	}
	c.zapTr = tr
	return tr, nil
}

func (c *iamClient) close() {
	c.zapMu.Lock()
	tr := c.zapTr
	c.zapMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

// authzRule mirrors Hanzo IAM's Casbin policy row (util.AuthzRule).
type authzRule struct {
	Ptype string `json:"ptype"`
	V0    string `json:"v0"`
	V1    string `json:"v1"`
	V2    string `json:"v2"`
	V3    string `json:"v3"`
	V4    string `json:"v4"`
	V5    string `json:"v5"`
}

// tupleKey converts a stored policy row back into an o11y tuple.
func (r authzRule) tupleKey() *authtypes.TupleKey {
	return &authtypes.TupleKey{User: r.V0, Object: r.V1, Relation: r.V2}
}

// ruleFromTuple maps an o11y tuple onto a Casbin "p" policy row.
func ruleFromTuple(t *authtypes.TupleKey) authzRule {
	return authzRule{Ptype: "p", V0: t.GetUser(), V1: t.GetObject(), V2: t.GetRelation()}
}

// request builds the Casbin request triple (sub, obj, act) for a tuple.
func requestFromTuple(t *authtypes.TupleKey) []string {
	return []string{t.GetUser(), t.GetObject(), t.GetRelation()}
}

// iamResponse is the Hanzo IAM response envelope.
type iamResponse struct {
	Status string          `json:"status"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
}

// post issues an authenticated POST to {endpoint}/v1/iam/{action} with the given
// query and JSON body, and returns the decoded response envelope.
func (c *iamClient) post(ctx context.Context, action string, query url.Values, body any) (*iamResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, action, query, payload)
}

// get issues an authenticated GET to {endpoint}/v1/iam/{action}.
func (c *iamClient) get(ctx context.Context, action string, query url.Values) (*iamResponse, error) {
	return c.do(ctx, http.MethodGet, action, query, nil)
}

func (c *iamClient) do(ctx context.Context, method, action string, query url.Values, payload []byte) (*iamResponse, error) {
	if c.zapAddr != "" {
		return c.doZAP(ctx, method, action, query, payload)
	}
	return c.doHTTP(ctx, method, action, query, payload)
}

func (c *iamClient) doZAP(ctx context.Context, method, action string, query url.Values, payload []byte) (*iamResponse, error) {
	tr, err := c.ensureZAPTransport()
	if err != nil {
		return nil, err
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	host := c.zapAddr
	if c.zapNet == "unix" {
		host = "iam.internal"
	}
	rawURI := fmt.Sprintf("http://%s/v1/iam/%s", host, action)
	if encoded := query.Encode(); encoded != "" {
		rawURI += "?" + encoded
	}
	req.SetRequestURI(rawURI)
	req.Header.SetMethod(method)
	req.Header.SetContentType("application/json")
	if len(payload) > 0 {
		req.SetBodyRaw(payload)
	}
	if c.clientID != "" || c.clientSecret != "" {
		token := base64.StdEncoding.EncodeToString([]byte(c.clientID + ":" + c.clientSecret))
		req.Header.Set("Authorization", "Basic "+token)
	}

	if err := tr.DoContext(ctx, req, resp); err != nil {
		return nil, fmt.Errorf("iam zap %s: %w", action, err)
	}

	var envelope iamResponse
	if err := json.Unmarshal(resp.Body(), &envelope); err != nil {
		return nil, fmt.Errorf("iam: decode response from %s (status %d): %w", action, resp.StatusCode(), err)
	}
	if envelope.Status != "ok" {
		return nil, fmt.Errorf("iam: %s returned status %q: %s", action, envelope.Status, envelope.Msg)
	}
	return &envelope, nil
}

func (c *iamClient) doHTTP(ctx context.Context, method, action string, query url.Values, payload []byte) (*iamResponse, error) {
	u := fmt.Sprintf("%s/v1/iam/%s", c.endpoint, action)
	if encoded := query.Encode(); encoded != "" {
		u += "?" + encoded
	}

	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.clientID != "" || c.clientSecret != "" {
		req.SetBasicAuth(c.clientID, c.clientSecret)
	}

	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var envelope iamResponse
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("iam: decode response from %s: %w", action, err)
	}
	if envelope.Status != "ok" {
		return nil, fmt.Errorf("iam: %s returned status %q: %s", action, envelope.Status, envelope.Msg)
	}

	return &envelope, nil
}

// batchEnforce evaluates many Casbin requests, returning one allow-decision per
// request in the same order. The enforcerId-scoped batch endpoint nests the
// per-request results one level deep: data = [[r0, r1, ...]].
func (c *iamClient) batchEnforce(ctx context.Context, requests [][]string) ([]bool, error) {
	if len(requests) == 0 {
		return nil, nil
	}

	resp, err := c.post(ctx, "batch-enforce", url.Values{"enforcerId": {c.enforcerID}}, requests)
	if err != nil {
		return nil, err
	}

	var nested [][]bool
	if err := json.Unmarshal(resp.Data, &nested); err != nil {
		return nil, fmt.Errorf("iam: decode batch-enforce data: %w", err)
	}
	if len(nested) == 0 {
		return make([]bool, len(requests)), nil
	}

	return nested[0], nil
}

// addPolicy stores a relationship tuple as a Casbin "p" policy. Idempotent:
// IAM returns affected=false (not an error) when the policy already exists.
func (c *iamClient) addPolicy(ctx context.Context, t *authtypes.TupleKey) error {
	_, err := c.post(ctx, "add-policy", url.Values{"id": {c.enforcerID}}, ruleFromTuple(t))
	return err
}

// removePolicy deletes a relationship tuple. Idempotent: removing a missing
// policy is a no-op (affected=false).
func (c *iamClient) removePolicy(ctx context.Context, t *authtypes.TupleKey) error {
	_, err := c.post(ctx, "remove-policy", url.Values{"id": {c.enforcerID}}, ruleFromTuple(t))
	return err
}

// getPolicies returns every stored "p" policy for o11y's enforcer as tuples.
func (c *iamClient) getPolicies(ctx context.Context) ([]*authtypes.TupleKey, error) {
	resp, err := c.get(ctx, "get-policies", url.Values{"id": {c.enforcerID}})
	if err != nil {
		return nil, err
	}

	var rules []authzRule
	if err := json.Unmarshal(resp.Data, &rules); err != nil {
		return nil, fmt.Errorf("iam: decode get-policies data: %w", err)
	}

	tuples := make([]*authtypes.TupleKey, 0, len(rules))
	for _, rule := range rules {
		if rule.Ptype != "" && rule.Ptype != "p" {
			continue
		}
		tuples = append(tuples, rule.tupleKey())
	}
	return tuples, nil
}

func firstNonEmptyIAM(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func envBoolIAM(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
