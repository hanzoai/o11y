// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

// Command o11y-agent is Hanzo's native, zero-third-party observability node
// agent (BSD-3-Clause, static Go on oci.hanzo.ai/hanzoai/os:static).
//
// It unifies all three observability signals onto hanzo-o11y's ZAP ingest:
//  1. CRI pod log tailer (/var/log/pods/*/*/*.log) -> ZAP :4318 (event.log)
//  2. Linux node/host metrics (statfs + /proc + PSI) -> ZAP :4319 (event.metric)
//  3. Standard OTLP/HTTP receiver (:4318, proto+JSON) -> ZAP :4317/:4318/:4319
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	start := time.Now()

	hostname, _ := os.Hostname()
	nodeName := envOr("K8S_NODE_NAME", hostname)
	spansAddr := envOr("O11Y_ZAP_SPANS_ADDR", "o11y-ingest:4317")
	logsAddr := envOr("O11Y_ZAP_LOGS_ADDR", "o11y-ingest:4318")
	metricsAddr := envOr("O11Y_ZAP_METRICS_ADDR", "o11y-ingest:4319")
	otlpListen := envOr("O11Y_OTLP_HTTP_LISTEN", ":4318")
	healthListen := envOr("O11Y_HEALTH_LISTEN", ":13133")
	podLogsDir := envOr("O11Y_POD_LOGS_DIR", "/var/log/pods")
	hostfsRoot := envOr("O11Y_HOSTFS_ROOT", "/hostfs")
	procRoot := envOr("O11Y_PROC_ROOT", "/proc")
	checkpointPath := os.Getenv("O11Y_CHECKPOINT_PATH")
	if checkpointPath == "" {
		checkpointPath = envOr("O11Y_STATE_PATH", "/var/lib/o11y-agent/offsets.json")
	}

	metricsInterval := 30 * time.Second
	if raw := os.Getenv("O11Y_METRICS_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= 5*time.Second {
			metricsInterval = d
		}
	}

	serverName := os.Getenv("O11Y_TLS_SERVER_NAME")
	if serverName == "" {
		serverName = envOr("HANZO_ZAP_TLS_SERVER_NAME", "o11y-ingest")
	}

	tlsCfg, err := loadClientPQTLS(tlsClientOptions{
		CAPath:                 os.Getenv("O11Y_TLS_CA"),
		CertPath:               os.Getenv("O11Y_TLS_CERT"),
		KeyPath:                os.Getenv("O11Y_TLS_KEY"),
		ServerName:             serverName,
		TargetAddrs:            []string{spansAddr, logsAddr, metricsAddr},
		AllowPlaintextLoopback: envBool("O11Y_ALLOW_PLAINTEXT_LOOPBACK"),
		InsecurePlaintext:      envBool("O11Y_INSECURE_PLAINTEXT"),
		Logger:                 logger,
	})
	if err != nil {
		logger.Error("failed to initialize Pure-PQ ZAP mTLS", "err", err)
		os.Exit(1)
	}

	client := newZAPClient(nodeName, spansAddr, logsAddr, metricsAddr, tlsCfg, logger)
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var wg sync.WaitGroup

	if podLogsDir != "disabled" {
		tailer := newPodLogTailer(podLogsDir, nodeName, checkpointPath, client.SendLogs, logger)
		wg.Add(1)
		go func() {
			defer wg.Done()
			tailer.Run(ctx)
		}()
	}

	collector := newHostMetricsCollector(nodeName, hostfsRoot, procRoot, metricsInterval, client, logger)
	wg.Add(1)
	go func() {
		defer wg.Done()
		collector.Run(ctx)
	}()

	var otlpSrv *http.Server
	if !isDisabled(otlpListen) {
		otlpSrv = &http.Server{
			Addr:              otlpListen,
			Handler:           newOTLPHandler(client, logger),
			ReadHeaderTimeout: 10 * time.Second,
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := otlpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("otlp http listener error", "addr", otlpListen, "err", err)
			}
		}()
	}
	healthSrv := &http.Server{
		Addr:              healthListen,
		Handler:           newHealthHandler(nodeName, start, checkpointPath, client),
		ReadHeaderTimeout: 5 * time.Second,
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := healthSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("health listener error", "addr", healthListen, "err", err)
		}
	}()

	logger.Info("hanzo o11y-agent started",
		"node", nodeName,
		"zap_spans", spansAddr,
		"zap_logs", logsAddr,
		"zap_metrics", metricsAddr,
		"otlp_http", otlpListen,
		"health", healthListen,
		"pod_logs", podLogsDir,
		"checkpoint", checkpointPath,
		"pq_tls", tlsCfg != nil,
	)

	<-ctx.Done()
	logger.Info("hanzo o11y-agent shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if otlpSrv != nil {
		_ = otlpSrv.Shutdown(shutCtx)
	}
	_ = healthSrv.Shutdown(shutCtx)
	wg.Wait()
}

func isDisabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "disabled", "off", "none", "false":
		return true
	default:
		return false
	}
}
