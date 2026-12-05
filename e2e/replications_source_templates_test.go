// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/template"
)

func exerciseTenantResourceSourceTemplates(tnt *capsulev1beta2.Tenant, source string, targets []string, owner rbac.UserSpec) {
	GinkgoHelper()
	ctx := context.Background()
	actor := impersonationClient(owner.Name, withDefaultGroups(nil))
	other := &capsulev1beta2.Tenant{Name: tnt.Name + "-other", Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantSpec{
		Owners: rbac.OwnerListSpec{{Name: tnt.Name + "-other-owner", Kind: rbac.UserOwner}},
	}}
	Expect(k8sClient.Create(ctx, other)).To(Succeed())
	DeferCleanup(DeleteInBackground, other)
	TenantReadyTrue(other)
	foreign := NewNamespace(tnt.Name+"-outside", map[string]string{meta.TenantLabel: other.Name, tenantResourceTargetLabel: "true"})
	NamespaceCreation(foreign, other.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
	DeferCleanup(DeleteNamespaceInBackground, ctx, foreign.Name)
	TenantNamespaceReady(other, foreign, 1)
	ensureServiceAccount(foreign.Name, "default")
	bindServiceAccountToTenantResourceManager(foreign.Name, "default", foreign.Name)
	DeferCleanup(cleanupTenantResourcesWithDefaultServiceAccount, ctx, foreign.Name)
	foreignActor := impersonationClient(other.Spec.Owners[0].Name, withDefaultGroups(nil))

	By("creating distinct secrets under two tenant owners")
	secret := &corev1.Secret{Name: tnt.Name + "-secret", Namespace: source, Labels: map[string]string{tnt.Name + "/source": source, "keep": "original"}, Data: map[string][]byte{"tenant": []byte(tnt.Name)}}
	Expect(actor.Create(ctx, secret)).To(Succeed())
	initialSource := secret.DeepCopy()
	foreignSecret := &corev1.Secret{Name: secret.Name, Namespace: foreign.Name, Data: map[string][]byte{"tenant": []byte(other.Name)}}
	Expect(foreignActor.Create(ctx, foreignSecret)).To(Succeed())
	// Grant the execution identity read access deliberately: Capsule's tenant
	// boundary must reject this reference even when Kubernetes RBAC permits it.
	bindServiceAccountToSecretReader(source, "default", foreign.Name)

	newParent := func(namespace, name string, reference template.ResourceReference) *capsulev1beta2.TenantResource {
		return &capsulev1beta2.TenantResource{Name: name, Namespace: namespace, Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantResourceSpec{
			ServiceAccount: &meta.LocalRFC1123ObjectReference{Name: "default"},
			TenantResourceCommonSpec: capsulev1beta2.TenantResourceCommonSpec{ResyncPeriod: metav1.Duration{Duration: 24 * time.Hour}, Resources: []capsulev1beta2.ResourceSpec{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{tenantResourceTargetLabel: "true"}},
				NamespacedItems:   []template.ResourceReference{reference},
				AdditionalMetadata: &api.AdditionalMetadataSpec{Annotations: map[string]string{
					"template-tenant": "{{tenant.name}}", "template-target": "{{namespace}}",
				}},
			}}},
		}}
	}
	parent := newParent(source, "source-templates", template.ResourceReference{APIVersion: "v1", Kind: "Secret", Name: "{{tenant.name}}-secret", Namespace: "{{tenant.name}}-system"})
	Expect(actor.Create(ctx, parent)).To(Succeed())
	waitWatchReady(parent)
	stripSelectorLabels := false
	assertReplicas := func(expected []string) {
		GinkgoHelper()
		expectTenantResourceProcessedNamespaces(source, parent.Name, secret.Name, expected)
		for _, namespace := range expected {
			Eventually(func(g Gomega) {
				fresh := &corev1.Secret{}
				g.Expect(actor.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secret.Name}, fresh)).To(Succeed())
				g.Expect(fresh.Data).To(Equal(secret.Data))
				g.Expect(fresh.Annotations).To(HaveKeyWithValue("template-tenant", tnt.Name))
				g.Expect(fresh.Annotations).To(HaveKeyWithValue("template-target", namespace))
				g.Expect(fresh.Labels).To(HaveKeyWithValue("keep", "original"))
				if stripSelectorLabels {
					g.Expect(fresh.Labels).NotTo(HaveKey(tnt.Name + "/source"))
					g.Expect(fresh.Labels).NotTo(HaveKey(tnt.Name + "/expression"))
				}
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		freshForeign := &corev1.Secret{}
		Expect(foreignActor.Get(ctx, client.ObjectKeyFromObject(foreignSecret), freshForeign)).To(Succeed())
		Expect(freshForeign.Data).To(Equal(foreignSecret.Data))
		Expect(freshForeign.Annotations).NotTo(HaveKey("template-tenant"))
		freshSource := &corev1.Secret{}
		Expect(actor.Get(ctx, client.ObjectKeyFromObject(secret), freshSource)).To(Succeed())
		Expect(freshSource.Data).To(Equal(secret.Data))
		Expect(freshSource.Labels).To(Equal(secret.Labels))
		Expect(freshSource.Annotations).NotTo(HaveKey("template-target"))
	}
	assertReplicas(targets)

	updateReference := func(reference template.ResourceReference) {
		GinkgoHelper()
		Eventually(func() error {
			fresh := &capsulev1beta2.TenantResource{}
			if err := actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh); err != nil {
				return err
			}
			fresh.Spec.Resources[0].NamespacedItems = []template.ResourceReference{reference}
			return actor.Update(ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}
	By("selecting both the parent and a distinct source namespace as destinations")
	alternate := NewNamespace(tnt.Name+"-sources", map[string]string{meta.TenantLabel: tnt.Name, tenantResourceTargetLabel: "true"})
	NamespaceCreation(alternate, owner, defaultTimeoutInterval).Should(Succeed())
	DeferCleanup(DeleteNamespaceInBackground, ctx, alternate.Name)
	bindServiceAccountToTenantResourceManager(source, "default", alternate.Name)
	NamespaceIsPartOfTenant(tnt, alternate).Should(Succeed())
	Eventually(func() error {
		fresh := &corev1.Namespace{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: source}, fresh); err != nil {
			return err
		}
		fresh.Labels[tenantResourceTargetLabel] = "true"
		return k8sClient.Update(ctx, fresh)
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	secret = &corev1.Secret{Name: tnt.Name + "-external-secret", Namespace: alternate.Name,
		Labels: map[string]string{tnt.Name + "/source": source, tnt.Name + "/expression": "selected", "keep": "original"},
		Data:   map[string][]byte{"tenant": []byte(tnt.Name), "source": []byte(alternate.Name)},
	}
	Expect(actor.Create(ctx, secret)).To(Succeed())
	foreignSecret = &corev1.Secret{Name: secret.Name, Namespace: foreign.Name, Data: map[string][]byte{"tenant": []byte(other.Name)}}
	Expect(foreignActor.Create(ctx, foreignSecret)).To(Succeed())
	updateReference(template.ResourceReference{APIVersion: "v1", Kind: "Secret", Name: "{{tenant.name}}-external-secret", Namespace: "{{tenant.name}}-sources"})
	waitWatchReady(parent)
	destinations := append(append([]string{}, targets...), source)
	assertReplicas(destinations)

	By("stripping rendered selector labels while preserving unrelated source labels")
	selected := template.ResourceReference{APIVersion: "v1", Kind: "Secret", Namespace: "{{tenant.name}}-sources", Optional: true, Selector: &metav1.LabelSelector{
		MatchLabels:      map[string]string{"{{tenant.name}}/source": "{{namespace}}"},
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "{{tenant.name}}/expression", Operator: metav1.LabelSelectorOpIn, Values: []string{"selected"}}},
	}}
	updateReference(selected)
	stripSelectorLabels = true
	waitWatchReady(parent)
	assertReplicas(destinations)

	By("bootstrapping a newly selected namespace with the same source context")
	late := NewNamespace(tnt.Name+"-late", map[string]string{meta.TenantLabel: tnt.Name, tenantResourceTargetLabel: "true"})
	NamespaceCreation(late, owner, defaultTimeoutInterval).Should(Succeed())
	DeferCleanup(DeleteNamespaceInBackground, ctx, late.Name)
	bindServiceAccountToTenantResourceManager(source, "default", late.Name)
	NamespaceIsPartOfTenant(tnt, late).Should(Succeed())
	destinations = append(destinations, late.Name)
	assertReplicas(destinations)

	By("rejecting rendered cross-tenant references and cluster-scoped sources")
	for _, invalid := range []struct {
		reference template.ResourceReference
		reason    string
	}{
		{template.ResourceReference{APIVersion: "v1", Kind: "Secret", Namespace: "{{tenant.name}}-outside", Name: secret.Name}, "cross-namespace selection is not allowed"},
		{template.ResourceReference{APIVersion: "v1", Kind: "Secret", Namespace: "{{tenant.name}}-outside"}, "cross-namespace selection is not allowed"},
		{template.ResourceReference{APIVersion: "v1", Kind: "Namespace", Name: "{{tenant.name}}-outside"}, "cluster-scoped kind"},
	} {
		updateReference(invalid.reference)
		Eventually(func(g Gomega) {
			fresh := &capsulev1beta2.TenantResource{}
			g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh)).To(Succeed())
			ready := fresh.Status.Conditions.GetConditionByType(meta.ReadyCondition)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(fresh.Status.ObservedGeneration).To(Equal(fresh.Generation))
			g.Expect(ready.Message).To(ContainSubstring(invalid.reason))
			if invalid.reference.Kind == "Secret" {
				g.Expect(ready.Message).To(ContainSubstring(foreign.Name))
			}
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}
	for _, namespace := range destinations {
		fresh := &corev1.Secret{}
		Expect(actor.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secret.Name}, fresh)).To(Succeed())
		Expect(fresh.Data).To(Equal(secret.Data))
	}
	Expect(apierrors.IsForbidden(actor.Get(ctx, client.ObjectKeyFromObject(foreignSecret), &corev1.Secret{}))).To(BeTrue())

	By("recovering without changing the other tenant's state")
	updateReference(selected)
	waitWatchReady(parent)
	assertReplicas(destinations)
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
	Expect(parent.Spec.Resources[0].NamespacedItems).To(Equal([]template.ResourceReference{selected}))
	unchanged := &corev1.Secret{}
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(initialSource), unchanged)).To(Succeed())
	Expect(unchanged.Data).To(Equal(initialSource.Data))
	Expect(unchanged.Annotations).NotTo(HaveKey("template-target"))
}
