// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package poaireceipt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hanzo-ds/go/lib/driver"
)

// DDL returns the idempotent ClickHouse / Hanzo Datastore table definitions on
// the unified event plane (telemetryplane.DBName). Every table uses
// ReplacingMergeTree keyed on its deterministic identity so re-delivery never
// produces duplicate rows.
func DDL() []string {
	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			ingested_at_unix Int64,
			network LowCardinality(String),
			epoch UInt32,
			receipt_id String,
			claim_id String,
			receipt_leaf String,
			node_id String,
			workload_id String,
			model LowCardinality(String),
			model_hash String,
			input_tokens UInt64,
			output_tokens UInt64,
			compute_ms UInt64,
			issued_at_unix Int64,
			nonce String,
			payload_sha256 String,
			sig_alg LowCardinality(String),
			verified UInt8,
			rejection_reason String,
			user_addr String,
			provider_addr String,
			requests UInt32,
			paid_usd_micros UInt64
		) ENGINE = ReplacingMergeTree(ingested_at_unix)
		ORDER BY (network, epoch, receipt_id)`, DBName, TableComputeReceipt),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			network LowCardinality(String),
			era UInt32,
			epoch UInt32,
			dest_chain UInt64,
			merkle_root String,
			records_root String,
			receipt_count UInt32,
			total_requests UInt64,
			total_work UInt64,
			total_input_tokens UInt64,
			total_output_tokens UInt64,
			total_compute_ms UInt64,
			total_gross_wei String,
			total_fee_wei String,
			epoch_budget_wei String,
			closed_at_unix UInt64
		) ENGINE = ReplacingMergeTree(closed_at_unix)
		ORDER BY (network, era, epoch)`, DBName, TableEpochCommitment),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			network LowCardinality(String),
			epoch UInt32,
			seq UInt64,
			claim_id String,
			user_addr String,
			provider_addr String,
			gross_wei String,
			fee_wei String,
			tx_hash String,
			block_number UInt64
		) ENGINE = ReplacingMergeTree(block_number)
		ORDER BY (network, claim_id)`, DBName, TableSettlement),
	}
}

// Sink is the write boundary for PoAI O11y rows (implemented by Writer over
// Hanzo Datastore and by in-memory stubs in tests).
type Sink interface {
	WriteReceipt(ctx context.Context, row ComputeReceiptRow) error
	WriteCommitment(ctx context.Context, row EpochCommitmentRow) error
	WriteSettlement(ctx context.Context, row SettlementRow) error
}

// Writer writes PoAI compute receipts, epoch commitments, and on-chain
// settlements directly into Hanzo Datastore (the event plane).
type Writer struct {
	conn driver.Conn
}

// NewWriter creates a native Datastore writer for PoAI accounting tables.
func NewWriter(conn driver.Conn) *Writer {
	return &Writer{conn: conn}
}

// EnsureSchema creates the PoAI accounting tables on the event plane if absent.
func (w *Writer) EnsureSchema(ctx context.Context) error {
	if w == nil || w.conn == nil {
		return errors.New("poaireceipt: nil datastore connection")
	}
	for _, stmt := range DDL() {
		if err := w.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("poaireceipt schema: %w", err)
		}
	}
	return nil
}

// WriteReceipt appends one ComputeReceiptRow into event.compute_receipt.
func (w *Writer) WriteReceipt(ctx context.Context, row ComputeReceiptRow) error {
	return w.WriteReceipts(ctx, []ComputeReceiptRow{row})
}

// WriteReceipts appends rows into event.compute_receipt in one insert.
func (w *Writer) WriteReceipts(ctx context.Context, rows []ComputeReceiptRow) error {
	if w == nil || w.conn == nil {
		return errors.New("poaireceipt: nil datastore connection")
	}
	if len(rows) == 0 {
		return nil
	}
	q := fmt.Sprintf(
		"INSERT INTO %s.%s (ingested_at_unix, network, epoch, receipt_id, claim_id, receipt_leaf, node_id, workload_id, model, model_hash, input_tokens, output_tokens, compute_ms, issued_at_unix, nonce, payload_sha256, sig_alg, verified, rejection_reason, user_addr, provider_addr, requests, paid_usd_micros) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		DBName, TableComputeReceipt,
	)
	batch, err := w.conn.PrepareBatch(ctx, q)
	if err != nil {
		return fmt.Errorf("poaireceipt prepare receipt batch: %w", err)
	}
	for _, row := range rows {
		var verified uint8
		if row.Verified {
			verified = 1
		}
		r := row.Receipt
		if err := batch.Append(
			row.IngestedAtUnix, row.Network, row.Epoch, r.ReceiptID, row.ClaimID, row.ReceiptLeaf,
			r.NodeID, r.WorkloadID, r.Model, r.ModelHash, r.InputTokens, r.OutputTokens, r.ComputeMs,
			r.IssuedAtUnix, r.Nonce, r.PayloadSHA256, r.SigAlg, verified, row.RejectionReason,
			row.User, row.Provider, row.Requests, row.PaidMicroUSD,
		); err != nil {
			_ = batch.Abort()
			return err
		}
	}
	return batch.Send()
}

// WriteCommitment appends one EpochCommitmentRow into event.poai_epoch_commitment.
func (w *Writer) WriteCommitment(ctx context.Context, row EpochCommitmentRow) error {
	if w == nil || w.conn == nil {
		return errors.New("poaireceipt: nil datastore connection")
	}
	q := fmt.Sprintf(
		"INSERT INTO %s.%s (network, era, epoch, dest_chain, merkle_root, records_root, receipt_count, total_requests, total_work, total_input_tokens, total_output_tokens, total_compute_ms, total_gross_wei, total_fee_wei, epoch_budget_wei, closed_at_unix) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		DBName, TableEpochCommitment,
	)
	batch, err := w.conn.PrepareBatch(ctx, q)
	if err != nil {
		return fmt.Errorf("poaireceipt prepare commitment batch: %w", err)
	}
	if err := batch.Append(
		row.Network, row.Era, row.Epoch, row.DestChain, row.MerkleRoot, row.RecordsRoot,
		uint32(row.ReceiptCount), row.TotalRequests, row.TotalWork, row.TotalInputTokens,
		row.TotalOutputTokens, row.TotalComputeMs, row.TotalGrossWei, row.TotalFeeWei,
		row.EpochBudgetWei, row.ClosedAtUnix,
	); err != nil {
		_ = batch.Abort()
		return err
	}
	return batch.Send()
}

// WriteSettlement appends one SettlementRow into event.poai_settlement.
func (w *Writer) WriteSettlement(ctx context.Context, row SettlementRow) error {
	if w == nil || w.conn == nil {
		return errors.New("poaireceipt: nil datastore connection")
	}
	q := fmt.Sprintf(
		"INSERT INTO %s.%s (network, epoch, seq, claim_id, user_addr, provider_addr, gross_wei, fee_wei, tx_hash, block_number) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		DBName, TableSettlement,
	)
	batch, err := w.conn.PrepareBatch(ctx, q)
	if err != nil {
		return fmt.Errorf("poaireceipt prepare settlement batch: %w", err)
	}
	if err := batch.Append(
		row.Network, row.Epoch, row.Seq, row.ClaimID, row.User, row.Provider,
		row.Gross, row.Fee, row.Tx, row.Block,
	); err != nil {
		_ = batch.Abort()
		return err
	}
	return batch.Send()
}

// IngestHandler returns an HTTP handler accepting canonical JSON ingest frames
// (`{"table": "event.compute_receipt"|"event.poai_epoch_commitment"|"event.poai_settlement", "row": {...}}`).
// For compute receipts claimed as Verified=true, it independently re-verifies
// the FIPS 204 ML-DSA-65 signature and optional node/model registries so no
// unverified or tampered receipt can enter the warehouse marked verified.
func IngestHandler(sink Sink, network string, allowedNodes, approvedModels map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var env struct {
			Table string          `json:"table"`
			Row   json.RawMessage `json:"row"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch env.Table {
		case DBName + "." + TableComputeReceipt:
			var row ComputeReceiptRow
			if err := json.Unmarshal(env.Row, &row); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if row.Verified {
				if err := Verify(&row.Receipt, network, time.Now().Unix(), 7*24*3600, allowedNodes, approvedModels); err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
			}
			if err := sink.WriteReceipt(r.Context(), row); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		case DBName + "." + TableEpochCommitment:
			var row EpochCommitmentRow
			if err := json.Unmarshal(env.Row, &row); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if row.MerkleRoot == "" || row.ReceiptCount < 0 {
				http.Error(w, "invalid epoch commitment", http.StatusUnprocessableEntity)
				return
			}
			if err := sink.WriteCommitment(r.Context(), row); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		case DBName + "." + TableSettlement:
			var row SettlementRow
			if err := json.Unmarshal(env.Row, &row); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if row.ClaimID == "" || row.Tx == "" {
				http.Error(w, "invalid settlement row", http.StatusUnprocessableEntity)
				return
			}
			if err := sink.WriteSettlement(r.Context(), row); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "unknown poai o11y table", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}
