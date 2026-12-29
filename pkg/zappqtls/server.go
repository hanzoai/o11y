// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

package zappqtls

import (
	"crypto/tls"
	"errors"
)

// StrictServerTLS enforces Pure-PQ mTLS on an isolated copy of the supplied server config.
func StrictServerTLS(in *tls.Config) (*tls.Config, error) {
	if in == nil || in.ClientCAs == nil || len(in.Certificates) == 0 || in.GetConfigForClient != nil || in.GetCertificate != nil {
		return nil, errors.New("zappqtls: Pure-PQ requires trust roots and explicit server identity")
	}
	c := in.Clone()
	for _, cert := range c.Certificates {
		if len(cert.Certificate) == 0 || cert.PrivateKey == nil {
			return nil, errors.New("zappqtls: missing server identity")
		}
		cert.Leaf = nil
		if err := ValidateMLDSACertificate(cert); err != nil {
			return nil, err
		}
	}
	c.MinVersion = tls.VersionTLS13
	c.MaxVersion = tls.VersionTLS13
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.CurvePreferences = []tls.CurveID{tls.MLKEM1024}
	c.SessionTicketsDisabled = true
	prior := c.VerifyConnection
	c.VerifyConnection = func(s tls.ConnectionState) error {
		if err := VerifyPQConnection(s); err != nil {
			return err
		}
		if prior != nil {
			return prior(s)
		}
		return nil
	}
	return c, nil
}
