/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
)

var _ = Describe("CloudflareAccessPolicy Controller", func() {
	const credsNamespace = "cfzt-system"
	const testAMRMFA = "mfa"
	const testAMROTP = "otp"
	const providerA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const providerB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	var (
		ctx        context.Context
		fakeCF     *cloudflare.FakeClient
		reconciler *CloudflareAccessPolicyReconciler
		recorder   *record.FakeRecorder
	)

	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, credsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		recorder = record.NewFakeRecorder(1024)
		reconciler = &CloudflareAccessPolicyReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			Recorder:            recorder,
		}
		createCredentials(ctx)
	})

	It("TestAccessPolicyCreate", func() {
		policy := createAccessPolicy(ctx, "create-policy", "")

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).NotTo(BeEmpty())
		ready := meta.FindStatusCondition(got.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		Expect(ready.Reason).To(Equal(ReasonReconciled))

		cfPolicy, err := fakeCF.AccessPolicies().Get(ctx, got.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfPolicy.Name).To(Equal("create-policy-cfzt"))
		Expect(cfPolicy.Decision).To(Equal(testDecisionAllow))
		Expect(cfPolicy.Include).To(HaveLen(1))
		Expect(cfPolicy.Include[0].EmailDomain).To(Equal(testZoneName))
		Expect(got.Status.ObservedRulesHash).To(HavePrefix("sha256:"))
	})

	It("TestAccessPolicyNameAlwaysSuffixed", func() {
		policy := createAccessPolicy(ctx, "create-policy-name", "custom-policy-name")

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).NotTo(BeEmpty())
		cfPolicy, err := fakeCF.AccessPolicies().Get(ctx, got.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfPolicy.Name).To(Equal("custom-policy-name-cfzt"))
	})

	It("TestAccessPolicyIdentitySelectorsResolveAndCorrectDrift", func() {
		fakeCF.AddIdentityProvider(providerA, testKanidmName)
		fakeCF.AddIdentityProvider(providerB, "alternate")
		policy := createAccessPolicy(ctx, "identity-selector-policy", "")
		policy.Spec.Rules = cfztv1alpha1.AccessRules{
			Include: []cfztv1alpha1.AccessRule{{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}}, {EmailDomain: testZoneName}},
			Require: []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMRMFA}},
			Exclude: []cfztv1alpha1.AccessRule{{LoginMethod: &cfztv1alpha1.IdentityProviderRef{UUID: providerB}}},
		}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		current := fetchAccessPolicy(ctx, policy.Name)
		Expect(meta.IsStatusConditionTrue(current.Status.Conditions, ConditionReady)).To(BeTrue())
		initialHash := current.Status.ObservedRulesHash
		id := current.Status.PolicyId
		Expect(id).NotTo(BeEmpty())
		live, err := fakeCF.AccessPolicies().Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(ConsistOf(cloudflare.AccessRule{LoginMethod: providerA}, cloudflare.AccessRule{EmailDomain: testZoneName}))
		Expect(live.Require).To(Equal([]cloudflare.AccessRule{{AuthenticationMethod: testAMRMFA}}))
		Expect(live.Exclude).To(Equal([]cloudflare.AccessRule{{LoginMethod: providerB}}))

		// Equivalent reference forms and list order resolve to the same policy rules.
		current.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{EmailDomain: testZoneName}, {LoginMethod: &cfztv1alpha1.IdentityProviderRef{UUID: providerA}}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.ObservedRulesHash).To(Equal(initialHash))

		_, err = fakeCF.AccessPolicies().Update(ctx, id, cloudflare.AccessPolicyInput{
			Name: live.Name, Decision: live.Decision, Include: live.Include, Exclude: live.Exclude,
			Require: []cloudflare.AccessRule{{AuthenticationMethod: testAMROTP}},
		})
		Expect(err).NotTo(HaveOccurred())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		live, err = fakeCF.AccessPolicies().Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Require).To(Equal([]cloudflare.AccessRule{{AuthenticationMethod: testAMRMFA}}))

		current = fetchAccessPolicy(ctx, policy.Name)
		current.Spec.Rules.Include[1].LoginMethod = &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		fakeCF.AddIdentityProvider(providerA, "former-kanidm")
		fakeCF.AddIdentityProvider(providerB, testKanidmName)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.ObservedRulesHash).NotTo(Equal(initialHash))
		live, err = fakeCF.AccessPolicies().Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Include).To(ContainElement(cloudflare.AccessRule{LoginMethod: providerB}))

		current.Spec.Rules = cfztv1alpha1.AccessRules{Include: []cfztv1alpha1.AccessRule{{EmailDomain: testZoneName}}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		live, err = fakeCF.AccessPolicies().Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(cloudflare.HasIdentitySelectors(live.Include, live.Exclude, live.Require)).To(BeFalse())
	})

	It("TestAccessPolicyIdentitySelectorResolutionFailure", func() {
		policy := createAccessPolicy(ctx, "missing-identity-selector-policy", "")
		policy.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}}}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.PolicyId).To(BeEmpty())
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonPolicyIdentityProviderResolutionFailed))
		Expect(ready.Message).To(ContainSubstring("could not be found"))

		fakeCF.AddIdentityProvider(providerA, testKanidmName)
		fakeCF.AddIdentityProvider(providerB, testKanidmName)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		ready = meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Reason).To(Equal(reasonPolicyIdentityProviderResolutionFailed))
		Expect(ready.Message).To(ContainSubstring("more than one"))
		all, err := fakeCF.AccessPolicies().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(BeEmpty())

		current.Spec.Rules.Include[0].LoginMethod = &cfztv1alpha1.IdentityProviderRef{UUID: providerA}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		Expect(meta.IsStatusConditionTrue(current.Status.Conditions, ConditionReady)).To(BeTrue())
		Expect(current.Status.PolicyId).NotTo(BeEmpty())
	})

	It("TestAccessPolicyIdentitySelectorAdmission", func() {
		policy := createAccessPolicy(ctx, "identity-selector-admission", "")
		for _, decision := range []string{"bypass", "non_identity"} {
			invalid := policy.DeepCopy()
			invalid.Spec.Decision = decision
			invalid.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMRMFA}}
			Expect(k8sClient.Update(ctx, invalid)).To(MatchError(ContainSubstring("require an allow or deny decision")))
		}
		for _, rule := range []cfztv1alpha1.AccessRule{
			{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}, AuthenticationMethod: testAMRMFA},
			{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName, UUID: providerA}},
			{LoginMethod: &cfztv1alpha1.IdentityProviderRef{}},
			{AuthenticationMethod: "contains whitespace"},
		} {
			invalid := policy.DeepCopy()
			invalid.Spec.Rules.Exclude = []cfztv1alpha1.AccessRule{rule}
			Expect(k8sClient.Update(ctx, invalid)).To(MatchError(apierrors.IsInvalid, "IsInvalid"))
		}
		policy.Spec.Decision = "deny"
		policy.Spec.Rules.Exclude = []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMRMFA}}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
	})

	It("TestAccessPolicyIdentityLookupOutagePreservesConfirmedPolicy", func() {
		fakeCF.AddIdentityProvider(providerA, testKanidmName)
		policy := createAccessPolicy(ctx, "transient-identity-lookup-policy", "")
		policy.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{LoginMethod: &cfztv1alpha1.IdentityProviderRef{Name: testKanidmName}}}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		confirmed := fetchAccessPolicy(ctx, policy.Name)
		Expect(meta.IsStatusConditionTrue(confirmed.Status.Conditions, ConditionReady)).To(BeTrue())

		for _, lookupErr := range []error{cloudflare.ErrUnavailable, cloudflare.ErrRateLimited, context.DeadlineExceeded, cloudflare.ErrForbidden} {
			reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
				return failingPolicyIdentityLookup{Client: fakeCF, err: lookupErr}, nil
			}
			result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: policy.Name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(fetchAccessPolicy(ctx, policy.Name).Status).To(Equal(confirmed.Status))
		}

		current := fetchAccessPolicy(ctx, policy.Name)
		current.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMRMFA}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return failingPolicyIdentityLookup{Client: fakeCF, err: cloudflare.ErrForbidden}, nil
		}
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.ObservedGeneration).To(Equal(current.Generation))
		Expect(ready.Message).To(ContainSubstring("could not read Cloudflare identity providers"))

		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		fakeCF.RemoveIdentityProvider(providerA)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.PolicyId).To(Equal(confirmed.Status.PolicyId))
		ready = meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Message).To(ContainSubstring("could not be found"))
	})

	It("TestAccessPolicyIdentityWriteKeepsIDWhenGenerationChanges", func() {
		policy := createAccessPolicy(ctx, "identity-policy-create-race", "")
		policy.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMRMFA}}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		req := reconcile.Request{Name: policy.Name}
		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return interleavedPolicyClient{Client: fakeCF, afterCreate: func() {
				current := fetchAccessPolicy(ctx, policy.Name)
				current.Spec.Rules.Require = []cfztv1alpha1.AccessRule{{AuthenticationMethod: testAMROTP}}
				Expect(k8sClient.Update(ctx, current)).To(Succeed())
			}}, nil
		}
		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		current := fetchAccessPolicy(ctx, policy.Name)
		id := current.Status.PolicyId
		Expect(id).NotTo(BeEmpty())
		Expect(current.Status.ObservedRulesHash).To(BeEmpty())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady)).To(BeNil())

		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current = fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.PolicyId).To(Equal(id))
		Expect(meta.IsStatusConditionTrue(current.Status.Conditions, ConditionReady)).To(BeTrue())
		live, err := fakeCF.AccessPolicies().Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Require).To(Equal([]cloudflare.AccessRule{{AuthenticationMethod: testAMROTP}}))
	})

	It("TestAccessPolicyForeignRefuses", func() {
		_, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{
			Name:     "foreign-policy-cfzt",
			Decision: testDecisionAllow,
			Include:  []cloudflare.AccessRule{{Everyone: true}},
		})
		Expect(err).NotTo(HaveOccurred())

		policy := createAccessPolicy(ctx, "foreign-policy", "")

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).To(BeEmpty())
		ready := meta.FindStatusCondition(got.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonForeignPolicy))

		// Foreign policy untouched.
		all, err := fakeCF.AccessPolicies().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveLen(1))
		Expect(all[0].Name).To(Equal("foreign-policy-cfzt"))
	})

	It("TestAccessPolicyExactMatchOrphanRecovery", func() {
		cfPolicy, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{
			Name:     "recover-policy-cfzt",
			Decision: testDecisionAllow,
			Include:  []cloudflare.AccessRule{{EmailDomain: testZoneName}},
		})
		Expect(err).NotTo(HaveOccurred())
		policy := createAccessPolicy(ctx, "recover-policy", "")

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).To(Equal(cfPolicy.ID))
		Expect(got.Status.ObservedRulesHash).To(HavePrefix("sha256:"))
		Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		expectRecordedEvent(recorder, EventRecoveredAccessPolicy)
	})

	It("TestAccessPolicyFinalizerAddedBeforeCloudflareCreate", func() {
		policy := createAccessPolicy(ctx, "finalizer-first-policy", "")

		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: policy.Name})
		Expect(err).NotTo(HaveOccurred())

		current := fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Finalizers).To(ContainElement(naming.Finalizer))
		policies, err := fakeCF.AccessPolicies().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(policies).To(BeEmpty())
	})

	It("TestAccessPolicyRulesDrift", func() {
		policy := createAccessPolicy(ctx, "drift-policy", "")
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		oldHash := current.Status.ObservedRulesHash
		current.Spec.Rules.Include = []cfztv1alpha1.AccessRule{{EmailDomain: testChangedHostname}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		reconcileAccessPolicy(ctx, reconciler, current.Name)

		updated := fetchAccessPolicy(ctx, current.Name)
		Expect(updated.Status.ObservedRulesHash).NotTo(Equal(oldHash))
		cfPolicy, err := fakeCF.AccessPolicies().Get(ctx, updated.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfPolicy.Include).To(Equal([]cloudflare.AccessRule{{EmailDomain: testChangedHostname}}))
	})

	It("TestAccessPolicyUnsupportedDrift", func() {
		policy := createAccessPolicy(ctx, "unsupported-drift-policy", "")
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		oldHash := current.Status.ObservedRulesHash
		fakeCF.MarkAccessPolicyUnsupported(current.Status.PolicyId)

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		updated := fetchAccessPolicy(ctx, policy.Name)
		ready := meta.FindStatusCondition(updated.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonUnsupportedDrift))
		Expect(updated.Status.ObservedRulesHash).To(Equal(oldHash))
	})

	It("TestAccessPolicyReferencedByNestedApplications", func() {
		policy := createAccessPolicy(ctx, "ref-policy", "")
		first := createPolicyRefExposure(ctx, "ref-one", policy.Name)
		second := createPolicyRefExposure(ctx, "ref-two", policy.Name)
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, first, second)

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.ReferencedByCount).To(Equal(int32(2)))
		Expect(got.Status.ReferencedBy).To(ConsistOf(
			cfztv1alpha1.ReferencedExposure{Namespace: first.Namespace, Name: first.Name, Uid: first.UID},
			cfztv1alpha1.ReferencedExposure{Namespace: second.Namespace, Name: second.Name, Uid: second.UID},
		))
	})

	It("TestAccessPolicyReferencedByDecrements", func() {
		policy := createAccessPolicy(ctx, "ref-decrement-policy", "")
		first := createPolicyRefExposure(ctx, "ref-dec-one", policy.Name)
		second := nativePathExposure("ref-dec-two", first.Spec.TunnelRef.Name)
		second.Spec.Access = cfztv1alpha1.AccessSpec{
			Enabled: true,
			Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
				PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policy.Name},
			}},
		}
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, first, second)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		Expect(fetchAccessPolicy(ctx, policy.Name).Status.ReferencedByCount).To(Equal(int32(2)))

		Expect(k8sClient.Delete(ctx, first)).To(Succeed())
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, second)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.ReferencedByCount).To(Equal(int32(1)))
		Expect(got.Status.ReferencedBy).To(ConsistOf(
			cfztv1alpha1.ReferencedExposure{Namespace: second.Namespace, Name: second.Name, Uid: second.UID},
		))
	})

	It("TestAccessPolicyStaleStatusIDRecreates", func() {
		policy := createAccessPolicy(ctx, "stale-policy", "")
		policy.Status.PolicyId = "missing-policy"
		Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())

		// First pass only adds the finalizer; the second hits the stale ID.
		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: policy.Name})
		Expect(err).NotTo(HaveOccurred())
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: policy.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{RequeueAfter: immediateRequeueDelay}))
		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).NotTo(BeEmpty())
		Expect(got.Status.PolicyId).NotTo(Equal("missing-policy"))
		cfPolicy, err := fakeCF.AccessPolicies().Get(ctx, got.Status.PolicyId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfPolicy.Name).To(Equal("stale-policy-cfzt"))
	})

	It("TestAccessPolicyForeignStatusIDRefuses", func() {
		cfPolicy, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{
			Name:     "actual-foreign-policy",
			Decision: testDecisionAllow,
			Include:  []cloudflare.AccessRule{{Everyone: true}},
		})
		Expect(err).NotTo(HaveOccurred())
		policy := createAccessPolicy(ctx, "foreign-id-policy", "")
		policy.Status.PolicyId = cfPolicy.ID
		Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Status.PolicyId).To(Equal(cfPolicy.ID))
		ready := meta.FindStatusCondition(got.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonForeignPolicy))
	})

	It("TestAccessPolicyFinalizerBlocksForeignStatusID", func() {
		cfPolicy, err := fakeCF.AccessPolicies().Create(ctx, cloudflare.AccessPolicyInput{
			Name:     "actual-foreign-delete",
			Decision: testDecisionAllow,
			Include:  []cloudflare.AccessRule{{Everyone: true}},
		})
		Expect(err).NotTo(HaveOccurred())
		policy := createAccessPolicy(ctx, "foreign-delete-policy", "")
		policy.Finalizers = []string{naming.Finalizer}
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		policy.Status.PolicyId = cfPolicy.ID
		Expect(k8sClient.Status().Update(ctx, policy)).To(Succeed())

		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		got := fetchAccessPolicy(ctx, policy.Name)
		Expect(got.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonForeignPolicy))
		_, err = fakeCF.AccessPolicies().Get(ctx, cfPolicy.ID)
		Expect(err).NotTo(HaveOccurred())
	})

	It("TestAccessPolicyFinalizerBlockedByExposures", func() {
		policy := createAccessPolicy(ctx, "blocked-policy", "")
		ref := createPolicyRefExposure(ctx, "blocked-ref", policy.Name)
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, ref)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, current.Name)

		blocked := fetchAccessPolicy(ctx, policy.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonBlockedByExposures))
	})

	It("TestAccessPolicyFinalizerUnblocks", func() {
		policy := createAccessPolicy(ctx, "unblock-policy", "")
		ref := createPolicyRefExposure(ctx, "unblock-ref", policy.Name)
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, ref)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		policyID := current.Status.PolicyId
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, current.Name)
		Expect(k8sClient.Delete(ctx, ref)).To(Succeed())
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name)
		drainRecordedEvents(recorder)

		reconcileAccessPolicy(ctx, reconciler, current.Name)
		expectRecordedEvent(recorder, EventDeletedAccessPolicy)

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: policy.Name}, &cfztv1alpha1.CloudflareAccessPolicy{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}).Should(Succeed())
		_, err := fakeCF.AccessPolicies().Get(ctx, policyID)
		Expect(err).To(MatchError(cloudflare.ErrNotFound))
	})

	It("reports unconfirmed pending policy cleanup until a retry succeeds", func() {
		policy := createAccessPolicy(ctx, "pending-delete-policy", "")
		request := reconcile.Request{Name: policy.Name}
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return ambiguousPolicyClient{Client: fakeCF}, nil
		}
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(cloudflare.ErrUnavailable))
		current := fetchAccessPolicy(ctx, policy.Name)
		Expect(current.Status.PolicyId).To(BeEmpty())
		Expect(current.Finalizers).To(ContainElements(naming.Finalizer, coordinatorCleanupFinalizer))
		policies, err := fakeCF.AccessPolicies().List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(policies).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(cloudflare.ErrUnavailable))
		blocked := fetchAccessPolicy(ctx, policy.Name)
		Expect(blocked.Finalizers).To(ContainElements(naming.Finalizer, coordinatorCleanupFinalizer))
		Expect(blocked.Status.PolicyId).To(BeEmpty())
		ready := meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(reasonPolicyCleanupPending))
		Expect(ready.Message).To(ContainSubstring("ask the coordinator administrator"))
		Expect(meta.IsStatusConditionTrue(blocked.Status.Conditions, ConditionProgressing)).To(BeTrue())

		// The provider can eventually expose a policy created by the unconfirmed request.
		scope := cloudflare.WithScope(ctx, cloudflare.Scope{Kind: "AccessPolicy", UID: string(policy.UID)})
		staged, err := fakeCF.AccessPolicies().Create(scope, buildAccessPolicyInput(blocked, desiredPolicyName(blocked)))
		Expect(err).NotTo(HaveOccurred())
		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		_, err = fakeCF.AccessPolicies().Get(ctx, staged.ID)
		Expect(err).To(MatchError(cloudflare.ErrNotFound))
		Expect(k8sClient.Get(ctx, request.NamespacedName, &cfztv1alpha1.CloudflareAccessPolicy{})).To(MatchError(apierrors.IsNotFound, "IsNotFound"))
	})

	It("TestAccessPolicyFinalizerMissingCredentialsRequeues", func() {
		policy := createAccessPolicy(ctx, "missing-creds-delete-policy", "")
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		policyID := current.Status.PolicyId
		Expect(policyID).NotTo(BeEmpty())
		Expect(k8sClient.Delete(ctx, &corev1.Secret{Name: testCredsSecretName, Namespace: credsNamespace})).To(Succeed())

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: policy.Name})

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		blocked := fetchAccessPolicy(ctx, policy.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonCredentialsMissing))
		_, err = fakeCF.AccessPolicies().Get(ctx, policyID)
		Expect(err).NotTo(HaveOccurred())

		createCredentials(ctx)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: policy.Name}, &cfztv1alpha1.CloudflareAccessPolicy{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}).Should(Succeed())
	})

	It("TestAccessPolicyFinalizerDeletesUnsupportedDrift", func() {
		policy := createAccessPolicy(ctx, "unsupported-delete-policy", "")
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		current := fetchAccessPolicy(ctx, policy.Name)
		policyID := current.Status.PolicyId
		Expect(policyID).NotTo(BeEmpty())
		fakeCF.MarkAccessPolicyUnsupported(policyID)

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileAccessPolicy(ctx, reconciler, current.Name)

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: policy.Name}, &cfztv1alpha1.CloudflareAccessPolicy{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}).Should(Succeed())
		_, err := fakeCF.AccessPolicies().Get(ctx, policyID)
		Expect(err).To(MatchError(cloudflare.ErrNotFound))
	})

	It("TestAccessPolicyConditionsTransition", func() {
		_ = k8sClient.Delete(ctx, &corev1.Secret{Name: testCredsSecretName, Namespace: credsNamespace})
		policy := createAccessPolicy(ctx, "condition-policy", "")
		ref := createPolicyRefExposure(ctx, "condition-ref", policy.Name)
		waitForIndexedPolicyReferences(ctx, reconciler, policy.Name, ref)

		reconcileAccessPolicy(ctx, reconciler, policy.Name)

		missing := fetchAccessPolicy(ctx, policy.Name)
		Expect(meta.FindStatusCondition(missing.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonCredentialsMissing))
		Expect(missing.Status.ReferencedByCount).To(Equal(int32(1)))
		createCredentials(ctx)
		reconcileAccessPolicy(ctx, reconciler, policy.Name)
		ready := fetchAccessPolicy(ctx, policy.Name)
		Expect(meta.FindStatusCondition(ready.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(meta.FindStatusCondition(ready.Status.Conditions, ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	})
})

type failingPolicyIdentityLookup struct {
	cloudflare.Client
	err error
}

func (f failingPolicyIdentityLookup) IdentityProviders() cloudflare.IdentityProviders {
	return f
}

func (f failingPolicyIdentityLookup) Resolve(context.Context, []cloudflare.IdentityProviderRef) ([]string, error) {
	return nil, f.err
}

type interleavedPolicyClient struct {
	cloudflare.Client
	afterCreate func()
}

func (c interleavedPolicyClient) AccessPolicies() cloudflare.AccessPolicies {
	return interleavedPolicyCreate{AccessPolicies: c.Client.AccessPolicies(), afterCreate: c.afterCreate}
}

type interleavedPolicyCreate struct {
	cloudflare.AccessPolicies
	afterCreate func()
}

func (p interleavedPolicyCreate) Create(ctx context.Context, in cloudflare.AccessPolicyInput) (*cloudflare.AccessPolicy, error) {
	policy, err := p.AccessPolicies.Create(ctx, in)
	if err == nil {
		p.afterCreate()
	}
	return policy, err
}

// Embedding only Client makes the coordinator-only cleanup operation unavailable.
type ambiguousPolicyClient struct {
	cloudflare.Client
}

func (c ambiguousPolicyClient) AccessPolicies() cloudflare.AccessPolicies {
	return ambiguousPolicyCreate{AccessPolicies: c.Client.AccessPolicies()}
}

type ambiguousPolicyCreate struct {
	cloudflare.AccessPolicies
}

func (ambiguousPolicyCreate) Create(context.Context, cloudflare.AccessPolicyInput) (*cloudflare.AccessPolicy, error) {
	return nil, cloudflare.ErrUnavailable
}

func createAccessPolicy(ctx context.Context, name, policyName string) *cfztv1alpha1.CloudflareAccessPolicy {
	policy := &cfztv1alpha1.CloudflareAccessPolicy{
		Name: name,
		Spec: cfztv1alpha1.CloudflareAccessPolicySpec{
			CredentialsSecretRef: cfztv1alpha1.AccessPolicyCredentialsSecretRef{
				Name:      testCredsSecretName,
				Namespace: testCredsNamespace,
			},
			PolicyName: policyName,
			Decision:   testDecisionAllow,
			Rules: cfztv1alpha1.AccessRules{
				Include: []cfztv1alpha1.AccessRule{{EmailDomain: testZoneName}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	return policy
}

func fetchAccessPolicy(ctx context.Context, name string) *cfztv1alpha1.CloudflareAccessPolicy {
	policy := &cfztv1alpha1.CloudflareAccessPolicy{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, policy)).To(Succeed())
	return policy
}

func reconcileAccessPolicy(ctx context.Context, reconciler *CloudflareAccessPolicyReconciler, name string) {
	_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: name})
	Expect(err).NotTo(HaveOccurred())
	current := &cfztv1alpha1.CloudflareAccessPolicy{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, current); err != nil {
		return
	}
	if current.DeletionTimestamp.IsZero() && len(current.Status.Conditions) == 0 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{Name: name})
		Expect(err).NotTo(HaveOccurred())
	}
}

func waitForIndexedPolicyReferences(ctx context.Context, reconciler *CloudflareAccessPolicyReconciler, name string, exposures ...*cfztv1alpha1.CloudflareExposure) {
	GinkgoHelper()
	expected := make([]cfztv1alpha1.ReferencedExposure, 0, len(exposures))
	for _, exposure := range exposures {
		expected = append(expected, cfztv1alpha1.ReferencedExposure{Namespace: exposure.Namespace, Name: exposure.Name, Uid: exposure.UID})
	}
	Eventually(func(g Gomega) {
		refs, err := reconciler.referencedBy(ctx, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(refs).To(ConsistOf(expected))
	}).Should(Succeed())
}

func createPolicyRefExposure(ctx context.Context, name, policyName string) *cfztv1alpha1.CloudflareExposure {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: exposureTestNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:  name + ".example.com",
			TunnelRef: cfztv1alpha1.TunnelRef{Name: "policy-ref-" + policyName},
			Origin: &cfztv1alpha1.OriginSpec{
				Protocol: testProtocolHTTP,
				Host:     name + "." + exposureTestNamespace + ".svc.cluster.local",
				Port:     8096,
			},
			Access: cfztv1alpha1.AccessSpec{
				Enabled: true,
				Applications: []cfztv1alpha1.AccessApplicationTarget{{
					Name:    testRootName,
					Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain(name + ".example.com")},
					Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
						PolicyRef: cfztv1alpha1.AccessPolicyRef{Name: policyName},
					}},
				}},
			},
		},
	}
	Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
	return exposure
}
