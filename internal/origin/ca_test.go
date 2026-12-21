package origin

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

func TestValidateCA(t *testing.T) {
	cert := makeCertificate(t, true)
	multiple := bytes.Join([][]byte{cert, []byte("\r\n"), makeCertificate(t, true)}, nil)
	for _, input := range [][]byte{cert, multiple, bytes.TrimSpace(cert), append(cert, bytes.Repeat([]byte(" "), maxCABundleBytes-len(cert))...)} {
		if err := ValidateCA(input); err != nil {
			t.Fatal(err)
		}
	}

	badDER := &pem.Block{Type: certificateType, Bytes: []byte{1, 2, 3}}
	badHeader := &pem.Block{Type: certificateType, Headers: map[string]string{"Extra": "forbidden"}, Bytes: []byte{1, 2, 3}}
	privateKey := &pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}}
	for name, input := range map[string][]byte{
		"empty":                      nil,
		"whitespace":                 []byte(" \r\n\t"),
		"oversize":                   bytes.Repeat([]byte(" "), maxCABundleBytes+1),
		"invalid DER":                pem.EncodeToMemory(badDER),
		"unexpected header":          pem.EncodeToMemory(badHeader),
		"leaf":                       makeCertificate(t, false),
		"private key":                append(pem.EncodeToMemory(privateKey), cert...),
		"preamble":                   append([]byte("garbage\n"), cert...),
		"postamble":                  append(bytes.Clone(cert), []byte("garbage")...),
		"malformed earlier block":    append([]byte("-----BEGIN CERTIFICATE-----\n??\n"), cert...),
		"malformed last block":       append(bytes.Clone(cert), []byte("-----BEGIN CERTIFICATE-----\n??\n")...),
		"same line block boundaries": append(bytes.TrimSpace(bytes.Clone(cert)), cert...),
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateCA(input); err == nil {
				t.Fatal("accepted an invalid CA bundle")
			}
		})
	}
}

func TestResolveCAUsesSameNamespaceAndHashesExactBytes(t *testing.T) {
	local := makeCertificate(t, true)
	other := makeCertificate(t, true)
	exposure := caExposure()
	reader := fakeCAReader(t,
		&corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: "other",
			Data: map[string]string{defaultCAKey: string(other)},
		},
		&corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: exposure.Namespace,
			Data:       map[string]string{defaultCAKey: string(local)},
			BinaryData: map[string][]byte{"custom.pem": other},
		},
	)
	for _, tc := range []struct {
		key  string
		want []byte
	}{
		{"", local},
		{"custom.pem", other},
	} {
		exposure.Spec.Origin.TLS.CABundleRef.Key = tc.key
		hash, bundle, err := ResolveCA(t.Context(), reader, exposure)
		if err != nil {
			t.Fatal(err)
		}
		if hash != fmt.Sprintf("%x", sha256.Sum256(tc.want)) || !bytes.Equal(bundle, tc.want) {
			t.Fatalf("wrong CA bundle bytes or hash for key %q", tc.key)
		}
	}
}

func TestResolveCAInvalidAndTransientErrors(t *testing.T) {
	exposure := caExposure()
	cert := makeCertificate(t, true)
	now := metav1.Now()
	transient := apierrors.NewServiceUnavailable("try again")
	for _, tc := range []struct {
		name    string
		reader  client.Reader
		invalid bool
	}{
		{"missing from exposure namespace", fakeCAReader(t, &corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: "other",
			Data: map[string]string{defaultCAKey: string(cert)},
		}), true},
		{"missing key", fakeCAReader(t, &corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: exposure.Namespace,
		}), true},
		{"malformed bundle", fakeCAReader(t, &corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: exposure.Namespace,
			Data: map[string]string{defaultCAKey: "bad"},
		}), true},
		{"deleting ConfigMap", fakeCAReader(t, &corev1.ConfigMap{
			Name: testCAConfigMap, Namespace: exposure.Namespace,
			DeletionTimestamp: &now, Finalizers: []string{"example.com/hold"},
			Data: map[string]string{defaultCAKey: string(cert)},
		}), true},
		{"transient API failure", failedCAReader{err: transient}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash, bundle, err := ResolveCA(t.Context(), tc.reader, exposure)
			if err == nil || errors.Is(err, ErrInvalidOrigin) != tc.invalid || hash != "" || bundle != nil {
				t.Fatalf("ResolveCA returned hash=%q, bundle length %d, error=%v", hash, len(bundle), err)
			}
			if !tc.invalid && !apierrors.IsServiceUnavailable(err) {
				t.Fatalf("ResolveCA lost the underlying API error: %v", err)
			}
		})
	}
}

func TestResolveCAValidatesBeforeReading(t *testing.T) {
	exposure := caExposure()
	exposure.Spec.Origin.Host = testServiceAuthority
	if _, _, err := ResolveCA(t.Context(), nil, exposure); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("ResolveCA returned %v, want ErrInvalidOrigin", err)
	}
	exposure.Spec.Origin.Host = testServiceHost
	exposure.Spec.Origin.TLS = nil
	if hash, bundle, err := ResolveCA(t.Context(), nil, exposure); hash != "" || bundle != nil || err != nil {
		t.Fatalf("ResolveCA without CA reference returned hash=%q, bundle length %d, error=%v", hash, len(bundle), err)
	}
}

func caExposure() *cfztv1alpha1.CloudflareExposure {
	return &cfztv1alpha1.CloudflareExposure{
		Name: "exposure", Namespace: "apps",
		Spec: cfztv1alpha1.CloudflareExposureSpec{Origin: &cfztv1alpha1.OriginSpec{
			Protocol: httpsProtocol, Host: testServiceHost, Port: 443,
			TLS: &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: testCAConfigMap}},
		}},
	}
}

func fakeCAReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

type failedCAReader struct {
	client.Reader
	err error
}

func (r failedCAReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func makeCertificate(t *testing.T, ca bool) []byte {
	t.Helper()
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), BasicConstraintsValid: true, IsCA: ca,
		NotAfter: time.Unix(86400, 0), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: certificateType, Bytes: der})
}
