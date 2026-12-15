// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Package poaireceipt owns the Hanzo O11y Datastore schema, independent
// FIPS 204 ML-DSA-65 verification, and native write path for Proof-of-AI
// compute receipts, epoch Merkle commitments, and on-chain settlements
// (HIP-0001, HIP-0005, HIP-0096, HIP-0901, HIP-1240).
//
// All tables live on the unified telemetry plane (telemetryplane.DBName == "event")
// as ReplacingMergeTree tables keyed by their deterministic claim/receipt IDs so
// ingestion is structurally idempotent.
package poaireceipt

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"hanzo.ai/o11y/pkg/telemetryplane"
)

// DBName is the unified telemetry plane database.
const DBName = telemetryplane.DBName

// Table names on the unified event plane.
const (
	TableComputeReceipt  = "compute_receipt"
	TableEpochCommitment = "poai_epoch_commitment"
	TableSettlement      = "poai_settlement"
)

const (
	ReceiptVersionV2      uint32 = 2
	SigAlgMLDSA65                = "ml-dsa-65"
	domainReceiptV2Prefix        = "hanzo-receipt-v2:"
	maxFutureSkewSec             = 60
)

var (
	ErrBadSchema         = errors.New("poaireceipt: invalid schema")
	ErrWrongNetwork      = errors.New("poaireceipt: network mismatch")
	ErrTampered          = errors.New("poaireceipt: payload digest mismatch")
	ErrInvalidSignature  = errors.New("poaireceipt: invalid ml-dsa-65 signature")
	ErrUnknownNode       = errors.New("poaireceipt: unauthorized node identity")
	ErrUnapprovedModel   = errors.New("poaireceipt: unapproved model")
	ErrModelHashMismatch = errors.New("poaireceipt: model hash mismatch")
	ErrStaleReceipt      = errors.New("poaireceipt: stale receipt")
	ErrFutureReceipt     = errors.New("poaireceipt: future receipt")
)

// ComputeReceipt is the canonical protocol-versioned v2 ML-DSA-65 compute
// receipt wire format shared with hanzoai/node attestor.
type ComputeReceipt struct {
	Version       uint32 `json:"version"`
	SigAlg        string `json:"sig_alg"`
	ReceiptID     string `json:"receipt_id"`
	NodeID        string `json:"node_id"`
	PublicKeyB64  string `json:"public_key_b64"`
	Network       string `json:"network"`
	WorkloadID    string `json:"workload_id"`
	Model         string `json:"model"`
	ModelHash     string `json:"model_hash"`
	InputTokens   uint64 `json:"input_tokens"`
	OutputTokens  uint64 `json:"output_tokens"`
	ComputeMs     uint64 `json:"compute_ms"`
	Epoch         uint32 `json:"epoch"`
	IssuedAtUnix  int64  `json:"issued_at_unix"`
	Nonce         string `json:"nonce"`
	PayloadSHA256 string `json:"payload_sha256"`
	SignatureB64  string `json:"signature_b64"`
}

// ComputeReceiptRow is one row stored in event.compute_receipt.
type ComputeReceiptRow struct {
	IngestedAtUnix  int64          `json:"ingested_at_unix"`
	Network         string         `json:"network"`
	Epoch           uint32         `json:"epoch"`
	ClaimID         string         `json:"claim_id"`
	ReceiptLeaf     string         `json:"receipt_leaf"`
	Verified        bool           `json:"verified"`
	RejectionReason string         `json:"rejection_reason,omitempty"`
	User            string         `json:"user"`
	Provider        string         `json:"provider"`
	Requests        uint32         `json:"requests"`
	PaidMicroUSD    uint64         `json:"paid_usd_micros"`
	Receipt         ComputeReceipt `json:"receipt"`
}

// EpochCommitmentRow is one auditable epoch Merkle commitment row stored in
// event.poai_epoch_commitment.
type EpochCommitmentRow struct {
	Network           string `json:"network,omitempty"`
	Era               uint32 `json:"era"`
	Epoch             uint32 `json:"epoch"`
	DestChain         uint64 `json:"dest_chain"`
	MerkleRoot        string `json:"merkle_root"`
	RecordsRoot       string `json:"records_root"`
	ReceiptCount      int    `json:"receipt_count"`
	TotalRequests     uint64 `json:"total_requests"`
	TotalWork         uint64 `json:"total_work"`
	TotalInputTokens  uint64 `json:"total_input_tokens"`
	TotalOutputTokens uint64 `json:"total_output_tokens"`
	TotalComputeMs    uint64 `json:"total_compute_ms"`
	TotalGrossWei     string `json:"total_gross_wei"`
	TotalFeeWei       string `json:"total_fee_wei"`
	EpochBudgetWei    string `json:"epoch_budget_wei"`
	ClosedAtUnix      uint64 `json:"closed_at_unix"`
}

// SettlementRow is one on-chain PoAI settlement receipt stored in
// event.poai_settlement.
type SettlementRow struct {
	Network  string `json:"network,omitempty"`
	Epoch    uint32 `json:"epoch"`
	Seq      uint64 `json:"seq"`
	ClaimID  string `json:"claim_id"`
	User     string `json:"user"`
	Provider string `json:"provider"`
	Gross    string `json:"gross_wei"`
	Fee      string `json:"fee_wei"`
	Tx       string `json:"tx"`
	Block    uint64 `json:"block"`
}

func (r *ComputeReceipt) preimageV2() string {
	return strings.Join([]string{
		"hanzo-receipt-v2",
		r.SigAlg,
		r.NodeID,
		r.Network,
		r.WorkloadID,
		r.Model,
		strings.ToLower(strings.TrimPrefix(r.ModelHash, "0x")),
		strconv.FormatUint(r.InputTokens, 10),
		strconv.FormatUint(r.OutputTokens, 10),
		strconv.FormatUint(r.ComputeMs, 10),
		strconv.FormatUint(uint64(r.Epoch), 10),
		strconv.FormatInt(r.IssuedAtUnix, 10),
		r.Nonce,
	}, "\n")
}

func deriveNodeID(pub []byte) string {
	d := sha256.Sum256(pub)
	return "node-" + hex.EncodeToString(d[:8])
}

// SignV2 signs a ComputeReceipt with FIPS 204 ML-DSA-65, populating Version,
// SigAlg, NodeID, PublicKeyB64, PayloadSHA256, ReceiptID, and SignatureB64.
func SignV2(sk *mldsa65.PrivateKey, pk *mldsa65.PublicKey, r *ComputeReceipt) error {
	if sk == nil || pk == nil || r == nil {
		return fmt.Errorf("%w: nil key or receipt", ErrBadSchema)
	}
	pub, err := pk.MarshalBinary()
	if err != nil {
		return err
	}
	hashClean, err := normalizeHash32(r.ModelHash)
	if err != nil {
		return fmt.Errorf("%w: model_hash: %v", ErrBadSchema, err)
	}
	r.Version = ReceiptVersionV2
	r.SigAlg = SigAlgMLDSA65
	r.ModelHash = hashClean
	r.PublicKeyB64 = base64.StdEncoding.EncodeToString(pub)
	r.NodeID = deriveNodeID(pub)
	if err := validateSchema(r); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(r.preimageV2()))
	r.PayloadSHA256 = hex.EncodeToString(sum[:])
	r.ReceiptID = "rcpt-" + r.PayloadSHA256[:16]
	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(sk, []byte(domainReceiptV2Prefix+r.PayloadSHA256), nil, false, sig); err != nil {
		return err
	}
	r.SignatureB64 = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// VerifyV2 independently verifies a v2 ML-DSA-65 compute receipt before O11y
// marks it verified. allowedNodes maps node_id -> base64 ML-DSA-65 public key
// (when non-nil, fail-closed); approvedModels maps model -> 64-hex digest (when
// non-nil, fail-closed).
func VerifyV2(
	r *ComputeReceipt,
	network string,
	nowUnix int64,
	maxAgeSec int64,
	allowedNodes map[string]string,
	approvedModels map[string]string,
) error {
	if r == nil {
		return ErrBadSchema
	}
	if r.Version != ReceiptVersionV2 || r.SigAlg != SigAlgMLDSA65 {
		return fmt.Errorf("%w: require version=2 sig_alg=%q", ErrBadSchema, SigAlgMLDSA65)
	}
	if network != "" && r.Network != network {
		return ErrWrongNetwork
	}
	if err := validateSchema(r); err != nil {
		return err
	}
	pub, err := base64.StdEncoding.DecodeString(r.PublicKeyB64)
	if err != nil || len(pub) != mldsa65.PublicKeySize {
		return fmt.Errorf("%w: bad ml-dsa-65 public key", ErrBadSchema)
	}
	if deriveNodeID(pub) != r.NodeID {
		return ErrTampered
	}
	if allowedNodes != nil {
		wantPub, ok := allowedNodes[r.NodeID]
		if !ok || wantPub != r.PublicKeyB64 {
			return ErrUnknownNode
		}
	}
	if approvedModels != nil {
		wantHash, ok := approvedModels[r.Model]
		if !ok {
			return ErrUnapprovedModel
		}
		normWant, err := normalizeHash32(wantHash)
		normGot, err2 := normalizeHash32(r.ModelHash)
		if err != nil || err2 != nil || normWant != normGot {
			return ErrModelHashMismatch
		}
	}
	sum := sha256.Sum256([]byte(r.preimageV2()))
	if hex.EncodeToString(sum[:]) != r.PayloadSHA256 || "rcpt-"+r.PayloadSHA256[:16] != r.ReceiptID {
		return ErrTampered
	}
	sig, err := base64.StdEncoding.DecodeString(r.SignatureB64)
	if err != nil || len(sig) != mldsa65.SignatureSize {
		return ErrInvalidSignature
	}
	var pk mldsa65.PublicKey
	if err := pk.UnmarshalBinary(pub); err != nil {
		return ErrBadSchema
	}
	if !mldsa65.Verify(&pk, []byte(domainReceiptV2Prefix+r.PayloadSHA256), nil, sig) {
		return ErrInvalidSignature
	}
	if nowUnix > 0 {
		if r.IssuedAtUnix > nowUnix+maxFutureSkewSec {
			return ErrFutureReceipt
		}
		if maxAgeSec > 0 && nowUnix-r.IssuedAtUnix > maxAgeSec {
			return ErrStaleReceipt
		}
	}
	return nil
}

func validateSchema(r *ComputeReceipt) error {
	if r.WorkloadID == "" || len(r.WorkloadID) > 128 {
		return fmt.Errorf("%w: workload_id", ErrBadSchema)
	}
	if strings.TrimSpace(r.Model) == "" || len(r.Model) > 256 {
		return fmt.Errorf("%w: model", ErrBadSchema)
	}
	if _, err := normalizeHash32(r.ModelHash); err != nil {
		return fmt.Errorf("%w: model_hash", ErrBadSchema)
	}
	if r.Nonce == "" || len(r.Nonce) > 128 {
		return fmt.Errorf("%w: nonce", ErrBadSchema)
	}
	if r.ComputeMs == 0 || (r.InputTokens == 0 && r.OutputTokens == 0) {
		return fmt.Errorf("%w: compute_ms and tokens must be positive", ErrBadSchema)
	}
	return nil
}

func normalizeHash32(s string) (string, error) {
	c := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "0x"))
	if len(c) != 64 {
		return "", errors.New("want 64 hex chars")
	}
	if _, err := hex.DecodeString(c); err != nil {
		return "", err
	}
	return c, nil
}
