// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastoretelemetrystore

import (
	"context"
	"net"
	"sync"
	"testing"
)

func TestParseDSNWithZT(t *testing.T) {
	t.Cleanup(func() { RegisterZTDialer(nil) })

	// Non-ZT DSN leaves DialContext nil.
	nonZT, err := parseDSNWithZT("tcp://datastore.hanzo.svc.cluster.local:9010?username=hanzo")
	if err != nil {
		t.Fatalf("parse non-ZT DSN: %v", err)
	}
	if nonZT.DialContext != nil {
		t.Fatal("expected nil DialContext for non-ZT DSN")
	}

	// zt:// DSN normalizes to tcp://datastore.zt:9010 and attaches DialContext.
	for _, raw := range []string{
		"zt://datastore?username=hanzo",
		"tcp://datastore.zt:9010?username=hanzo",
		"tcp+zt://datastore?username=hanzo",
	} {
		opts, err := parseDSNWithZT(raw)
		if err != nil {
			t.Fatalf("parseDSNWithZT(%q): %v", raw, err)
		}
		if opts.DialContext == nil {
			t.Fatalf("parseDSNWithZT(%q): DialContext is nil", raw)
		}
		if len(opts.Addr) != 1 || opts.Addr[0] != "datastore.zt:9010" {
			t.Fatalf("parseDSNWithZT(%q): Addr = %v, want [datastore.zt:9010]", raw, opts.Addr)
		}
		if opts.Auth.Username != "hanzo" {
			t.Fatalf("parseDSNWithZT(%q): Username = %q, want hanzo", raw, opts.Auth.Username)
		}
	}

	// Fail closed without a registered dialer.
	RegisterZTDialer(nil)
	opts, err := parseDSNWithZT("zt://datastore?username=hanzo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opts.DialContext(context.Background(), "datastore.zt:9010"); err == nil {
		t.Fatal("expected fail-closed error when ZT dialer is not registered")
	}

	// Dials via registered dialer.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	var mu sync.Mutex
	var dialed []string
	RegisterZTDialer(func(ctx context.Context, service string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, service)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
	})

	conn, err := opts.DialContext(context.Background(), "datastore.zt:9010")
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "datastore" {
		t.Fatalf("dialed = %v, want [datastore]", dialed)
	}
}
