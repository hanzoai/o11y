// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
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

type fileCursor struct {
	meta    podMeta
	inode   uint64
	offset  int64
	partial strings.Builder
}

type savedOffset struct {
	Inode  uint64 `json:"inode"`
	Offset int64  `json:"offset"`
}

// podLogTailer tails /var/log/pods/*/*/*.log and ships batches over ZAP :4318.
type podLogTailer struct {
	root        string
	nodeName    string
	statePath   string
	initialTail int64
	sender      func(context.Context, *zaplogreceiver.LogBatch) error
	logger      *slog.Logger

	mu      sync.Mutex
	cursors map[string]*fileCursor
	saved   map[string]savedOffset
}

func newPodLogTailer(root, nodeName, statePath string, sender func(context.Context, *zaplogreceiver.LogBatch) error, logger *slog.Logger) *podLogTailer {
	t := &podLogTailer{
		root:        root,
		nodeName:    nodeName,
		statePath:   statePath,
		initialTail: defaultInitialTail,
		sender:      sender,
		logger:      logger,
		cursors:     make(map[string]*fileCursor),
		saved:       make(map[string]savedOffset),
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

func (t *podLogTailer) saveState() {
	if t.statePath == "" {
		return
	}
	t.mu.Lock()
	out := make(map[string]savedOffset, len(t.cursors))
	for p, c := range t.cursors {
		out[p] = savedOffset{Inode: c.inode, Offset: c.offset}
	}
	t.mu.Unlock()
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(t.statePath), 0o755)
	tmp := t.statePath + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, t.statePath)
	}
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
				// Rotated file: start at 0 for the new inode.
				cur.inode = inode
				cur.offset = 0
				cur.partial.Reset()
			}
			continue
		}
		var startOffset int64
		if prev, ok := t.saved[p]; ok && prev.Inode == inode && prev.Offset <= info.Size() {
			startOffset = prev.Offset
		} else if info.Size() > t.initialTail {
			startOffset = info.Size() - t.initialTail
		}
		t.cursors[p] = &fileCursor{
			meta:   meta,
			inode:  inode,
			offset: startOffset,
		}
	}

	for p := range t.cursors {
		if _, ok := seen[p]; !ok {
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

func (t *podLogTailer) pollOnce(ctx context.Context) {
	t.mu.Lock()
	paths := make([]string, 0, len(t.cursors))
	for p := range t.cursors {
		paths = append(paths, p)
	}
	t.mu.Unlock()

	for _, p := range paths {
		if ctx.Err() != nil {
			return
		}
		t.mu.Lock()
		cur := t.cursors[p]
		t.mu.Unlock()
		if cur == nil {
			continue
		}
		records := t.readFile(p, cur)
		if len(records) == 0 {
			continue
		}
		for i := 0; i < len(records); i += maxBatchRecords {
			end := min(i+maxBatchRecords, len(records))
			batch := &zaplogreceiver.LogBatch{
				AppName: cur.meta.Service,
				Resource: map[string]string{
					"service.name":           cur.meta.Service,
					"k8s.namespace.name":     cur.meta.Namespace,
					"k8s.pod.name":           cur.meta.Pod,
					"k8s.container.name":     cur.meta.Container,
					"k8s.node.name":          t.nodeName,
					"host.name":              t.nodeName,
					"deployment.environment": "production",
				},
				Records: records[i:end],
			}
			if err := t.sender(ctx, batch); err != nil {
				t.logger.Warn("tailer: zap log send failed", "service", cur.meta.Service, "pod", cur.meta.Pod, "err", err)
			}
		}
	}
}

func (t *podLogTailer) readFile(path string, cur *fileCursor) []zaplogreceiver.LogRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil
	}
	inode := fileInode(info)
	if inode != cur.inode || info.Size() < cur.offset {
		cur.inode = inode
		cur.offset = 0
		cur.partial.Reset()
	}
	if info.Size() == cur.offset {
		return nil
	}
	skipFirstPartial := cur.offset > 0 && cur.partial.Len() == 0 && cur.offset == info.Size()-t.initialTail
	if _, err := f.Seek(cur.offset, io.SeekStart); err != nil {
		return nil
	}

	r := bufio.NewReaderSize(f, 32*1024)
	var out []zaplogreceiver.LogRecord
	const maxReadsPerPoll = 1024
	for len(out) < maxReadsPerPoll {
		line, err := r.ReadString('\n')
		if err != nil {
			// Incomplete line at EOF: leave offset before it so next poll reads full line.
			break
		}
		cur.offset += int64(len(line))
		if skipFirstPartial {
			skipFirstPartial = false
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
			if cur.partial.Len() < maxLineBytes {
				cur.partial.WriteString(parsed.Body)
			}
			continue
		}
		if cur.partial.Len() > 0 {
			cur.partial.WriteString(parsed.Body)
			parsed.Body = cur.partial.String()
			cur.partial.Reset()
		}
		if len(parsed.Body) > maxLineBytes {
			parsed.Body = parsed.Body[:maxLineBytes]
		}
		enrichSeverityAndTrace(&parsed)
		if shouldDropRecord(cur.meta, parsed) {
			continue
		}
		out = append(out, zaplogreceiver.LogRecord{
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
		})
	}
	return out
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
