// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	"hanzo.ai/o11y/pkg/zapreceiver"
)

const maxOTLPBodyBytes = 16 << 20 // 16 MiB per OTLP/HTTP request

// otlpReceiver accepts standard OTLP/HTTP JSON (optional gzip) on /v1/traces,
// /v1/logs, and /v1/metrics and forwards every batch as native ZAP to hanzo-o11y.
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

func readOTLPBody(r *http.Request) ([]byte, int, error) {
	if r.Method != http.MethodPost {
		return nil, http.StatusMethodNotAllowed, fmt.Errorf("method %s not allowed", r.Method)
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if ct != "" && !strings.Contains(ct, "json") {
		return nil, http.StatusUnsupportedMediaType, fmt.Errorf("unsupported content-type %q: send application/json or native ZAP", r.Header.Get("Content-Type"))
	}
	var reader io.Reader = io.LimitReader(r.Body, maxOTLPBodyBytes+1)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("gzip reader: %w", err)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxOTLPBodyBytes+1)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if len(body) > maxOTLPBodyBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("body exceeds %d bytes", maxOTLPBodyBytes)
	}
	return body, http.StatusOK, nil
}

func writeOTLPOk(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}

func (o *otlpReceiver) handleTraces(w http.ResponseWriter, r *http.Request) {
	body, code, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	var req otlpTracesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode otlp traces: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range tracesToZAP(&req) {
		if err := o.client.SendSpans(r.Context(), batch); err != nil {
			o.logger.Warn("otlp traces forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w)
}

func (o *otlpReceiver) handleLogs(w http.ResponseWriter, r *http.Request) {
	body, code, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	var req otlpLogsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode otlp logs: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range logsToZAP(&req) {
		if err := o.client.SendLogs(r.Context(), batch); err != nil {
			o.logger.Warn("otlp logs forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w)
}

func (o *otlpReceiver) handleMetrics(w http.ResponseWriter, r *http.Request) {
	body, code, err := readOTLPBody(r)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	var req otlpMetricsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "decode otlp metrics: "+err.Error(), http.StatusBadRequest)
		return
	}
	for _, batch := range metricsToZAP(&req) {
		if err := o.client.SendMetrics(r.Context(), batch); err != nil {
			o.logger.Warn("otlp metrics forward failed", "service", batch.AppName, "err", err)
			http.Error(w, "zap forward failed", http.StatusBadGateway)
			return
		}
	}
	writeOTLPOk(w)
}

// Native OTLP/HTTP JSON wire types (zero gRPC, zero protobuf dependencies).

type otlpInt64 int64

func (n *otlpInt64) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*n = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*n = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*n = otlpInt64(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = otlpInt64(v)
	return nil
}

type otlpUint64 uint64

func (n *otlpUint64) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*n = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*n = 0
			return nil
		}
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return err
		}
		*n = otlpUint64(v)
		return nil
	}
	var v uint64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*n = otlpUint64(v)
	return nil
}

type otlpEnum int

func (e *otlpEnum) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*e = 0
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if v, err := strconv.Atoi(s); err == nil {
			*e = otlpEnum(v)
			return nil
		}
		*e = otlpEnum(parseOTLPEnumString(s))
		return nil
	}
	var v int
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*e = otlpEnum(v)
	return nil
}

func parseOTLPEnumString(s string) int {
	switch strings.ToUpper(s) {
	case "SPAN_KIND_INTERNAL":
		return 1
	case "SPAN_KIND_SERVER":
		return 2
	case "SPAN_KIND_CLIENT":
		return 3
	case "SPAN_KIND_PRODUCER":
		return 4
	case "SPAN_KIND_CONSUMER":
		return 5
	case "STATUS_CODE_OK":
		return 1
	case "STATUS_CODE_ERROR":
		return 2
	case "SEVERITY_NUMBER_TRACE":
		return 1
	case "SEVERITY_NUMBER_DEBUG":
		return 5
	case "SEVERITY_NUMBER_INFO":
		return 9
	case "SEVERITY_NUMBER_WARN":
		return 13
	case "SEVERITY_NUMBER_ERROR":
		return 17
	case "SEVERITY_NUMBER_FATAL":
		return 21
	default:
		return 0
	}
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string        `json:"stringValue,omitempty"`
	BoolValue   *bool          `json:"boolValue,omitempty"`
	IntValue    *otlpInt64     `json:"intValue,omitempty"`
	DoubleValue *float64       `json:"doubleValue,omitempty"`
	BytesValue  *string        `json:"bytesValue,omitempty"`
	ArrayValue  *otlpArrayVal  `json:"arrayValue,omitempty"`
	KvlistValue *otlpKvlistVal `json:"kvlistValue,omitempty"`
}

type otlpArrayVal struct {
	Values []otlpAnyValue `json:"values"`
}

type otlpKvlistVal struct {
	Values []otlpKeyValue `json:"values"`
}

func (v otlpAnyValue) asRaw() any {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.BoolValue != nil:
		return *v.BoolValue
	case v.IntValue != nil:
		return int64(*v.IntValue)
	case v.DoubleValue != nil:
		return *v.DoubleValue
	case v.BytesValue != nil:
		return *v.BytesValue
	case v.ArrayValue != nil:
		out := make([]any, len(v.ArrayValue.Values))
		for i, elem := range v.ArrayValue.Values {
			out[i] = elem.asRaw()
		}
		return out
	case v.KvlistValue != nil:
		out := make(map[string]any, len(v.KvlistValue.Values))
		for _, kv := range v.KvlistValue.Values {
			out[kv.Key] = kv.Value.asRaw()
		}
		return out
	default:
		return nil
	}
}

func (v otlpAnyValue) asString() string {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.BoolValue != nil:
		return strconv.FormatBool(*v.BoolValue)
	case v.IntValue != nil:
		return strconv.FormatInt(int64(*v.IntValue), 10)
	case v.DoubleValue != nil:
		return strconv.FormatFloat(*v.DoubleValue, 'f', -1, 64)
	case v.BytesValue != nil:
		return *v.BytesValue
	default:
		raw := v.asRaw()
		if raw == nil {
			return ""
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return fmt.Sprint(raw)
		}
		return string(b)
	}
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpTracesRequest struct {
	ResourceSpans []struct {
		Resource   otlpResource `json:"resource"`
		ScopeSpans []struct {
			Spans []struct {
				TraceID           string         `json:"traceId"`
				SpanID            string         `json:"spanId"`
				ParentSpanID      string         `json:"parentSpanId"`
				Name              string         `json:"name"`
				Kind              otlpEnum       `json:"kind"`
				StartTimeUnixNano otlpInt64      `json:"startTimeUnixNano"`
				EndTimeUnixNano   otlpInt64      `json:"endTimeUnixNano"`
				Attributes        []otlpKeyValue `json:"attributes"`
				Events            []struct {
					Name         string         `json:"name"`
					TimeUnixNano otlpInt64      `json:"timeUnixNano"`
					Attributes   []otlpKeyValue `json:"attributes"`
				} `json:"events"`
				Status struct {
					Code    otlpEnum `json:"code"`
					Message string   `json:"message"`
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

type otlpLogsRequest struct {
	ResourceLogs []struct {
		Resource  otlpResource `json:"resource"`
		ScopeLogs []struct {
			LogRecords []struct {
				TimeUnixNano         otlpInt64      `json:"timeUnixNano"`
				ObservedTimeUnixNano otlpInt64      `json:"observedTimeUnixNano"`
				SeverityNumber       otlpEnum       `json:"severityNumber"`
				SeverityText         string         `json:"severityText"`
				Body                 otlpAnyValue   `json:"body"`
				Attributes           []otlpKeyValue `json:"attributes"`
				TraceID              string         `json:"traceId"`
				SpanID               string         `json:"spanId"`
				EventName            string         `json:"eventName"`
			} `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
}

type otlpNumberDataPoint struct {
	Attributes   []otlpKeyValue `json:"attributes"`
	TimeUnixNano otlpInt64      `json:"timeUnixNano"`
	AsDouble     *float64       `json:"asDouble,omitempty"`
	AsInt        *otlpInt64     `json:"asInt,omitempty"`
}

type otlpMetricsRequest struct {
	ResourceMetrics []struct {
		Resource     otlpResource `json:"resource"`
		ScopeMetrics []struct {
			Metrics []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Gauge       *struct {
					DataPoints []otlpNumberDataPoint `json:"dataPoints"`
				} `json:"gauge,omitempty"`
				Sum *struct {
					IsMonotonic bool                  `json:"isMonotonic"`
					DataPoints  []otlpNumberDataPoint `json:"dataPoints"`
				} `json:"sum,omitempty"`
				Histogram *struct {
					DataPoints []struct {
						Attributes     []otlpKeyValue `json:"attributes"`
						TimeUnixNano   otlpInt64      `json:"timeUnixNano"`
						Count          otlpUint64     `json:"count"`
						Sum            float64        `json:"sum"`
						ExplicitBounds []float64      `json:"explicitBounds"`
						BucketCounts   []otlpUint64   `json:"bucketCounts"`
					} `json:"dataPoints"`
				} `json:"histogram,omitempty"`
				Summary *struct {
					DataPoints []struct {
						Attributes     []otlpKeyValue `json:"attributes"`
						TimeUnixNano   otlpInt64      `json:"timeUnixNano"`
						Count          otlpUint64     `json:"count"`
						Sum            float64        `json:"sum"`
						QuantileValues []struct {
							Quantile float64 `json:"quantile"`
							Value    float64 `json:"value"`
						} `json:"quantileValues"`
					} `json:"dataPoints"`
				} `json:"summary,omitempty"`
			} `json:"metrics"`
		} `json:"scopeMetrics"`
	} `json:"resourceMetrics"`
}

func kvsToStringMap(kvs []otlpKeyValue) map[string]string {
	if len(kvs) == 0 {
		return nil
	}
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		out[kv.Key] = kv.Value.asString()
	}
	return out
}

func kvsToAnyMap(kvs []otlpKeyValue) map[string]any {
	if len(kvs) == 0 {
		return nil
	}
	out := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		out[kv.Key] = kv.Value.asRaw()
	}
	return out
}

func spanKindString(k otlpEnum) string {
	switch int(k) {
	case 1:
		return "internal"
	case 2:
		return "server"
	case 3:
		return "client"
	case 4:
		return "producer"
	case 5:
		return "consumer"
	default:
		return "unspecified"
	}
}

func statusCodeString(c otlpEnum) string {
	switch int(c) {
	case 1:
		return "ok"
	case 2:
		return "error"
	default:
		return "unset"
	}
}

func tracesToZAP(td *otlpTracesRequest) []*zapreceiver.SpanBatch {
	var batches []*zapreceiver.SpanBatch
	for _, rspan := range td.ResourceSpans {
		res := kvsToStringMap(rspan.Resource.Attributes)
		appName := res["service.name"]
		version := res["service.version"]
		var spans []zapreceiver.Span
		for _, ss := range rspan.ScopeSpans {
			for _, s := range ss.Spans {
				var events []zapreceiver.SpanEvent
				for _, ee := range s.Events {
					events = append(events, zapreceiver.SpanEvent{
						Name:       ee.Name,
						TimeUnixNs: int64(ee.TimeUnixNano),
						Attributes: kvsToAnyMap(ee.Attributes),
					})
				}
				spans = append(spans, zapreceiver.Span{
					TraceID:      s.TraceID,
					SpanID:       s.SpanID,
					ParentSpanID: s.ParentSpanID,
					Name:         s.Name,
					Kind:         spanKindString(s.Kind),
					StartUnixNs:  int64(s.StartTimeUnixNano),
					EndUnixNs:    int64(s.EndTimeUnixNano),
					Attributes:   kvsToAnyMap(s.Attributes),
					Events:       events,
					StatusCode:   statusCodeString(s.Status.Code),
					StatusMsg:    s.Status.Message,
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

func logsToZAP(ld *otlpLogsRequest) []*zaplogreceiver.LogBatch {
	var batches []*zaplogreceiver.LogBatch
	for _, rlog := range ld.ResourceLogs {
		res := kvsToStringMap(rlog.Resource.Attributes)
		appName := res["service.name"]
		version := res["service.version"]
		var recs []zaplogreceiver.LogRecord
		for _, sl := range rlog.ScopeLogs {
			for _, lr := range sl.LogRecords {
				recs = append(recs, zaplogreceiver.LogRecord{
					TimeUnixNs:         int64(lr.TimeUnixNano),
					ObservedTimeUnixNs: int64(lr.ObservedTimeUnixNano),
					Severity:           int(lr.SeverityNumber),
					SeverityText:       lr.SeverityText,
					Body:               lr.Body.asString(),
					Attributes:         kvsToAnyMap(lr.Attributes),
					TraceID:            lr.TraceID,
					SpanID:             lr.SpanID,
					EventName:          lr.EventName,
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

func numberDPValue(dp otlpNumberDataPoint) float64 {
	if dp.AsInt != nil {
		return float64(*dp.AsInt)
	}
	if dp.AsDouble != nil {
		return *dp.AsDouble
	}
	return 0
}

func metricsToZAP(md *otlpMetricsRequest) []*zapmetricreceiver.MetricBatch {
	var batches []*zapmetricreceiver.MetricBatch
	for _, rmet := range md.ResourceMetrics {
		res := kvsToStringMap(rmet.Resource.Attributes)
		appName := res["service.name"]
		version := res["service.version"]
		var families []zapmetricreceiver.MetricFamily
		var latestTs int64

		for _, sm := range rmet.ScopeMetrics {
			for _, m := range sm.Metrics {
				switch {
				case m.Gauge != nil:
					var pts []zapmetricreceiver.Metric
					for _, dp := range m.Gauge.DataPoints {
						if ts := int64(dp.TimeUnixNano); ts > latestTs {
							latestTs = ts
						}
						v := numberDPValue(dp)
						pts = append(pts, zapmetricreceiver.Metric{
							Labels: kvsToStringMap(dp.Attributes),
							Value:  &v,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name, Help: m.Description, Type: "gauge", Metrics: pts,
						})
					}
				case m.Sum != nil:
					typ := "gauge"
					if m.Sum.IsMonotonic {
						typ = "counter"
					}
					var pts []zapmetricreceiver.Metric
					for _, dp := range m.Sum.DataPoints {
						if ts := int64(dp.TimeUnixNano); ts > latestTs {
							latestTs = ts
						}
						v := numberDPValue(dp)
						pts = append(pts, zapmetricreceiver.Metric{
							Labels: kvsToStringMap(dp.Attributes),
							Value:  &v,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name, Help: m.Description, Type: typ, Metrics: pts,
						})
					}
				case m.Histogram != nil:
					var pts []zapmetricreceiver.Metric
					for _, dp := range m.Histogram.DataPoints {
						if ts := int64(dp.TimeUnixNano); ts > latestTs {
							latestTs = ts
						}
						cnt := uint64(dp.Count)
						sum := dp.Sum
						var cum uint64
						var buckets []zapmetricreceiver.Bucket
						for b := 0; b < len(dp.ExplicitBounds) && b < len(dp.BucketCounts); b++ {
							cum += uint64(dp.BucketCounts[b])
							buckets = append(buckets, zapmetricreceiver.Bucket{
								UpperBound:      dp.ExplicitBounds[b],
								CumulativeCount: cum,
							})
						}
						pts = append(pts, zapmetricreceiver.Metric{
							Labels:      kvsToStringMap(dp.Attributes),
							SampleCount: &cnt,
							SampleSum:   &sum,
							Buckets:     buckets,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name, Help: m.Description, Type: "histogram", Metrics: pts,
						})
					}
				case m.Summary != nil:
					var pts []zapmetricreceiver.Metric
					for _, dp := range m.Summary.DataPoints {
						if ts := int64(dp.TimeUnixNano); ts > latestTs {
							latestTs = ts
						}
						cnt := uint64(dp.Count)
						sum := dp.Sum
						var quantiles []zapmetricreceiver.Quantile
						for _, qv := range dp.QuantileValues {
							quantiles = append(quantiles, zapmetricreceiver.Quantile{
								Quantile: qv.Quantile,
								Value:    qv.Value,
							})
						}
						pts = append(pts, zapmetricreceiver.Metric{
							Labels:      kvsToStringMap(dp.Attributes),
							SampleCount: &cnt,
							SampleSum:   &sum,
							Quantiles:   quantiles,
						})
					}
					if len(pts) > 0 {
						families = append(families, zapmetricreceiver.MetricFamily{
							Name: m.Name, Help: m.Description, Type: "summary", Metrics: pts,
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
