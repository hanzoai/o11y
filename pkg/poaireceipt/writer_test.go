// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package poaireceipt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"hanzo.ai/o11y/pkg/telemetryplane"
)

const sampleModelHash = "a3f5c8d9e1b204765890abcdef1234567890abcdef1234567890abcdef123456"

type memSink struct {
	receipts    []ComputeReceiptRow
	commitments []EpochCommitmentRow
	settlements []SettlementRow
}

func (m *memSink) WriteReceipt(_ context.Context, r ComputeReceiptRow) error {
	m.receipts = append(m.receipts, r)
	return nil
}
func (m *memSink) WriteCommitment(_ context.Context, c EpochCommitmentRow) error {
	m.commitments = append(m.commitments, c)
	return nil
}
func (m *memSink) WriteSettlement(_ context.Context, s SettlementRow) error {
	m.settlements = append(m.settlements, s)
	return nil
}

func TestDDLTargetsUnifiedEventPlane(t *testing.T) {
	if DBName != telemetryplane.DBName {
		t.Fatalf("DBName=%q want %q", DBName, telemetryplane.DBName)
	}
	ddls := DDL()
	if len(ddls) != 3 {
		t.Fatalf("expected 3 DDL statements, got %d", len(ddls))
	}
	for i, stmt := range ddls {
		if !strings.Contains(stmt, DBName+".") || !strings.Contains(stmt, "ReplacingMergeTree") {
			t.Fatalf("ddl[%d] missing event plane or ReplacingMergeTree: %s", i, stmt)
		}
	}
}

func TestSignVerifyAndIngestHandler(t *testing.T) {
	pk, sk, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := pk.MarshalBinary()
	nid := deriveNodeID(pub)
	nodes := map[string]string{nid: base64.StdEncoding.EncodeToString(pub)}
	models := map[string]string{"zen-7b": sampleModelHash}

	now := time.Now().Unix()
	rcpt := ComputeReceipt{
		Network:      "devnet",
		WorkloadID:   "wk-o11y-1",
		Model:        "zen-7b",
		ModelHash:    sampleModelHash,
		InputTokens:  256,
		OutputTokens: 128,
		ComputeMs:    840,
		Epoch:        0,
		IssuedAtUnix: now,
		Nonce:        "n-o11y-1",
	}
	if err := Sign(sk, pk, &rcpt); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if rcpt.Version != ReceiptVersion {
		t.Fatalf("Version=%d want %d", rcpt.Version, ReceiptVersion)
	}
	if err := Verify(&rcpt, "devnet", now+5, 3600, nodes, models); err != nil {
		t.Fatalf("Verify valid receipt failed: %v", err)
	}

	// Negative: non-v1 version rejected.
	badVer := rcpt
	badVer.Version = 2
	if err := Verify(&badVer, "devnet", now+5, 3600, nodes, models); !errors.Is(err, ErrBadSchema) {
		t.Fatalf("bad version: got %v want ErrBadSchema", err)
	}

	// Negative: tampered receipt rejected.
	tampered := rcpt
	tampered.OutputTokens++
	if err := Verify(&tampered, "devnet", now+5, 3600, nodes, models); !errors.Is(err, ErrTampered) {
		t.Fatalf("tampered: got %v want ErrTampered", err)
	}

	// Negative: unauthorized node rejected.
	unkPK, unkSK, _ := mldsa65.GenerateKey(rand.Reader)
	unkRcpt := rcpt
	if err := Sign(unkSK, unkPK, &unkRcpt); err != nil {
		t.Fatal(err)
	}
	if err := Verify(&unkRcpt, "devnet", now+5, 3600, nodes, models); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("unknown node: got %v want ErrUnknownNode", err)
	}

	// Negative: unapproved model rejected.
	badModel := rcpt
	badModel.Model = "rogue-model"
	if err := Sign(sk, pk, &badModel); err != nil {
		t.Fatal(err)
	}
	if err := Verify(&badModel, "devnet", now+5, 3600, nodes, models); !errors.Is(err, ErrUnapprovedModel) {
		t.Fatalf("unapproved model: got %v want ErrUnapprovedModel", err)
	}

	// HTTP ingest handler accepts valid verified receipt, commitment, and settlement,
	// and rejects a tampered receipt claiming Verified=true with 422.
	sink := &memSink{}
	h := IngestHandler(sink, "devnet", nodes, models)

	post := func(table string, row any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"table": table, "row": row})
		req := httptest.NewRequest(http.MethodPost, "/v1/o11y/poai/ingest", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if res := post(DBName+"."+TableComputeReceipt, ComputeReceiptRow{
		IngestedAtUnix: now, Network: "devnet", Epoch: 0, ClaimID: "0x" + strings.Repeat("11", 32),
		Verified: true, Receipt: rcpt, Requests: 1, PaidMicroUSD: 20_000,
	}); res.Code != http.StatusAccepted {
		t.Fatalf("valid receipt ingest: status=%d body=%s", res.Code, res.Body.String())
	}

	if res := post(DBName+"."+TableComputeReceipt, ComputeReceiptRow{
		IngestedAtUnix: now, Network: "devnet", Epoch: 0, Verified: true, Receipt: tampered,
	}); res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("tampered receipt marked verified must be 422, got %d", res.Code)
	}

	if res := post(DBName+"."+TableEpochCommitment, EpochCommitmentRow{
		Network: "devnet", Era: 0, Epoch: 0, DestChain: 36964,
		MerkleRoot: "0x" + strings.Repeat("aa", 32), ReceiptCount: 1,
	}); res.Code != http.StatusAccepted {
		t.Fatalf("commitment ingest: status=%d body=%s", res.Code, res.Body.String())
	}

	if res := post(DBName+"."+TableSettlement, SettlementRow{
		Network: "devnet", Epoch: 0, Seq: 1, ClaimID: "0x" + strings.Repeat("11", 32),
		Tx: "0x" + strings.Repeat("bb", 32), Block: 42,
	}); res.Code != http.StatusAccepted {
		t.Fatalf("settlement ingest: status=%d body=%s", res.Code, res.Body.String())
	}

	if len(sink.receipts) != 1 || len(sink.commitments) != 1 || len(sink.settlements) != 1 {
		t.Fatalf("unexpected sink counts: %d/%d/%d", len(sink.receipts), len(sink.commitments), len(sink.settlements))
	}
}
