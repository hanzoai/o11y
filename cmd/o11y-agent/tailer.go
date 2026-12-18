// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"hanzo.ai/o11y/pkg/zaplogreceiver"
)

const (
	maxLineBytes         = 64 * 1024
	defaultInitialTail   = 4096 // seed recent lines on first discovery without flooding history
	maxBatchRecords      = 256
	maxBatchBytes        = 512 * 1024
	maxBatchesPerPoll    = 4
	maxPendingBytesCap   = 8 * 1024 * 1024 // strictly bounded below 192Mi pod limit
	defaultRetryBase     = 500 * time.Millisecond
	defaultRetryMax      = 30 * time.Second
	defaultMaxRetries    = 10
	tailPollInterval     = 1 * time.Second
	tailDiscoverInterval = 10 * time.Second
)

// podMeta holds Kubernetes coordinates parsed from a CRI log path:
// /var/log/pods/<namespace>_<pod>_<uid>/<container>/<restart>.log
type podMeta struct {
	Namespace string
	Pod       string
	Container string
	Service   string
}

var (
	// Deployment ReplicaSet + pod suffix: <name>-<8-10 hex/alnum>-<5 alnum>
	reDeployPod = regexp.MustCompile(`^(.+)-[a-f0-9]{8,10}-[a-z0-9]{5}$`)
	// DaemonSet / Job suffix: <name>-<5 alnum>
	reDaemonPod = regexp.MustCompile(`^(.+)-[a-z0-9]{5}$`)
	// StatefulSet ordinal: <name>-<digits>
	reSTSPod = regexp.MustCompile(`^(.+)-\d+$`)
)

func parsePodLogPath(root, fullPath string) (podMeta, bool) {
	rel, err := filepath.Rel(root, fullPath)
	if err != nil {
		return podMeta{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 3 {
		return podMeta{}, false
	}
	podDir := parts[0]
	container := parts[1]
	fileName := parts[len(parts)-1]
	if !strings.HasSuffix(fileName, ".log") {
		return podMeta{}, false
	}
	// Format: <namespace>_<pod>_<uid>
	first := strings.IndexByte(podDir, '_')
	last := strings.LastIndexByte(podDir, '_')
	if first <= 0 || last <= first+1 {
		return podMeta{}, false
	}
	ns := podDir[:first]
	pod := podDir[first+1 : last]
	return podMeta{
		Namespace: ns,
		Pod:       pod,
		Container: container,
		Service:   deriveServiceName(pod, container),
	}, true
}

func deriveServiceName(pod, container string) string {
	name := pod
	if m := reDeployPod.FindStringSubmatch(pod); len(m) == 2 {
		name = m[1]
	} else if m := reSTSPod.FindStringSubmatch(pod); len(m) == 2 {
		name = m[1]
	} else if m := reDaemonPod.FindStringSubmatch(pod); len(m) == 2 {
		name = m[1]
	}
	if name == "" {
		return container
	}
	return name
}

// parsedCRI represents one reassembled CRI log line.
type parsedCRI struct {
	TimeNs   int64
	Stream   string
	Partial  bool
	Body     string
	Severity int
	SevText  string
	TraceID  string
	SpanID   string
}

func parseCRILine(line string) (parsedCRI, bool) {
	// Format: <RFC3339Nano> <stdout|stderr> <F|P> <message>
	i1 := strings.IndexByte(line, ' ')
	if i1 <= 0 {
		return parsedCRI{}, false
	}
	rest := line[i1+1:]
	i2 := strings.IndexByte(rest, ' ')
	if i2 <= 0 {
		return parsedCRI{}, false
	}
	stream := rest[:i2]
	rest = rest[i2+1:]
	i3 := strings.IndexByte(rest, ' ')
	if i3 <= 0 {
		return parsedCRI{}, false
	}
	flag := rest[:i3]
	body := rest[i3+1:]

	ts, err := time.Parse(time.RFC3339Nano, line[:i1])
	if err != nil {
		ts = time.Now().UTC()
	}
	return parsedCRI{
		TimeNs:  ts.UnixNano(),
		Stream:  stream,
		Partial: flag == "P",
		Body:    body,
	}, true
}

func enrichSeverityAndTrace(rec *parsedCRI) {
	// Default based on stream.
	if rec.Stream == "stderr" {
		rec.Severity = 13 // WARN
		rec.SevText = "WARN"
	} else {
		rec.Severity = 9 // INFO
		rec.SevText = "INFO"
	}

	trimmed := strings.TrimSpace(rec.Body)
	if len(trimmed) > 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			for _, k := range []string{"level", "severity", "lvl"} {
				if v, ok := obj[k].(string); ok && v != "" {
					rec.Severity, rec.SevText = normalizeLevel(v)
					break
				}
			}
			for _, k := range []string{"trace_id", "traceId", "trace"} {
				if v, ok := obj[k].(string); ok && len(v) >= 16 {
					rec.TraceID = v
					break
				}
			}
			for _, k := range []string{"span_id", "spanId", "span"} {
				if v, ok := obj[k].(string); ok && len(v) >= 8 {
					rec.SpanID = v
					break
				}
			}
			return
		}
	}

	// Plain-text severity heuristic (matches ClickHouse/Datastore <Information>/<Debug>/<Trace>
	// even when emitted on stderr so datastore INFO lines never trigger a write feedback loop).
	upper := strings.ToUpper(trimmed)
	if len(upper) > 160 {
		upper = upper[:160]
	}
	switch {
	case strings.Contains(upper, "FATAL") || strings.Contains(upper, "PANIC") || strings.Contains(upper, "<FATAL>"):
		rec.Severity, rec.SevText = 21, "FATAL"
	case strings.Contains(upper, "ERROR") || strings.Contains(upper, " ERR ") || strings.Contains(upper, "<ERROR>"):
		rec.Severity, rec.SevText = 17, "ERROR"
	case strings.Contains(upper, "WARN") || strings.Contains(upper, "<WARNING>"):
		rec.Severity, rec.SevText = 13, "WARN"
	case strings.Contains(upper, "<INFORMATION>") || strings.Contains(upper, " INFO ") || strings.Contains(upper, "LEVEL=INFO") || strings.Contains(upper, "[INFO]"):
		rec.Severity, rec.SevText = 9, "INFO"
	case strings.Contains(upper, "DEBUG") || strings.Contains(upper, "<DEBUG>"):
		rec.Severity, rec.SevText = 5, "DEBUG"
	case strings.Contains(upper, "<TRACE>"):
		rec.Severity, rec.SevText = 1, "TRACE"
	}
}

func normalizeLevel(raw string) (int, string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "trace":
		return 1, "TRACE"
	case "debug", "dbg":
		return 5, "DEBUG"
	case "info", "inf":
		return 9, "INFO"
	case "warn", "warning", "wrn":
		return 13, "WARN"
	case "error", "err":
		return 17, "ERROR"
	case "fatal", "panic", "crit", "critical", "dpanic":
		return 21, "FATAL"
	default:
		return 9, "INFO"
	}
}

// pendingBatch holds one unacknowledged log batch awaiting retry delivery.
// ackedOffset on the parent fileCursor MUST NOT advance to endOffset until
// delivery succeeds.
type pendingBatch struct {
	inode     uint64
	endOffset int64
	records   []zaplogreceiver.LogRecord
	bytes     int
	attempts  int
	nextRetry time.Time
}

type fileCursor struct {
	meta               podMeta
	inode              uint64
	ackedOffset        int64 // durably acknowledged byte offset; persisted to checkpoint file
	readOffset         int64 // in-flight file cursor (>= ackedOffset while on same inode)
	skipFirstPartial   bool
	partial            strings.Builder
	partialStartOffset int64
	pending            *pendingBatch
	retryAfter         time.Time
}

type savedOffset struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

// podLogTailer tails /var/log/pods/*/*/*.log and ships batches over ZAP :4318.
// Offsets are checkpointed atomically (write temp + fsync + rename) ONLY AFTER
// ZAP delivery succeeds, with bounded exponential backoff retries on failure.
type podLogTailer struct {
	root        string
	nodeName    string
	statePath   string
	initialTail int64
	sender      func(context.Context, *zaplogreceiver.LogBatch) error
	logger      *slog.Logger

	retryBase        time.Duration
	retryMax         time.Duration
	maxRetryAttempts int
	maxPendingBytes  int
	now              func() time.Time
	jitter           func(time.Duration) time.Duration

	mu           sync.Mutex
	cursors      map[string]*fileCursor
	saved        map[string]savedOffset
	pendingBytes int
}

func newPodLogTailer(root, nodeName, statePath string, sender func(context.Context, *zaplogreceiver.LogBatch) error, logger *slog.Logger) *podLogTailer {
	t := &podLogTailer{
		root:             root,
		nodeName:         nodeName,
		statePath:        statePath,
		initialTail:      defaultInitialTail,
		sender:           sender,
		logger:           logger,
		retryBase:        defaultRetryBase,
		retryMax:         defaultRetryMax,
		maxRetryAttempts: defaultMaxRetries,
		maxPendingBytes:  maxPendingBytesCap,
		now:              time.Now,
		jitter: func(d time.Duration) time.Duration {
			if d <= 0 {
				return 0
			}
			// Uniform jitter in [0, d/4].
			span := int64(d / 4)
			if span <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(span + 1))
		},
		cursors: make(map[string]*fileCursor),
		saved:   make(map[string]savedOffset),
	}
	t.loadState()
	return t
}

// shouldExcludePod prevents feedback loops and double-ingestion:
// - o11y-agent itself (self-loop)
// - hanzo-cloud (already emits structured logs in-pod over UDS ZAP to event.log)
func shouldExcludePod(meta podMeta) bool {
	switch meta.Service {
	case "o11y-agent", "hanzo-cloud":
		return true
	}
	if strings.HasPrefix(meta.Pod, "o11y-agent-") || strings.HasPrefix(meta.Pod, "hanzo-cloud-") {
		return true
	}
	return false
}

// shouldDropRecord avoids the datastore INFO stdout feedback loop while
// still capturing WARN/ERROR/FATAL lines from datastore pods.
func shouldDropRecord(meta podMeta, rec parsedCRI) bool {
	if meta.Service == "datastore" && rec.Severity < 13 {
		return true
	}
	return false
}

func (t *podLogTailer) loadState() {
	if t.statePath == "" {
		return
	}
	raw, err := os.ReadFile(t.statePath)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &t.saved)
}

// saveState persists acknowledged (inode, ackedOffset) checkpoints atomically
// using create temp -> write -> fsync -> close -> rename -> dir fsync.
func (t *podLogTailer) saveState() {
	if t.statePath == "" {
		return
	}
	t.mu.Lock()
	out := make(map[string]savedOffset, len(t.cursors))
	for p, c := range t.cursors {
		out[p] = savedOffset{Inode: c.inode, Offset: c.ackedOffset}
	}
	t.mu.Unlock()

	raw, err := json.Marshal(out)
	if err != nil {
		t.logger.Warn("tailer: marshal checkpoint failed", "err", err)
		return
	}
	dir := filepath.Dir(t.statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.logger.Warn("tailer: mkdir checkpoint dir failed", "dir", dir, "err", err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".offsets-*.tmp")
	if err != nil {
		t.logger.Warn("tailer: create checkpoint temp file failed", "dir", dir, "err", err)
		return
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		t.logger.Warn("tailer: write checkpoint temp failed", "err", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		t.logger.Warn("tailer: fsync checkpoint temp failed", "err", err)
		return
	}
	if err := tmp.Close(); err != nil {
		t.logger.Warn("tailer: close checkpoint temp failed", "err", err)
		return
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		t.logger.Warn("tailer: chmod checkpoint temp failed", "err", err)
		return
	}
	if err := os.Rename(tmpPath, t.statePath); err != nil {
		t.logger.Warn("tailer: rename checkpoint failed", "path", t.statePath, "err", err)
		return
	}
	cleanup = false

	if dirF, err := os.Open(dir); err == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}
}

func (t *podLogTailer) backoffDuration(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 16 {
		shift = 16
	}
	d := t.retryBase << shift
	if d <= 0 || d > t.retryMax {
		d = t.retryMax
	}
	if t.jitter != nil {
		d += t.jitter(d)
	}
	if d > t.retryMax {
		d = t.retryMax
	}
	return d
}

func (t *podLogTailer) discover() {
	pattern := filepath.Join(t.root, "*", "*", "*.log")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.logger.Warn("tailer: glob failed", "pattern", pattern, "err", err)
		return
	}
	seen := make(map[string]struct{}, len(matches))
	t.mu.Lock()
	defer t.mu.Unlock()

	for _, p := range matches {
		meta, ok := parsePodLogPath(t.root, p)
		if !ok || shouldExcludePod(meta) {
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		seen[p] = struct{}{}
		inode := fileInode(info)
		if cur, exists := t.cursors[p]; exists {
			if cur.inode != inode {
				// Rotated file: start at 0 for the new inode while keeping any
				// already-read pending batch from the old inode for retry delivery.
				cur.inode = inode
				cur.ackedOffset = 0
				cur.readOffset = 0
				cur.skipFirstPartial = false
				cur.partial.Reset()
				cur.partialStartOffset = 0
			}
			continue
		}
		var startOffset int64
		var skipPartial bool
		if prev, ok := t.saved[p]; ok && prev.Inode == inode && prev.Offset <= info.Size() {
			startOffset = prev.Offset
		} else if info.Size() > t.initialTail {
			startOffset = info.Size() - t.initialTail
			skipPartial = true
		}
		t.cursors[p] = &fileCursor{
			meta:             meta,
			inode:            inode,
			ackedOffset:      startOffset,
			readOffset:       startOffset,
			skipFirstPartial: skipPartial,
		}
	}

	for p, cur := range t.cursors {
		if _, ok := seen[p]; !ok {
			if cur.pending != nil {
				t.pendingBytes -= cur.pending.bytes
				if t.pendingBytes < 0 {
					t.pendingBytes = 0
				}
			}
			delete(t.cursors, p)
		}
	}
}

func fileInode(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func (t *podLogTailer) buildBatch(meta podMeta, records []zaplogreceiver.LogRecord) *zaplogreceiver.LogBatch {
	return &zaplogreceiver.LogBatch{
		AppName: meta.Service,
		Resource: map[string]string{
			"service.name":           meta.Service,
			"k8s.namespace.name":     meta.Namespace,
			"k8s.pod.name":           meta.Pod,
			"k8s.container.name":     meta.Container,
			"k8s.node.name":          t.nodeName,
			"host.name":              t.nodeName,
			"deployment.environment": "production",
		},
		Records: records,
	}
}

func (t *podLogTailer) pollOnce(ctx context.Context) {
	t.mu.Lock()
	paths := make([]string, 0, len(t.cursors))
	for p := range t.cursors {
		paths = append(paths, p)
	}
	t.mu.Unlock()

	ackedAny := false

	for _, p := range paths {
		if ctx.Err() != nil {
			break
		}
		t.mu.Lock()
		cur := t.cursors[p]
		t.mu.Unlock()
		if cur == nil {
			continue
		}

		// 1. Deliver any retained unacked batch first (strict FIFO per file).
		if cur.pending != nil {
			now := t.now()
			if now.Before(cur.pending.nextRetry) {
				continue
			}
			batch := t.buildBatch(cur.meta, cur.pending.records)
			if err := t.sender(ctx, batch); err != nil {
				cur.pending.attempts++
				t.logger.Warn("tailer: zap log retry failed",
					"service", cur.meta.Service,
					"pod", cur.meta.Pod,
					"attempt", cur.pending.attempts,
					"err", err,
				)
				if cur.pending.attempts >= t.maxRetryAttempts {
					// Evict in-memory buffer to keep memory strictly bounded
					// under 192Mi WITHOUT EVER advancing ackedOffset.
					t.mu.Lock()
					t.pendingBytes -= cur.pending.bytes
					if t.pendingBytes < 0 {
						t.pendingBytes = 0
					}
					if cur.pending.inode == cur.inode {
						cur.readOffset = cur.ackedOffset
						cur.partial.Reset()
						cur.partialStartOffset = 0
					}
					cur.pending = nil
					cur.retryAfter = now.Add(t.retryMax)
					t.mu.Unlock()
				} else {
					cur.pending.nextRetry = now.Add(t.backoffDuration(cur.pending.attempts))
				}
				continue
			}
			// Delivery ACKed: commit ackedOffset ONLY if still on same inode.
			t.mu.Lock()
			if cur.pending.inode == cur.inode && cur.pending.endOffset > cur.ackedOffset {
				cur.ackedOffset = cur.pending.endOffset
			}
			t.pendingBytes -= cur.pending.bytes
			if t.pendingBytes < 0 {
				t.pendingBytes = 0
			}
			cur.pending = nil
			t.mu.Unlock()
			ackedAny = true
		}

		if t.now().Before(cur.retryAfter) {
			continue
		}

		// 2. Read and deliver up to maxBatchesPerPoll fresh batches.
		for batches := 0; batches < maxBatchesPerPoll; batches++ {
			if ctx.Err() != nil {
				break
			}
			records, batchInode, safeEndOffset, batchBytes, more := t.readNextBatch(p, cur)
			if len(records) == 0 {
				// All consumed lines were filtered/dropped and no partial is open:
				// safe to advance ackedOffset so filtered lines are not re-scanned.
				t.mu.Lock()
				if cur.inode == batchInode && cur.partial.Len() == 0 && safeEndOffset > cur.ackedOffset {
					cur.ackedOffset = safeEndOffset
					ackedAny = true
				}
				t.mu.Unlock()
				break
			}

			batch := t.buildBatch(cur.meta, records)
			if err := t.sender(ctx, batch); err != nil {
				now := t.now()
				delay := t.backoffDuration(1)
				t.logger.Warn("tailer: zap log send failed",
					"service", cur.meta.Service,
					"pod", cur.meta.Pod,
					"records", len(records),
					"retry_in", delay.String(),
					"err", err,
				)
				t.mu.Lock()
				// Retain unacked batch if within global memory cap; otherwise
				// rewind readOffset to ackedOffset so memory stays bounded and
				// ackedOffset NEVER advances on error.
				if t.pendingBytes+batchBytes <= t.maxPendingBytes {
					cur.pending = &pendingBatch{
						inode:     batchInode,
						endOffset: safeEndOffset,
						records:   records,
						bytes:     batchBytes,
						attempts:  1,
						nextRetry: now.Add(delay),
					}
					t.pendingBytes += batchBytes
				} else {
					if cur.inode == batchInode {
						cur.readOffset = cur.ackedOffset
						cur.partial.Reset()
						cur.partialStartOffset = 0
					}
					cur.retryAfter = now.Add(delay)
				}
				t.mu.Unlock()
				break
			}

			// Delivery ACKed: advance ackedOffset ONLY AFTER SendLogBatch succeeded.
			t.mu.Lock()
			if cur.inode == batchInode && safeEndOffset > cur.ackedOffset {
				cur.ackedOffset = safeEndOffset
			}
			t.mu.Unlock()
			ackedAny = true

			if !more {
				break
			}
		}
	}

	if ackedAny {
		t.saveState()
	}
}

func estimateRecordBytes(r zaplogreceiver.LogRecord) int {
	// Conservative estimate covering Body + map/struct overhead.
	return len(r.Body) + len(r.TraceID) + len(r.SpanID) + 256
}

// readNextBatch reads at most one batch (maxBatchRecords / maxBatchBytes) from
// cur.readOffset. It NEVER advances cur.ackedOffset — callers commit
// safeEndOffset only after delivery succeeds.
func (t *podLogTailer) readNextBatch(path string, cur *fileCursor) (records []zaplogreceiver.LogRecord, inode uint64, safeEndOffset int64, batchBytes int, more bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, cur.inode, cur.ackedOffset, 0, false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, cur.inode, cur.ackedOffset, 0, false
	}
	inode = fileInode(info)

	t.mu.Lock()
	if inode != cur.inode || info.Size() < cur.readOffset {
		cur.inode = inode
		cur.ackedOffset = 0
		cur.readOffset = 0
		cur.skipFirstPartial = false
		cur.partial.Reset()
		cur.partialStartOffset = 0
	}
	startPos := cur.readOffset
	t.mu.Unlock()

	if info.Size() == startPos {
		return nil, inode, startPos, 0, false
	}
	if _, err := f.Seek(startPos, io.SeekStart); err != nil {
		return nil, inode, startPos, 0, false
	}

	r := bufio.NewReaderSize(f, 32*1024)
	hitLimit := false
	for len(records) < maxBatchRecords && batchBytes < maxBatchBytes {
		lineStart := cur.readOffset
		line, err := r.ReadString('\n')
		if err != nil {
			// Incomplete line at EOF: leave readOffset before it so next poll reads full line.
			break
		}
		cur.readOffset += int64(len(line))
		if cur.skipFirstPartial {
			cur.skipFirstPartial = false
			// If we seeked mid-line on initial tail, discard the broken prefix.
			if _, ok := parseCRILine(strings.TrimRight(line, "\r\n")); !ok {
				continue
			}
		}
		trimmed := strings.TrimRight(line, "\r\n")
		parsed, ok := parseCRILine(trimmed)
		if !ok {
			continue
		}
		if parsed.Partial {
			if cur.partial.Len() == 0 {
				cur.partialStartOffset = lineStart
			}
			if cur.partial.Len() < maxLineBytes {
				cur.partial.WriteString(parsed.Body)
			}
			continue
		}
		if cur.partial.Len() > 0 {
			cur.partial.WriteString(parsed.Body)
			parsed.Body = cur.partial.String()
			cur.partial.Reset()
			cur.partialStartOffset = 0
		}
		if len(parsed.Body) > maxLineBytes {
			parsed.Body = parsed.Body[:maxLineBytes]
		}
		enrichSeverityAndTrace(&parsed)
		if shouldDropRecord(cur.meta, parsed) {
			continue
		}
		rec := zaplogreceiver.LogRecord{
			TimeUnixNs:         parsed.TimeNs,
			ObservedTimeUnixNs: time.Now().UnixNano(),
			Severity:           parsed.Severity,
			SeverityText:       parsed.SevText,
			Body:               parsed.Body,
			TraceID:            parsed.TraceID,
			SpanID:             parsed.SpanID,
			Attributes: map[string]any{
				"log.iostream":       parsed.Stream,
				"k8s.namespace.name": cur.meta.Namespace,
				"k8s.pod.name":       cur.meta.Pod,
				"k8s.container.name": cur.meta.Container,
				"k8s.node.name":      t.nodeName,
			},
		}
		records = append(records, rec)
		batchBytes += estimateRecordBytes(rec)
		if len(records) >= maxBatchRecords || batchBytes >= maxBatchBytes {
			hitLimit = true
			break
		}
	}

	safeEndOffset = cur.readOffset
	if cur.partial.Len() > 0 {
		// Never commit past the start of an incomplete CRI partial sequence.
		safeEndOffset = cur.partialStartOffset
	}
	more = hitLimit && cur.readOffset < info.Size()
	return records, inode, safeEndOffset, batchBytes, more
}

func (t *podLogTailer) Run(ctx context.Context) {
	t.discover()
	t.pollOnce(ctx)
	t.saveState()

	pollTick := time.NewTicker(tailPollInterval)
	discTick := time.NewTicker(tailDiscoverInterval)
	saveTick := time.NewTicker(15 * time.Second)
	defer pollTick.Stop()
	defer discTick.Stop()
	defer saveTick.Stop()

	for {
		select {
		case <-ctx.Done():
			t.saveState()
			return
		case <-discTick.C:
			t.discover()
		case <-pollTick.C:
			t.pollOnce(ctx)
		case <-saveTick.C:
			t.saveState()
		}
	}
}
