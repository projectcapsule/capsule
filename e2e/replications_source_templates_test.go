// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
	"github.com/projectcapsule/capsule/pkg/template"
)

var _ = Describe("Replication source cleanup", Label("replications", "tenantresource", "globaltenantresource", "source-cleanup"), func() {
	DescribeTable("releases sibling origins safely across retries and parent deletion", func(global, shared bool) {
		ctx := context.Background()
		prefix := "source-cleanup-" + rand.String(5)
		owners, namespaces := watchNamespaces(prefix)
		actor := impersonationClient(owners[0].Name, withDefaultGroups(nil))
		foreignActor := impersonationClient(owners[1].Name, withDefaultGroups(nil))
		source, target := namespaces[0].Name, namespaces[1].Name
		bindServiceAccountToTenantResourceManager(source, "default", target)
		foreign := &corev1.ConfigMap{Name: prefix, Namespace: namespaces[2].Name, Data: map[string]string{"key": "foreign"}}
		Expect(foreignActor.Create(ctx, foreign)).To(Succeed())
		block := capsulev1beta2.ResourceSpec{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": target}},
			Policy:            &apiruntime.ResourceReplicationPolicy{Creation: apiruntime.ResourceCreationPolicyMerge, Protect: new(true), Deletion: apiruntime.ResourceDeletionPolicyRemove},
			RawItems:          []capsulev1beta2.RawExtension{{Raw: []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":%q},"data":{"key":"retained"}}`, prefix))}},
		}
		common := capsulev1beta2.TenantResourceCommonSpec{ResyncPeriod: metav1.Duration{Duration: 24 * time.Hour}, Resources: []capsulev1beta2.ResourceSpec{block, *block.DeepCopy()}}
		parent := createHealthReviewReplication(global, prefix, source, common, actor)
		writer := actor
		if global {
			writer = k8sClient
		}
		waitWatchReady(parent)
		_, status := replicationHealthObject(parent)
		Expect(status.ProcessedItems).To(HaveLen(2))
		original := &corev1.ConfigMap{}
		key := client.ObjectKey{Namespace: target, Name: prefix}
		Expect(actor.Get(ctx, key, original)).To(Succeed())
		var peer client.Object
		if shared {
			By("retaining protection belonging to another live parent")
			peerSpec := *common.DeepCopy()
			peerSpec.Resources = peerSpec.Resources[:1]
			peerSpec.Resources[0].Policy.Deletion = apiruntime.ResourceDeletionPolicyOrphan
			peer = createHealthReviewReplication(global, prefix+"-peer", source, peerSpec, actor)
			if global {
				Eventually(func() error {
					fresh := &capsulev1beta2.GlobalTenantResource{}
					if err := writer.Get(ctx, client.ObjectKeyFromObject(peer), fresh); err != nil {
						return err
					}
					fresh.Spec.TenantSelector.MatchLabels["projectcapsule.dev/watch-tenant"] = "0" + prefix
					return writer.Update(ctx, fresh)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			}
			waitWatchReady(peer)
		}
		const denial = "e2e injected source release failure"
		var binding client.Object
		if !shared {
			binding = blockReplicationMetadataUpdates(prefix, target, []string{prefix}, fmt.Sprintf("has(object.metadata.labels) && '%s' in object.metadata.labels", meta.ReplicationProtectionLabel), denial)
			probe := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`, meta.ReplicationProtectionLabel)))
			Eventually(func() error { return k8sClient.Patch(ctx, original, probe, client.DryRunAll) }, defaultTimeoutInterval, defaultPollInterval).Should(MatchError(ContainSubstring(denial)))
		}
		By("promoting the shared target to a source for its existing parent")
		Eventually(func() error {
			fresh, _ := replicationHealthObject(parent)
			var spec *capsulev1beta2.TenantResourceCommonSpec
			switch obj := fresh.(type) {
			case *capsulev1beta2.TenantResource:
				spec = &obj.Spec.TenantResourceCommonSpec
			case *capsulev1beta2.GlobalTenantResource:
				spec = &obj.Spec.TenantResourceCommonSpec
			}
			spec.Resources = []capsulev1beta2.ResourceSpec{{NamespaceSelector: block.NamespaceSelector.DeepCopy(), NamespacedItems: []template.ResourceReference{{APIVersion: "v1", Kind: "ConfigMap", Namespace: target, Name: prefix}}}}
			return writer.Update(ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		if shared {
			waitWatchReady(parent)
			_, status = replicationHealthObject(parent)
			Expect(status.ProcessedItems).To(BeEmpty())
		} else {
			Eventually(func(g Gomega) {
				fresh, status := replicationHealthObject(parent)
				g.Expect(status.ObservedGeneration).To(Equal(fresh.GetGeneration()))
				g.Expect(status.ProcessedItems).To(HaveLen(2))
				for _, item := range status.ProcessedItems {
					g.Expect(item.Policy.ShouldOrphan()).To(BeTrue())
					g.Expect(item.Message).To(ContainSubstring(denial))
				}
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		By("keeping source protection until cleanup can complete")
		Expect(actor.Patch(ctx, original, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"source-cleanup":"denied"}}}`)))).To(MatchError(ContainSubstring("is managed by a")))
		Expect(writer.Delete(ctx, parent)).To(Succeed())
		if !shared {
			Eventually(func(g Gomega) {
				fresh, status := replicationHealthObject(parent)
				g.Expect(fresh.GetDeletionTimestamp().IsZero()).To(BeFalse())
				g.Expect(status.ProcessedItems).To(HaveLen(2))
				for _, item := range status.ProcessedItems {
					g.Expect(item.Policy.ShouldOrphan()).To(BeTrue())
					g.Expect(item.Message).To(ContainSubstring(denial))
				}
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
		}
		Eventually(func() bool { return apierrors.IsNotFound(writer.Get(ctx, client.ObjectKeyFromObject(parent), parent)) }, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())
		if shared {
			Expect(actor.Patch(ctx, original, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"source-cleanup":"denied"}}}`)))).To(MatchError(ContainSubstring("is managed by a")))
			Expect(writer.Delete(ctx, peer)).To(Succeed())
			Eventually(func() bool { return apierrors.IsNotFound(writer.Get(ctx, client.ObjectKeyFromObject(peer), peer)) }, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())
		}
		By("retaining source data and releasing every departing origin's lifecycle metadata")
		Eventually(func() error {
			fresh := &corev1.ConfigMap{}
			if err := actor.Get(ctx, key, fresh); err != nil {
				return err
			}
			if fresh.Annotations == nil {
				fresh.Annotations = map[string]string{}
			}
			fresh.Annotations["source-cleanup"] = "allowed"
			return actor.Update(ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		actual := &corev1.ConfigMap{}
		Expect(actor.Get(ctx, key, actual)).To(Succeed())
		Expect(actual.UID).To(Equal(original.UID))
		Expect(actual.Data).To(Equal(original.Data))
		for _, label := range []string{meta.CreatedByCapsuleLabel, meta.NewManagedByCapsuleLabel, meta.ReplicationProtectionLabel, meta.ProtectedByCapsuleLabel} {
			Expect(actual.Labels).NotTo(HaveKey(label))
		}
		Expect(foreignActor.Get(ctx, client.ObjectKeyFromObject(foreign), actual)).To(Succeed())
		Expect(actual.UID).To(Equal(foreign.UID))
		Expect(actual.Data).To(Equal(foreign.Data))
		Expect(apierrors.IsForbidden(actor.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.ConfigMap{}))).To(BeTrue())
	}, Entry("TenantResource release failure", false, false), Entry("GlobalTenantResource release failure", true, false), Entry("TenantResource shared parent", false, true), Entry("GlobalTenantResource shared parent", true, true))
})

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

	updateReference := func(references ...template.ResourceReference) {
		GinkgoHelper()
		Eventually(func() error {
			fresh := &capsulev1beta2.TenantResource{}
			if err := actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh); err != nil {
				return err
			}
			fresh.Spec.Resources[0].NamespacedItems = references
			if fresh.Annotations == nil {
				fresh.Annotations = map[string]string{}
			}
			fresh.Annotations[meta.ReconcileAnnotation] = rand.String(8)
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

	By("releasing a tracked replica that becomes the named source without pruning its data")
	Eventually(func() error {
		fresh := &corev1.Namespace{}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(alternate), fresh); err != nil {
			return err
		}
		fresh.Labels[tenantResourceTargetLabel] = "false"
		return k8sClient.Update(ctx, fresh)
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	promoted := &corev1.Secret{}
	Expect(actor.Get(ctx, client.ObjectKey{Namespace: targets[0], Name: secret.Name}, promoted)).To(Succeed())
	promotedUID := promoted.UID
	promotedSource := template.ResourceReference{APIVersion: "v1", Kind: "Secret", Namespace: promoted.Namespace, Name: "{{tenant.name}}-external-secret"}
	updateReference(promotedSource)
	waitWatchReady(parent)
	var remaining []string
	for _, namespace := range destinations {
		if namespace != promoted.Namespace {
			remaining = append(remaining, namespace)
		}
	}
	expectTenantResourceProcessedNamespaces(source, parent.Name, secret.Name, remaining)
	Eventually(func(g Gomega) {
		fresh := &corev1.Secret{}
		g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(promoted), fresh)).To(Succeed())
		g.Expect(fresh.UID).To(Equal(promotedUID))
		g.Expect(fresh.Data).To(Equal(promoted.Data))
		for _, label := range []string{meta.CreatedByCapsuleLabel, meta.NewManagedByCapsuleLabel, meta.ReplicationProtectionLabel} {
			g.Expect(fresh.Labels).NotTo(HaveKey(label))
		}
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	Eventually(func() error {
		fresh := &corev1.Secret{}
		if err := actor.Get(ctx, client.ObjectKeyFromObject(promoted), fresh); err != nil {
			return err
		}
		fresh.Data["promoted"] = []byte("true")
		if err := actor.Update(ctx, fresh); err != nil {
			return err
		}
		promoted = fresh
		return nil
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	updateReference(promotedSource)
	for _, namespace := range remaining {
		Eventually(func(g Gomega) {
			fresh := &corev1.Secret{}
			g.Expect(actor.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secret.Name}, fresh)).To(Succeed())
			g.Expect(fresh.Data).To(Equal(promoted.Data))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}

	By("rejecting same-name sources from distinct namespaces before writing or pruning anything")
	updateReference(promotedSource, template.ResourceReference{APIVersion: "v1", Kind: "Secret", Namespace: alternate.Name, Name: secret.Name})
	Eventually(func(g Gomega) {
		fresh := &capsulev1beta2.TenantResource{}
		g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh)).To(Succeed())
		g.Expect(fresh.Status.ObservedGeneration).To(Equal(fresh.Generation))
		ready := fresh.Status.Conditions.GetConditionByType(meta.ReadyCondition)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(ready.Message).To(ContainSubstring("ambiguous replication sources"))
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	for _, namespace := range append(append([]string{}, remaining...), promoted.Namespace) {
		fresh := &corev1.Secret{}
		Expect(actor.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secret.Name}, fresh)).To(Succeed())
		Expect(fresh.Data).To(Equal(promoted.Data))
	}
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(secret), unchanged)).To(Succeed())
	Expect(unchanged.Data).To(Equal(secret.Data))
	Expect(foreignActor.Get(ctx, client.ObjectKeyFromObject(foreignSecret), unchanged)).To(Succeed())
	Expect(unchanged.Data).To(Equal(foreignSecret.Data))

	updateBlocks := func(destinations []string) {
		GinkgoHelper()
		Eventually(func() error {
			fresh := &capsulev1beta2.TenantResource{}
			if err := actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh); err != nil {
				return err
			}
			first := *fresh.Spec.Resources[0].DeepCopy()
			first.NamespacedItems = []template.ResourceReference{promotedSource}
			second := *first.DeepCopy()
			second.NamespacedItems = []template.ResourceReference{{APIVersion: "v1", Kind: "Secret", Namespace: alternate.Name, Name: secret.Name}}
			if destinations != nil {
				first.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": destinations[0]}}
				second.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": destinations[1]}}
			}
			fresh.Spec.Resources = []capsulev1beta2.ResourceSpec{first, second}
			return actor.Update(ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}
	expectSourceConflict := func() {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			fresh := &capsulev1beta2.TenantResource{}
			g.Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), fresh)).To(Succeed())
			g.Expect(fresh.Status.ObservedGeneration).To(Equal(fresh.Generation))
			ready := fresh.Status.Conditions.GetConditionByType(meta.ReadyCondition)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Message).To(ContainSubstring("conflicts with a selected source"))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}
	assertSourcesUnchanged := func() {
		GinkgoHelper()
		for _, expected := range []*corev1.Secret{promoted, secret, foreignSecret} {
			fresh := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(expected), fresh)).To(Succeed())
			Expect(fresh.UID).To(Equal(expected.UID))
			Expect(fresh.Data).To(Equal(expected.Data))
		}
	}
	By("rejecting a source overwrite split across resource blocks")
	updateBlocks(nil)
	expectSourceConflict()
	assertSourcesUnchanged()
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
	var retainedNamespaces []string
	for _, item := range parent.Status.ProcessedItems {
		retainedNamespaces = append(retainedNamespaces, item.Namespace)
	}
	Expect(retainedNamespaces).To(ConsistOf(remaining))

	By("protecting a source declared in a block that does not select the bootstrapped namespace")
	updateBlocks([]string{targets[1], promoted.Namespace})
	expectSourceConflict()
	freshParent := &capsulev1beta2.TenantResource{}
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(parent), freshParent)).To(Succeed())
	requestBefore := freshParent.Annotations[meta.ReconcileAnnotation]
	observer, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	updates, err := observer.Watch(ctx, &capsulev1beta2.TenantResourceList{}, &client.ListOptions{Namespace: parent.Namespace, Raw: &metav1.ListOptions{FieldSelector: "metadata.name=" + parent.Name, ResourceVersion: freshParent.ResourceVersion}})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(updates.Stop)
	Eventually(func() error {
		fresh := &corev1.Namespace{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: promoted.Namespace}, fresh); err != nil {
			return err
		}
		fresh.Labels["projectcapsule.dev/source-conflict"] = rand.String(8)
		return k8sClient.Update(ctx, fresh)
	}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	// A failed scoped gather/apply asks the full controller to report the error.
	// Watch from the captured version: the full controller can consume the
	// notification annotation before the next polling GET observes it.
	Eventually(func() string {
		select {
		case event, open := <-updates.ResultChan():
			Expect(open).To(BeTrue(), "parent watch closed before the bootstrap notification")
			updated, ok := event.Object.(*capsulev1beta2.TenantResource)
			Expect(ok).To(BeTrue(), "unexpected parent watch event: %v", event)
			return updated.Annotations[meta.ReconcileAnnotation]
		default:
			return requestBefore
		}
	}, defaultTimeoutInterval, defaultPollInterval).ShouldNot(Equal(requestBefore))
	expectSourceConflict()
	assertSourcesUnchanged()

	By("allowing same-name inputs to supply disjoint namespace profiles")
	updateBlocks([]string{targets[1], targets[2]})
	waitWatchReady(parent)
	expectTenantResourceProcessedNamespaces(source, parent.Name, secret.Name, []string{targets[1], targets[2]})
	for i, expected := range []*corev1.Secret{promoted, secret} {
		Eventually(func(g Gomega) {
			fresh := &corev1.Secret{}
			g.Expect(actor.Get(ctx, client.ObjectKey{Namespace: targets[i+1], Name: secret.Name}, fresh)).To(Succeed())
			g.Expect(fresh.Data).To(Equal(expected.Data))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}
	assertSourcesUnchanged()

	By("deleting the parent while retaining the released source and removing its replicas")
	Expect(actor.Delete(ctx, parent)).To(Succeed())
	for _, namespace := range remaining {
		Eventually(func() bool {
			return apierrors.IsNotFound(actor.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secret.Name}, &corev1.Secret{}))
		}, defaultTimeoutInterval, defaultPollInterval).Should(BeTrue())
	}
	Expect(actor.Get(ctx, client.ObjectKeyFromObject(promoted), unchanged)).To(Succeed())
	Expect(unchanged.UID).To(Equal(promotedUID))
	Expect(unchanged.Data).To(Equal(promoted.Data))
}
