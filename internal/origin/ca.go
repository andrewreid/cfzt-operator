package origin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	defaultCAKey     = "ca.crt"
	maxCABundleBytes = 256 * 1024
	certificateType  = "CERTIFICATE"
)

// ErrInvalidOrigin indicates that the origin or its CA source needs correction.
var ErrInvalidOrigin = errors.New("invalid origin")

// ResolveCA validates the resolved origin and loads any configured CA bundle
// from the exposure's namespace. The digest is calculated over the exact bytes
// returned to the caller.
func ResolveCA(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) (string, []byte, error) {
	o := exposure.Spec.Origin
	if err := Validate(o); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalidOrigin, err)
	}
	if o.TLS == nil || o.TLS.CABundleRef == nil {
		return "", nil, nil
	}
	return ResolveCABundle(ctx, reader, exposure.Namespace, o.TLS.CABundleRef)
}

// CABundleKey returns the effective ConfigMap key for a CA bundle reference.
func CABundleKey(ref *cfztv1alpha1.CABundleRef) string {
	return cmp.Or(ref.Key, defaultCAKey)
}

// ResolveCABundle reads a validated CA bundle reference in the given namespace.
// The digest is calculated over the exact bytes returned to the caller.
func ResolveCABundle(ctx context.Context, reader client.Reader, namespace string, ref *cfztv1alpha1.CABundleRef) (string, []byte, error) {
	key := CABundleKey(ref)
	name := types.NamespacedName{Namespace: namespace, Name: ref.Name}
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, name, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, fmt.Errorf("%w: origin CA ConfigMap %s: %w", ErrInvalidOrigin, name, err)
		}
		return "", nil, fmt.Errorf("origin CA ConfigMap %s not readable: %w", name, err)
	}
	if !cm.DeletionTimestamp.IsZero() {
		return "", nil, fmt.Errorf("%w: origin CA ConfigMap %s is being deleted", ErrInvalidOrigin, name)
	}
	bundle, ok := cm.BinaryData[key]
	if value, found := cm.Data[key]; found {
		bundle, ok = []byte(value), true
	}
	if !ok {
		return "", nil, fmt.Errorf("%w: origin CA ConfigMap %s has no key %q", ErrInvalidOrigin, name, key)
	}
	if err := ValidateCA(bundle); err != nil {
		return "", nil, fmt.Errorf("%w: origin CA ConfigMap %s key %q: %w", ErrInvalidOrigin, name, key, err)
	}
	hash := sha256.Sum256(bundle)
	return hex.EncodeToString(hash[:]), bundle, nil
}

// ValidateCA checks that a bundle consists solely of PEM-encoded CA certificates.
func ValidateCA(bundle []byte) error {
	const whitespace = " \t\r\n"
	if len(bundle) > maxCABundleBytes {
		return errors.New("CA bundle exceeds 256 KiB")
	}
	data := bytes.Trim(bundle, whitespace)
	if len(data) == 0 {
		return errors.New("CA bundle is empty")
	}
	for len(data) > 0 {
		remaining, err := validateCertificateBlock(data)
		if err != nil {
			return err
		}
		data = bytes.TrimLeft(remaining, whitespace)
	}
	return nil
}

func validateCertificateBlock(data []byte) ([]byte, error) {
	const begin = "-----BEGIN " + certificateType + "-----"
	const end = "-----END " + certificateType + "-----"
	payload, remaining, foundEnd := bytes.Cut(data, []byte(end))
	// pem.Decode can skip malformed blocks. Check the start and isolate one
	// block so it must decode exactly the certificate at this position.
	if !foundEnd || !bytes.HasPrefix(payload, []byte(begin)) || bytes.Contains(payload[len(begin):], []byte("-----BEGIN ")) {
		return nil, errors.New("CA bundle must contain only CERTIFICATE PEM blocks")
	}
	tail, next, _ := bytes.Cut(remaining, []byte("\n"))
	if len(bytes.Trim(tail, " \t\r")) != 0 {
		return nil, errors.New("CA bundle has data after a CERTIFICATE PEM block")
	}
	block, rest := pem.Decode(data[:len(data)-len(remaining)])
	if block == nil || block.Type != certificateType || len(block.Headers) != 0 || len(rest) != 0 {
		return nil, errors.New("CA bundle contains an invalid CERTIFICATE PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("CA bundle contains an invalid X.509 certificate")
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, errors.New("CA bundle contains a certificate without CA basic constraints")
	}
	return next, nil
}
