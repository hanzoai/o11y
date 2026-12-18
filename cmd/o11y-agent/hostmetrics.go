// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bufio"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/o11y/pkg/zapmetricreceiver"
)

type cpuTimes struct {
	total uint64
	idle  uint64
}

type hostMetricsCollector struct {
	nodeName   string
	hostfsRoot string
	procRoot   string
	interval   time.Duration
	client     *zapClient
	logger     *slog.Logger

	prevCPU   cpuTimes
	hasCPU    bool
	startTime time.Time
}

func newHostMetricsCollector(nodeName, hostfsRoot, procRoot string, interval time.Duration, client *zapClient, logger *slog.Logger) *hostMetricsCollector {
	return &hostMetricsCollector{
		nodeName:   nodeName,
		hostfsRoot: hostfsRoot,
		procRoot:   procRoot,
		interval:   interval,
		client:     client,
		logger:     logger,
		startTime:  time.Now(),
	}
}

func f64Ptr(v float64) *float64 { return &v }

func (h *hostMetricsCollector) collect() *zapmetricreceiver.MetricBatch {
	nowNs := time.Now().UnixNano()
	var families []zapmetricreceiver.MetricFamily

	// 1. Filesystem utilization & k8s.node.filesystem.{usage,capacity}
	// Feeds NodeDiskNearlyFull, NodeDiskCritical, NodeDiskCriticalBareMetal85.
	var fsUtilMetrics []zapmetricreceiver.Metric
	var fsUsageMetrics []zapmetricreceiver.Metric
	var fsCapMetrics []zapmetricreceiver.Metric

	mounts := []struct {
		label string
		path  string
	}{
		{"/", h.hostfsRoot},
		{"/var/lib/rancher/k3s/storage", filepath.Join(h.hostfsRoot, "var/lib/rancher/k3s/storage")},
	}
	for _, m := range mounts {
		used, total, ok := statFS(m.path)
		if !ok || total == 0 {
			continue
		}
		util := float64(used) / float64(total)
		fsUtilMetrics = append(fsUtilMetrics, zapmetricreceiver.Metric{
			Labels: map[string]string{
				"k8s.node.name": h.nodeName,
				"mountpoint":    m.label,
			},
			Value: f64Ptr(util),
		})
		if m.label == "/" {
			fsUsageMetrics = append(fsUsageMetrics, zapmetricreceiver.Metric{
				Labels: map[string]string{"k8s.node.name": h.nodeName, "mountpoint": "/"},
				Value:  f64Ptr(float64(used)),
			})
			fsCapMetrics = append(fsCapMetrics, zapmetricreceiver.Metric{
				Labels: map[string]string{"k8s.node.name": h.nodeName, "mountpoint": "/"},
				Value:  f64Ptr(float64(total)),
			})
		}
	}
	if len(fsUtilMetrics) > 0 {
		families = append(families, zapmetricreceiver.MetricFamily{
			Name:    "system.filesystem.utilization",
			Help:    "Fraction of filesystem space used (0..1)",
			Type:    "gauge",
			Metrics: fsUtilMetrics,
		})
	}
	if len(fsUsageMetrics) > 0 {
		families = append(families,
			zapmetricreceiver.MetricFamily{
				Name:    "k8s.node.filesystem.usage",
				Help:    "Node root filesystem bytes used",
				Type:    "gauge",
				Metrics: fsUsageMetrics,
			},
			zapmetricreceiver.MetricFamily{
				Name:    "k8s.node.filesystem.capacity",
				Help:    "Node root filesystem capacity bytes",
				Type:    "gauge",
				Metrics: fsCapMetrics,
			},
		)
	}

	// 2. Linux PSI stalls (/proc/pressure/{cpu,memory,io}) — feeds NodePSIStall.
	var psiSome []zapmetricreceiver.Metric
	var psiFull []zapmetricreceiver.Metric
	for _, res := range []string{"cpu", "memory", "io"} {
		someAvg10, fullAvg10, hasSome, hasFull := readPSIFile(filepath.Join(h.procRoot, "pressure", res))
		if hasSome {
			psiSome = append(psiSome, zapmetricreceiver.Metric{
				Labels: map[string]string{"k8s.node.name": h.nodeName, "resource": res},
				Value:  f64Ptr(someAvg10 / 100.0),
			})
		}
		if hasFull {
			psiFull = append(psiFull, zapmetricreceiver.Metric{
				Labels: map[string]string{"k8s.node.name": h.nodeName, "resource": res},
				Value:  f64Ptr(fullAvg10 / 100.0),
			})
		}
	}
	if len(psiSome) > 0 {
		families = append(families, zapmetricreceiver.MetricFamily{
			Name:    "system.linux.psi.some.avg10",
			Help:    "Linux PSI some avg10 ratio (0..1)",
			Type:    "gauge",
			Metrics: psiSome,
		})
	}
	if len(psiFull) > 0 {
		families = append(families, zapmetricreceiver.MetricFamily{
			Name:    "system.linux.psi.full.avg10",
			Help:    "Linux PSI full avg10 ratio (0..1)",
			Type:    "gauge",
			Metrics: psiFull,
		})
	}

	// 3. CPU utilization (/proc/stat)
	if cur, ok := readProcStat(filepath.Join(h.procRoot, "stat")); ok {
		if h.hasCPU && cur.total > h.prevCPU.total {
			dt := float64(cur.total - h.prevCPU.total)
			di := float64(cur.idle - h.prevCPU.idle)
			util := (dt - di) / dt
			if util < 0 {
				util = 0
			}
			if util > 1 {
				util = 1
			}
			families = append(families, zapmetricreceiver.MetricFamily{
				Name: "system.cpu.utilization",
				Help: "Host CPU utilization ratio (0..1)",
				Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{
					Labels: map[string]string{"k8s.node.name": h.nodeName},
					Value:  f64Ptr(util),
				}},
			})
		}
		h.prevCPU = cur
		h.hasCPU = true
	}

	// 4. Memory (/proc/meminfo)
	if usedBytes, totalBytes, ok := readMemInfo(filepath.Join(h.procRoot, "meminfo")); ok && totalBytes > 0 {
		families = append(families,
			zapmetricreceiver.MetricFamily{
				Name: "system.memory.utilization",
				Help: "Host memory utilization ratio (0..1)",
				Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{
					Labels: map[string]string{"k8s.node.name": h.nodeName},
					Value:  f64Ptr(float64(usedBytes) / float64(totalBytes)),
				}},
			},
			zapmetricreceiver.MetricFamily{
				Name: "system.memory.usage",
				Help: "Host memory used bytes",
				Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{
					Labels: map[string]string{"k8s.node.name": h.nodeName},
					Value:  f64Ptr(float64(usedBytes)),
				}},
			},
			zapmetricreceiver.MetricFamily{
				Name: "system.memory.limit",
				Help: "Host total memory bytes",
				Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{
					Labels: map[string]string{"k8s.node.name": h.nodeName},
					Value:  f64Ptr(float64(totalBytes)),
				}},
			},
		)
	}

	// 5. Load averages (/proc/loadavg)
	if l1, l5, l15, ok := readLoadAvg(filepath.Join(h.procRoot, "loadavg")); ok {
		families = append(families,
			zapmetricreceiver.MetricFamily{
				Name: "system.cpu.load_average.1m", Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{Labels: map[string]string{"k8s.node.name": h.nodeName}, Value: f64Ptr(l1)}},
			},
			zapmetricreceiver.MetricFamily{
				Name: "system.cpu.load_average.5m", Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{Labels: map[string]string{"k8s.node.name": h.nodeName}, Value: f64Ptr(l5)}},
			},
			zapmetricreceiver.MetricFamily{
				Name: "system.cpu.load_average.15m", Type: "gauge",
				Metrics: []zapmetricreceiver.Metric{{Labels: map[string]string{"k8s.node.name": h.nodeName}, Value: f64Ptr(l15)}},
			},
		)
	}

	// 6. Agent self-observability
	nodeLbl := map[string]string{"k8s.node.name": h.nodeName}
	families = append(families,
		zapmetricreceiver.MetricFamily{
			Name: "o11y_agent_up", Type: "gauge",
			Metrics: []zapmetricreceiver.Metric{{Labels: nodeLbl, Value: f64Ptr(1)}},
		},
		zapmetricreceiver.MetricFamily{
			Name: "o11y_agent_logs_sent_total", Type: "counter",
			Metrics: []zapmetricreceiver.Metric{{Labels: nodeLbl, Value: f64Ptr(float64(h.client.logs.sent.Load()))}},
		},
		zapmetricreceiver.MetricFamily{
			Name: "o11y_agent_spans_sent_total", Type: "counter",
			Metrics: []zapmetricreceiver.Metric{{Labels: nodeLbl, Value: f64Ptr(float64(h.client.spans.sent.Load()))}},
		},
		zapmetricreceiver.MetricFamily{
			Name: "o11y_agent_metrics_sent_total", Type: "counter",
			Metrics: []zapmetricreceiver.Metric{{Labels: nodeLbl, Value: f64Ptr(float64(h.client.metrics.sent.Load()))}},
		},
	)

	return &zapmetricreceiver.MetricBatch{
		AppName: "o11y-agent",
		Resource: map[string]string{
			"service.name":           "o11y-agent",
			"k8s.node.name":          h.nodeName,
			"host.name":              h.nodeName,
			"deployment.environment": "production",
		},
		TimestampNs: nowNs,
		Families:    families,
	}
}

func (h *hostMetricsCollector) Run(ctx context.Context) {
	// Prime CPU baseline, then immediately push initial batch.
	if cur, ok := readProcStat(filepath.Join(h.procRoot, "stat")); ok {
		h.prevCPU = cur
		h.hasCPU = true
	}
	if err := h.client.SendMetrics(ctx, h.collect()); err != nil {
		h.logger.Warn("hostmetrics: initial send failed", "err", err)
	}

	tick := time.NewTicker(h.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := h.client.SendMetrics(ctx, h.collect()); err != nil {
				h.logger.Warn("hostmetrics: send failed", "err", err)
			}
		}
	}
}

func readPSIFile(path string) (someAvg10, fullAvg10 float64, hasSome, hasFull bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false, false
	}
	return parsePSI(string(raw))
}

func parsePSI(content string) (someAvg10, fullAvg10 float64, hasSome, hasFull bool) {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		for _, kv := range fields[1:] {
			if strings.HasPrefix(kv, "avg10=") {
				v, err := strconv.ParseFloat(strings.TrimPrefix(kv, "avg10="), 64)
				if err != nil {
					continue
				}
				switch fields[0] {
				case "some":
					someAvg10, hasSome = v, true
				case "full":
					fullAvg10, hasFull = v, true
				}
			}
		}
	}
	return
}

func readProcStat(path string) (cpuTimes, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return cpuTimes{}, false
	}
	return parseProcStat(string(raw))
}

func parseProcStat(content string) (cpuTimes, bool) {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 4 {
			return cpuTimes{}, false
		}
		var total, idle uint64
		for i, f := range fields {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				continue
			}
			total += v
			if i == 3 || i == 4 { // idle + iowait
				idle += v
			}
		}
		return cpuTimes{total: total, idle: idle}, true
	}
	return cpuTimes{}, false
}

func readMemInfo(path string) (usedBytes, totalBytes uint64, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	return parseMemInfo(string(raw))
}

func parseMemInfo(content string) (usedBytes, totalBytes uint64, ok bool) {
	var totalKB, availKB, freeKB uint64
	var hasAvail bool
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availKB = v
			hasAvail = true
		case "MemFree:":
			freeKB = v
		}
	}
	if totalKB == 0 {
		return 0, 0, false
	}
	if !hasAvail {
		availKB = freeKB
	}
	if availKB > totalKB {
		availKB = totalKB
	}
	return (totalKB - availKB) * 1024, totalKB * 1024, true
}

func readLoadAvg(path string) (l1, l5, l15 float64, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 3 {
		return 0, 0, 0, false
	}
	l1, err1 := strconv.ParseFloat(fields[0], 64)
	l5, err2 := strconv.ParseFloat(fields[1], 64)
	l15, err3 := strconv.ParseFloat(fields[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return l1, l5, l15, true
}
