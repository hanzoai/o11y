// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zapreceiver"
)

const maxOTLPBodyBytes = 16 << 20 // 16 MiB per OTLP/HTTP request

// otlpReceiver accepts standard OTLP/HTTP (protobuf + JSON, optional gzip) on
// /v1/traces, /v1/logs, and /v1/metrics and forwards every batch as native ZAP
// to hanzo-o11y.
type otlpReceiver struct {
	client *zapClient
	logger *slog.Logger
}

func newOTLPHandler(client *zapClient, logger *slog.Logger) http.Handler {
	r := &otlpReceiver{client: client, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/traces", r.handleTraces)
	mux.HandleFunc("/v1/logs", r.handleLogs)
	mux.HandleFunc("/v1/metrics", r.handleMetrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

func readOTLPBody(r *http.Request) ([]byte, bool, error) {
	if r.Method != http.MethodPost {
		return nil, false, fmt.Errorf("method %s not allowed", r.Method)
	}
	var reader io.Reader = io.LimitReader(r.Body, maxOTLPBodyBytes+1)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, false, fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxOTLPBodyBytes+1)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxOTLPBodyBytes {
		return nil, false, fmt.Errorf("body exceeds %d bytes", maxOTLPBodyBytes)
	}
	isJSON := strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json")
	return body, isJSON, nil
}

func writeOTLPOk(w http.ResponseWriter, isJSON bool) {
	if isJSON {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

func (o *otlpReceiver) handleTraces(w http.ResponseWriter, r *http.Request) {
	body, isJSON, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := ptraceotlp.NewExportRequest()
	if isJSON {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		http.Error(w, "decode otlp traces: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range tracesToZAP(req.Traces()) {
		if err := o.client.SendSpans(r.Context(), batch); err != nil {
			o.logger.Warn("otlp traces forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w, isJSON)
}

func (o *otlpReceiver) handleLogs(w http.ResponseWriter, r *http.Request) {
	body, isJSON, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := plogotlp.NewExportRequest()
	if isJSON {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		http.Error(w, "decode otlp logs: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range logsToZAP(req.Logs()) {
		if err := o.client.SendLogs(r.Context(), batch); err != nil {
			o.logger.Warn("otlp logs forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w, isJSON)
}

func (o *otlpReceiver) handleMetrics(w http.ResponseWriter, r *http.Request) {
	body, isJSON, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := pmetricotlp.NewExportRequest()
	if isJSON {
		err = req.UnmarshalJSON(body)
	} else {
		err = req.UnmarshalProto(body)
	}
	if err != nil {
		http.Error(w, "decode otlp metrics: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range metricsToZAP(req.Metrics()) {
		if err := o.client.SendMetrics(r.Context(), batch); err != nil {
			o.logger.Warn("otlp metrics forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w, isJSON)
}

func mapToStringMap(m pcommon.Map) map[string]string {
	if m.Len() == 0 {
		return nil
	}
	out := make(map[string]string, m.Len())
	m.Range(func(k string, v pcommon.Value) bool {
		out[k] = v.AsString()
		return true
	})
	return out
}

func mapToAnyMap(m pcommon.Map) map[string]any {
	if m.Len() == 0 {
		return nil
	}
	out := make(map[string]any, m.Len())
	m.Range(func(k string, v pcommon.Value) bool {
		out[k] = v.AsRaw()
		return true
	})
	return out
}

func spanKindString(k ptrace.SpanKind) string {
	switch k {
	case ptrace.SpanKindInternal:
		return "internal"
	case ptrace.SpanKindServer:
		return "server"
	case ptrace.SpanKindClient:
		return "client"
	case ptrace.SpanKindProducer:
		return "producer"
	case ptrace.SpanKindConsumer:
		return "consumer"
	default:
		return "unspecified"
	}
}

func statusCodeString(c ptrace.StatusCode) string {
	switch c {
	case ptrace.StatusCodeOk:
		return "ok"
	case ptrace.StatusCodeError:
		return "error"
	default:
		return "unset"
	}
}

func tracesToZAP(td ptrace.Traces) []*zapreceiver.SpanBatch {
	var batches []*zapreceiver.SpanBatch
	rs := td.ResourceSpans()
	for i := 0; i < rs.Len(); i++ {
		rspan := rs.At(i)
		res := mapToStringMap(rspan.Resource().Attributes())
		appName := res["service.name"]
		version := res["service.version"]
		var spans []zapreceiver.Span
		ss := rspan.ScopeSpans()
		for j := 0; j < ss.Len(); j++ {
			sp := ss.At(j).Spans()
			for k := 0; k < sp.Len(); k++ {
				s := sp.At(k)
				var events []zapreceiver.SpanEvent
				ev := s.Events()
				for e := 0; e < ev.Len(); e++ {
					ee := ev.At(e)
					events = append(events, zapreceiver.SpanEvent{
						Name:       ee.Name(),
						TimeUnixNs: int64(ee.Timestamp()),
						Attributes: mapToAnyMap(ee.Attributes()),
					})
				}
				parentID := ""
				if !s.ParentSpanID().IsEmpty() {
					parentID = s.ParentSpanID().String()
				}
				spans = append(spans, zapreceiver.Span{
					TraceID:      s.TraceID().String(),
					SpanID:       s.SpanID().String(),
					ParentSpanID: parentID,
					Name:         s.Name(),
					Kind:         spanKindString(s.Kind()),
					StartUnixNs:  int64(s.StartTimestamp()),
					EndUnixNs:    int64(s.EndTimestamp()),
					Attributes:   mapToAnyMap(s.Attributes()),
					Events:       events,
					StatusCode:   statusCodeString(s.Status().Code()),
					StatusMsg:    s.Status().Message(),
				})
			}
		}
		if len(spans) > 0 {
			batches = append(batches, &zapreceiver.SpanBatch{
				AppName:  appName,
				Version:  version,
				Resource: res,
				Spans:    spans,
			})
		}
	}
	return batches
}

func logsToZAP(ld plog.Logs) []*zaplogreceiver.LogBatch {
	var batches []*zaplogreceiver.LogBatch
	rl := ld.ResourceLogs()
	for i := 0; i < rl.Len(); i++ {
		rlog := rl.At(i)
		res := mapToStringMap(rlog.Resource().Attributes())
		appName := res["service.name"]
		version := res["service.version"]
		var recs []zaplogreceiver.LogRecord
		sl := rlog.ScopeLogs()
		for j := 0; j < sl.Len(); j++ {
			lrs := sl.At(j).LogRecords()
			for k := 0; k < lrs.Len(); k++ {
				lr := lrs.At(k)
				traceID := ""
				if !lr.TraceID().IsEmpty() {
					traceID = lr.TraceID().String()
				}
				spanID := ""
				if !lr.SpanID().IsEmpty() {
					spanID = lr.SpanID().String()
				}
				recs = append(recs, zaplogreceiver.LogRecord{
					TimeUnixNs:         int64(lr.Timestamp()),
					ObservedTimeUnixNs: int64(lr.ObservedTimestamp()),
					Severity:           int(lr.SeverityNumber()),
					SeverityText:       lr.SeverityText(),
					Body:               lr.Body().AsString(),
					Attributes:         mapToAnyMap(lr.Attributes()),
					TraceID:            traceID,
					SpanID:             spanID,
					EventName:          lr.EventName(),
				})
			}
		}
		if len(recs) > 0 {
			batches = append(batches, &zaplogreceiver.LogBatch{
				AppName:  appName,
				Version:  version,
				Resource: res,
				Records:  recs,
			})
		}
	}
	return batches
}

func numberDPValue(dp pmetric.NumberDataPoint) float64 {
	if dp.ValueType() == pmetric.NumberDataPointValueTypeInt {
		return float64(dp.IntValue())
	}
	return dp.DoubleValue()
}

func metricsToZAP(md pmetric.Metrics) []*zapmetricreceiver.MetricBatch {
	var batches []*zapmetricreceiver.MetricBatch
	rm := md.ResourceMetrics()
	for i := 0; i < rm.Len(); i++ {
		rmet := rm.At(i)
		res := mapToStringMap(rmet.Resource().Attributes())
		appName := res["service.name"]
		version := res["service.version"]
		var families []zapmetricreceiver.MetricFamily
		var latestTs int64

		sm := rmet.ScopeMetrics()
		for j := 0; j < sm.Len(); j++ {
			ms := sm.At(j).Metrics()
			for k := 0; k < ms.Len(); k++ {
				m := ms.At(k)
				switch m.Type() {
				case pmetric.MetricTypeGauge:
					dps := m.Gauge().DataPoints()
					var pts []zapmetricreceiver.Metric
					for d := 0; d < dps.Len(); d++ {
						dp := dps.At(d)
						if ts := int64(dp.Timestamp()); ts > latestTs {
							latestTs = ts
						}
						v := numberDPValue(dp)
						pts = append(pts, zapmetricreceiver.Metric{
							Labels: mapToStringMap(dp.Attributes()),
							Value:  &v,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name(), Help: m.Description(), Type: "gauge", Metrics: pts,
						})
					}
				case pmetric.MetricTypeSum:
					dps := m.Sum().DataPoints()
					typ := "gauge"
					if m.Sum().IsMonotonic() {
						typ = "counter"
					}
					var pts []zapmetricreceiver.Metric
					for d := 0; d < dps.Len(); d++ {
						dp := dps.At(d)
						if ts := int64(dp.Timestamp()); ts > latestTs {
							latestTs = ts
						}
						v := numberDPValue(dp)
						pts = append(pts, zapmetricreceiver.Metric{
							Labels: mapToStringMap(dp.Attributes()),
							Value:  &v,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name(), Help: m.Description(), Type: typ, Metrics: pts,
						})
					}
				case pmetric.MetricTypeHistogram:
					dps := m.Histogram().DataPoints()
					var pts []zapmetricreceiver.Metric
					for d := 0; d < dps.Len(); d++ {
						dp := dps.At(d)
						if ts := int64(dp.Timestamp()); ts > latestTs {
							latestTs = ts
						}
						cnt := dp.Count()
						sum := dp.Sum()
						bounds := dp.ExplicitBounds()
						counts := dp.BucketCounts()
						var cum uint64
						var buckets []zapmetricreceiver.Bucket
						for b := 0; b < bounds.Len() && b < counts.Len(); b++ {
							cum += counts.At(b)
							buckets = append(buckets, zapmetricreceiver.Bucket{
								UpperBound:      bounds.At(b),
								CumulativeCount: cum,
							})
						}
						pts = append(pts, zapmetricreceiver.Metric{
							Labels:      mapToStringMap(dp.Attributes()),
							SampleCount: &cnt,
							SampleSum:   &sum,
							Buckets:     buckets,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name(), Help: m.Description(), Type: "histogram", Metrics: pts,
						})
					}
				case pmetric.MetricTypeSummary:
					dps := m.Summary().DataPoints()
					var pts []zapmetricreceiver.Metric
					for d := 0; d < dps.Len(); d++ {
						dp := dps.At(d)
						if ts := int64(dp.Timestamp()); ts > latestTs {
							latestTs = ts
						}
						cnt := dp.Count()
						sum := dp.Sum()
						qs := dp.QuantileValues()
						var quantiles []zapmetricreceiver.Quantile
						for q := 0; q < qs.Len(); q++ {
							qv := qs.At(q)
							quantiles = append(quantiles, zapmetricreceiver.Quantile{
								Quantile: qv.Quantile(),
								Value:    qv.Value(),
							})
						}
						pts = append(pts, zapmetricreceiver.Metric{
							Labels:      mapToStringMap(dp.Attributes()),
							SampleCount: &cnt,
							SampleSum:   &sum,
							Quantiles:   quantiles,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name(), Help: m.Description(), Type: "summary", Metrics: pts,
						})
					}
				}
			}
		}
		if len(families) > 0 {
			if latestTs == 0 {
				latestTs = time.Now().UnixNano()
			}
			batches = append(batches, &zapmetricreceiver.MetricBatch{
				AppName:     appName,
				Version:     version,
				Resource:    res,
				TimestampNs: latestTs,
				Families:    families,
			})
		}
	}
	return batches
}

func newHealthHandler(nodeName string, start time.Time, checkpointPath string, client *zapClient) http.Handler {
	mux := http.NewServeMux()
	h := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":          "ok",
			"node":            nodeName,
			"uptime_seconds":  int64(time.Since(start).Seconds()),
			"logs_sent":       client.logs.sent.Load(),
			"spans_sent":      client.spans.sent.Load(),
			"metrics_sent":    client.metrics.sent.Load(),
			"send_errors":     client.logs.errors.Load() + client.spans.errors.Load() + client.metrics.errors.Load(),
			"pq_tls":          client.pqTLS,
			"checkpoint_path": checkpointPath,
		})
	}
	mux.HandleFunc("/", h)
	mux.HandleFunc("/healthz", h)
	mux.HandleFunc("/readyz", h)
	return mux
}
