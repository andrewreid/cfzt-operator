package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

var _ = Describe("Controller Base", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("TestBaseSetReadyIdempotent", func() {
		tunnel := createTunnel(ctx, "base-ready-idempotent", "base-ready-idempotent")
		base := &Base{Client: k8sClient}

		latest := fetchTunnel(ctx, tunnel.Name)
		Expect(base.SetReady(ctx, latest, &latest.Status.Conditions, latest.Generation, true, ReasonReconciled, "ready")).To(Succeed())
		ready := fetchTunnel(ctx, tunnel.Name)
		resourceVersion := ready.ResourceVersion

		Expect(base.SetReady(ctx, ready, &ready.Status.Conditions, ready.Generation, true, ReasonReconciled, "ready")).To(Succeed())

		again := fetchTunnel(ctx, tunnel.Name)
		Expect(again.ResourceVersion).To(Equal(resourceVersion))
		Expect(meta.FindStatusCondition(again.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
	})

	It("TestCredentialsLoaderTunnelNamespace", func() {
		ensureCredentialsSecret(ctx, "custom-tunnel-creds", testCredsSecretName)
		tunnel := &cfztv1alpha1.CloudflareTunnel{
			Spec: cfztv1alpha1.CloudflareTunnelSpec{
				CredentialsSecretRef: cfztv1alpha1.CredentialsSecretRef{Name: testCredsSecretName},
				Cloudflared:          cfztv1alpha1.CloudflaredSpec{Namespace: "custom-tunnel-creds"},
			},
		}

		accountID, coordinatorToken, err := cloudflare.Load(ctx, k8sClient, credentialsRefFromTunnel(tunnel))

		Expect(err).NotTo(HaveOccurred())
		Expect(accountID).To(Equal("account-1"))
		Expect(coordinatorToken).To(Equal("token-1"))
	})

	It("TestCredentialsLoaderExplicitNamespace", func() {
		const namespace = "custom-policy-creds"
		const name = "policy-credentials"
		ensureNamespace(ctx, namespace)
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			Name: name, Namespace: namespace,
			Data: map[string][]byte{
				testAccountIDKey: []byte("account-1"),
				"customToken":    []byte("token-1"),
			},
		})).To(Succeed())
		policy := &cfztv1alpha1.CloudflareAccessPolicy{
			Spec: cfztv1alpha1.CloudflareAccessPolicySpec{
				CredentialsSecretRef: cfztv1alpha1.AccessPolicyCredentialsSecretRef{
					Name:      name,
					Namespace: namespace,
					Keys:      cfztv1alpha1.CredentialsSecretKeys{CoordinatorToken: "customToken"},
				},
			},
		}

		accountID, coordinatorToken, err := cloudflare.Load(ctx, k8sClient, credentialsRefFromAccessPolicy(policy))

		Expect(err).NotTo(HaveOccurred())
		Expect(accountID).To(Equal("account-1"))
		Expect(coordinatorToken).To(Equal("token-1"))
	})
})

func ensureCredentialsSecret(ctx context.Context, namespace, name string) {
	ensureNamespace(ctx, namespace)
	secret := &corev1.Secret{
		Name: name, Namespace: namespace,
		Data: map[string][]byte{
			testAccountIDKey:        []byte("account-1"),
			testCoordinatorTokenKey: []byte("token-1"),
		},
	}
	err := k8sClient.Create(ctx, secret)
	if errors.IsAlreadyExists(err) {
		current := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, current)).To(Succeed())
		current.Data = secret.Data
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		return
	}
	Expect(err).NotTo(HaveOccurred())
}
