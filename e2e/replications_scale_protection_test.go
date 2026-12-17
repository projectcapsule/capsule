// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	apimeta "github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
)

// A replica count can be written through the scale subresource, which a
// wildcard webhook rule does not match. Protection must cover it like any other
// write to the replicated object, per namespace profile and per tenant.
var _ = Describe("TenantResource scale protection", Label("replications", "namespace", "tenantresource", "scale-protection"), func() {
	const replicated = "replicated"

	type fixture struct {
		tenant    *capsulev1beta2.Tenant
		owner     rbac.UserSpec
		actor     client.Client
		base      string
		protected string
		open      string
		parent    *capsulev1beta2.TenantResource
	}

	var (
		ctx  context.Context
		a, b *fixture
	)

	deployment := func(name string) string {
		return fmt.Sprintf(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":%[1]q},"spec":{"replicas":0,"selector":{"matchLabels":{"app":%[1]q}},"template":{"metadata":{"labels":{"app":%[1]q}},"spec":{"containers":[{"name":"pause","image":"registry.k8s.io/pause:3.10.1"}]}}}}`, name)
	}

	block := func(namespace string, protect bool) capsulev1beta2.ResourceSpec {
		return capsulev1beta2.ResourceSpec{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace}},
			Policy:            &apiruntime.ResourceReplicationPolicy{Protect: new(protect)},
			RawItems:          []capsulev1beta2.RawExtension{{Raw: []byte(deployment(replicated))}},
		}
	}

	// Every item must be applied under the policy of its namespace profile
	// before an admission decision is tested against it.
	reconciled := func(f *fixture, protection map[string]bool) {
		Eventually(func(g Gomega) {
			current := &capsulev1beta2.TenantResource{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.parent), current)).To(Succeed())
			g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
			g.Expect(current.Status.ProcessedItems).To(HaveLen(len(protection)))
			for _, item := range current.Status.ProcessedItems {
				g.Expect(item.Status).To(Equal(metav1.ConditionTrue), item.Message)
				g.Expect(item.LastApply.IsZero()).To(BeFalse())
				g.Expect(item.Policy).NotTo(BeNil())
				g.Expect(protection).To(HaveKeyWithValue(item.Namespace, item.Policy.IsProtected()))
			}
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}

	newFixture := func(prefix string, open bool) *fixture {
		f := &fixture{
			owner:     rbac.UserSpec{Name: prefix + "-owner", Kind: rbac.OwnerKind("User")},
			base:      prefix + "-system",
			protected: prefix + "-protected",
		}
		f.actor = impersonationClient(f.owner.Name, withDefaultGroups([]string{f.owner.Name}))
		f.tenant = &capsulev1beta2.Tenant{
			Name:   prefix,
			Labels: map[string]string{"env": "e2e"},
			Spec:   capsulev1beta2.TenantSpec{Owners: rbac.OwnerListSpec{{UserSpec: f.owner}}},
		}
		EventuallyCreation(func() error {
			f.tenant.ResourceVersion = ""

			return k8sClient.Create(ctx, f.tenant)
		}).Should(Succeed())
		TenantReady(f.tenant, metav1.ConditionTrue, defaultTimeoutInterval)

		namespaces := []string{f.base, f.protected}
		resources := []capsulev1beta2.ResourceSpec{block(f.protected, true)}
		protection := map[string]bool{f.protected: true}
		if open {
			f.open = prefix + "-open"
			namespaces = append(namespaces, f.open)
			resources = append(resources, block(f.open, false))
			protection[f.open] = false
		}

		for _, name := range namespaces {
			ns := NewNamespace(name, map[string]string{apimeta.TenantLabel: f.tenant.GetName()})
			NamespaceCreation(ns, f.owner, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(f.tenant, ns).Should(Succeed())
		}

		ensureServiceAccount(f.base, "default")
		for _, name := range namespaces[1:] {
			binding := &rbacv1.RoleBinding{
				Name: "e2e-scale-replication", Namespace: name,
				Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: f.base}},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"},
			}
			EventuallyCreation(func() error {
				binding.ResourceVersion = ""

				return k8sClient.Create(ctx, binding)
			}).Should(Succeed())
		}

		f.parent = &capsulev1beta2.TenantResource{Name: "scale-protection", Namespace: f.base, Spec: capsulev1beta2.TenantResourceSpec{TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{
			ResyncPeriod: resyncPeriod,
			Resources:    resources,
		}}}
		Expect(k8sClient.Create(ctx, f.parent)).To(Succeed())
		reconciled(f, protection)

		return f
	}

	// A dry run exercises admission without taking field ownership of the
	// replica count away from the replication.
	scale := func(actor client.Client, namespace, name string, replicas int32, opts ...client.SubResourceUpdateOption) error {
		target := &appsv1.Deployment{Name: name, Namespace: namespace}

		current := &autoscalingv1.Scale{}
		if err := actor.SubResource("scale").Get(ctx, target, current); err != nil {
			return err
		}

		current.Spec.Replicas = replicas

		return actor.SubResource("scale").Update(ctx, target, append(opts, client.WithSubResourceBody(current))...)
	}

	denied := func(actor client.Client, namespace, reason string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			err := scale(actor, namespace, replicated, 3)
			if err == nil {
				Fail("a scale write on a protected replica succeeded")
			}

			g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), fmt.Sprint(err))
			g.Expect(err).To(MatchError(ContainSubstring(reason)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}

	replicas := func(namespace, name string) int32 {
		GinkgoHelper()
		current := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, current)).To(Succeed())

		return ptr.Deref(current.Spec.Replicas, -1)
	}

	BeforeEach(func() {
		ctx = context.Background()
		prefix := "e2e-trs-" + rand.String(6)
		a = newFixture(prefix+"-a", true)
		b = newFixture(prefix+"-b", false)
	})

	AfterEach(func() {
		for _, f := range []*fixture{a, b} {
			if f == nil {
				continue
			}

			cleanupTenantResourcesWithDefaultServiceAccount(ctx, f.base)

			for _, ns := range []string{f.base, f.protected, f.open} {
				if ns != "" {
					DeleteNamespaceInBackground(ctx, ns)
				}
			}

			DeleteInBackground(f.tenant)
		}
	})

	It("denies scale writes on protected replicas only", func() {
		const reason = "is managed by a tenant capsule replication"

		By("rejecting the owner's scale write on the protected replica")
		denied(a.actor, a.protected, reason)
		Expect(replicas(a.protected, replicated)).To(BeZero())

		By("rejecting the equivalent main-resource write for the same reason")
		target := &appsv1.Deployment{Name: replicated, Namespace: a.protected}
		err := a.actor.Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":3}}`)))
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), fmt.Sprint(err))
		Expect(err).To(MatchError(ContainSubstring(reason)))
		Expect(replicas(a.protected, replicated)).To(BeZero())

		By("admitting the replication's own service account")
		runner := impersonationClient(serviceAccountUsername(a.base, "default"), serviceAccountGroups(a.base))
		Eventually(func() error {
			return scale(runner, a.protected, replicated, 3, client.DryRunAll)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("leaving the unprotected profile of the same tenant scalable")
		Eventually(func() error {
			return scale(a.actor, a.open, replicated, 3, client.DryRunAll)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("leaving the owner's own workload next to the protected replica scalable")
		own := &appsv1.Deployment{}
		Expect(json.Unmarshal([]byte(deployment("own")), own)).To(Succeed())
		own.Namespace = a.protected
		EventuallyCreation(func() error {
			own.ResourceVersion = ""

			return a.actor.Create(ctx, own)
		}).Should(Succeed())
		Eventually(func() error {
			return scale(a.actor, a.protected, "own", 2)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(replicas(a.protected, "own")).To(BeEquivalentTo(2))

		By("keeping the replication healthy: no scale write took over the replica count")
		reconciled(a, map[string]bool{a.protected: true, a.open: false})
		reconciled(b, map[string]bool{b.protected: true})
	})

	It("isolates tenants and follows policy changes", func() {
		By("enforcing each tenant's own replication")
		denied(a.actor, a.protected, "scale-protection/"+a.base)
		denied(b.actor, b.protected, "scale-protection/"+b.base)

		By("keeping another tenant's owner out through authorization")
		err := scale(b.actor, a.protected, replicated, 3)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), fmt.Sprint(err))
		Expect(err).NotTo(MatchError(ContainSubstring("capsule replication")))
		Expect(replicas(a.protected, replicated)).To(BeZero())

		By("releasing tenant A's replica once its policy stops protecting it")
		setProtection := func(protect bool) {
			Eventually(func() error {
				current := &capsulev1beta2.TenantResource{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a.parent), current); err != nil {
					return err
				}

				current.Spec.Resources[0].Policy.Protect = new(protect)

				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			reconciled(a, map[string]bool{a.protected: protect, a.open: false})
		}
		setProtection(false)
		Eventually(func() error {
			return scale(a.actor, a.protected, replicated, 3, client.DryRunAll)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("leaving tenant B protected throughout")
		denied(b.actor, b.protected, "scale-protection/"+b.base)
		Expect(replicas(b.protected, replicated)).To(BeZero())

		By("protecting tenant A's replica again")
		setProtection(true)
		denied(a.actor, a.protected, "scale-protection/"+a.base)
		Expect(replicas(a.protected, replicated)).To(BeZero())
	})
})
