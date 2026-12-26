// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastoretelemetrystore

import (
	"context"
	"errors"
	"net"
	neturl "net/url"
	"strings"
	"sync"

	datastore "github.com/hanzo-ds/go"
)

// ZTDialFunc dials a logical Hanzo Zero Trust (hanzozt) service name (e.g.
// "datastore") over the process's shared fabric context.
type ZTDialFunc func(ctx context.Context, service string) (net.Conn, error)

var (
	ztDialMu      sync.RWMutex
	defaultZTDial ZTDialFunc
)

// RegisterZTDialer registers the process-wide Hanzo Zero Trust fabric dialer
// used whenever a datastore DSN addresses a logical ZT service
// ("zt://datastore?...", "tcp://datastore.zt:9010?...", or "http://datastore-http.zt:8123").
func RegisterZTDialer(fn ZTDialFunc) {
	ztDialMu.Lock()
	defaultZTDial = fn
	ztDialMu.Unlock()
}

func registeredZTDialer() ZTDialFunc {
	ztDialMu.RLock()
	fn := defaultZTDial
	ztDialMu.RUnlock()
	return fn
}

func parseDSNWithZT(raw string) (*datastore.Options, error) {
	cleaned, defPort, forceTLS, tlsParams := extractDSNTLSParams(raw)
	norm, svc, isZT := normalizeZTDSN(cleaned, defPort)
	opts, err := datastore.ParseDSN(norm)
	if err != nil {
		return nil, err
	}
	if isZT {
		opts.DialContext = func(ctx context.Context, addr string) (net.Conn, error) {
			fn := registeredZTDialer()
			if fn == nil {
				return nil, errors.New("datastoretelemetrystore: zt:// dialer not registered (call RegisterZTDialer)")
			}
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			target := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".zt")
			if target == "" {
				target = svc
			}
			return fn(ctx, target)
		}
	}
	if err := configurePurePQTLS(raw, opts, forceTLS, tlsParams); err != nil {
		return nil, err
	}
	return opts, nil
}

func normalizeZTDSN(raw, defaultPort string) (normalized, service string, isZT bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.Contains(trimmed, "://") {
		return raw, "", false
	}
	u, err := neturl.Parse(trimmed)
	if err != nil {
		return raw, "", false
	}
	schemeLower := strings.ToLower(u.Scheme)
	explicitZT := false
	for _, tok := range strings.Split(schemeLower, "+") {
		if tok == "zt" {
			explicitZT = true
			break
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return raw, "", false
	}
	var svc string
	if strings.HasSuffix(host, ".zt") {
		svc = strings.TrimSuffix(host, ".zt")
	} else if explicitZT {
		svc = host
	} else {
		return raw, "", false
	}
	if svc == "" {
		return raw, "", false
	}
	if explicitZT {
		parts := strings.Split(schemeLower, "+")
		kept := make([]string, 0, len(parts))
		for _, p := range parts {
			if p != "" && p != "zt" {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			u.Scheme = "tcp"
		} else {
			u.Scheme = strings.Join(kept, "+")
		}
	}
	port := u.Port()
	if port == "" {
		if defaultPort != "" {
			port = defaultPort
		} else if u.Scheme == "https" {
			port = portHTTPS
		} else if u.Scheme == "http" {
			port = portHTTP
		} else {
			port = portNativePlain
		}
	}
	u.Host = net.JoinHostPort(svc+".zt", port)
	return u.String(), svc, true
}
