package health

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/andrewreid/cfzt-operator/internal/origin"
)

// Public roots from cloudflared's tlsconfig/cloudflare_ca.go at
// 18cdfe0a6fc7b72a0702d255a1f984e776ce0498, the revision in test/connector/go.mod.
// Source licensed under the Apache License, Version 2.0.
//
//go:embed cloudflare-origin-ca.pem
var cloudflareOriginRoots []byte

const maxProjectedCABytes = 256 * 1024

func probeTLSConfig(req Request, caDir string) (*tls.Config, error) {
	if req.Origin.Protocol != "https" {
		return nil, nil
	}
	config := &tls.Config{ServerName: req.Origin.Host, MinVersion: tls.VersionTLS12}
	if settings := req.Origin.TLS; settings != nil {
		if settings.ServerName != "" {
			config.ServerName = settings.ServerName
		}
		// Verification can be turned off for this origin by the Exposure author.
		config.InsecureSkipVerify = settings.Verify != nil && !*settings.Verify //nolint:gosec
	}
	if config.InsecureSkipVerify {
		return config, nil
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(cloudflareOriginRoots) {
		return nil, errors.New("embedded Cloudflare origin roots unavailable")
	}
	if req.CAHash != "" {
		bundle, err := loadProjectedCA(caDir, req.CAHash)
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(bundle) {
			return nil, errors.New("projected origin CA unavailable")
		}
	}
	config.RootCAs = pool
	return config, nil
}

func loadProjectedCA(dir, hash string) ([]byte, error) {
	digest, err := hex.DecodeString(hash)
	if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != hash {
		return nil, errors.New("invalid projected CA digest")
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(hash + ".pem")
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxProjectedCABytes {
		return nil, errors.New("invalid projected CA file")
	}
	bundle, err := io.ReadAll(io.LimitReader(file, maxProjectedCABytes+1))
	if err != nil {
		return nil, err
	}
	actual := sha256.Sum256(bundle)
	if hex.EncodeToString(actual[:]) != hash {
		return nil, errors.New("projected CA digest does not match")
	}
	if err := origin.ValidateCA(bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}
