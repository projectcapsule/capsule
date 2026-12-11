// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	apiruntime "github.com/projectcapsule/capsule/pkg/api/runtime"
)

var _ = Describe("Bounded replication field managers", Label("replications", "field-manager-length"), func() {
	DescribeTable("keeps long namespace profiles isolated and retains ownership across reconciles", func(global bool) {
		ctx := context.Background()
		suffix := rand.String(6)
		longName := func(prefix string) string {
			return prefix + strings.Repeat("x", 63-len(prefix)-len(suffix)-1) + "-" + suffix
		}
		tenants := make([]*capsulev1beta2.Tenant, 2)
		for i, prefix := range []string{"long-tenant-a-", "long-tenant-b-"} {
			name := longName(prefix)
			tenants[i] = &capsulev1beta2.Tenant{Name: name, Labels: map[string]string{"env": "e2e", e2eRunLabel: name}, Spec: capsulev1beta2.TenantSpec{
				Owners: rbac.OwnerListSpec{{Name: "owner-" + name, Kind: rbac.UserOwner}}, ForceTenantPrefix: new(false),
			}}
			Expect(k8sClient.Create(ctx, tenants[i])).To(Succeed())
			DeferCleanup(DeleteInBackground, tenants[i])
			TenantReadyTrue(tenants[i])
		}
		profile := "e2e.projectcapsule.dev/bounded-manager"
		namespaces := []*corev1.Namespace{
			NewNamespace(longName("long-selected-"), map[string]string{meta.TenantLabel: tenants[0].Name, profile: suffix}),
			NewNamespace(longName("long-unselected-"), map[string]string{meta.TenantLabel: tenants[0].Name}),
			NewNamespace(longName("long-foreign-"), map[string]string{meta.TenantLabel: tenants[1].Name, profile: suffix}),
		}
		for i, ns := range namespaces {
			tenant := tenants[0]
			count := uint(i + 1)
			if i == 2 {
				tenant, count = tenants[1], 1
			}
			NamespaceCreation(ns, tenant.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			DeferCleanup(DeleteNamespaceInBackground, ctx, ns.Name)
			TenantNamespaceReady(tenant, ns, count)
		}
		if !global {
			ensureServiceAccount(namespaces[0].Name, "default")
			for _, ns := range namespaces[:2] {
				bindServiceAccountToTenantResourceManager(namespaces[0].Name, "default", ns.Name)
			}
			DeferCleanup(cleanupTenantResourcesWithDefaultServiceAccount, ctx, namespaces[0].Name)
		}
		const targetName = "bounded-replica"
		raw := func(revision string) capsulev1beta2.RawExtension {
			data := map[string]string{"revision": revision, "tenant": "{{tenant.name}}"}
			if revision == "one" {
				data["remove-on-update"] = "old"
			}
			payload, err := json.Marshal(&corev1.ConfigMap{APIVersion: "v1", Kind: "ConfigMap", Name: targetName, Data: data})
			Expect(err).NotTo(HaveOccurred())
			return capsulev1beta2.RawExtension{Raw: payload}
		}
		common := capsulev1beta2.TenantResourceCommonSpec{
			PruningOnDelete: new(true), ResyncPeriod: metav1.Duration{Duration: time.Hour},
			Resources: []capsulev1beta2.ResourceSpec{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{profile: suffix}},
				Policy:            &apiruntime.ResourceReplicationPolicy{Creation: apiruntime.ResourceCreationPolicyOwner, Protect: new(true), Deletion: apiruntime.ResourceDeletionPolicyRemove},
				RawItems:          []capsulev1beta2.RawExtension{raw("one")},
			}},
		}
		var parent client.Object
		newParent := func() client.Object {
			if global {
				return &capsulev1beta2.GlobalTenantResource{}
			}
			return &capsulev1beta2.TenantResource{}
		}
		if global {
			parent = &capsulev1beta2.GlobalTenantResource{Name: "bounded-" + suffix, Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.GlobalTenantResourceSpec{
				TenantResourceCommonSpec: common, Scope: api.ResourceScopeNamespace,
				TenantSelector: metav1.LabelSelector{MatchLabels: map[string]string{e2eRunLabel: tenants[0].Name}},
			}}
		} else {
			parent = &capsulev1beta2.TenantResource{Name: "bounded-" + suffix, Namespace: namespaces[0].Name, Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantResourceSpec{ServiceAccount: &meta.LocalRFC1123ObjectReference{Name: "default"}, TenantResourceCommonSpec: common}}
		}
		Expect(k8sClient.Create(ctx, parent)).To(Succeed())
		DeferCleanup(DeleteInBackground, parent)
		expectReady := func(g Gomega) {
			current := newParent()
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), current)).To(Succeed())
			var status capsulev1beta2.TenantResourceCommonStatus
			switch p := current.(type) {
			case *capsulev1beta2.GlobalTenantResource:
				status = p.Status.TenantResourceCommonStatus
			case *capsulev1beta2.TenantResource:
				status = p.Status.TenantResourceCommonStatus
			}
			g.Expect(status.ObservedGeneration).To(Equal(current.GetGeneration()))
			g.Expect(meta.IsStatusConditionTrue(status.Conditions, meta.ReadyCondition)).To(BeTrue(), "replication status: %#v", status)
		}
		key := client.ObjectKey{Namespace: namespaces[0].Name, Name: targetName}
		replica := &corev1.ConfigMap{}
		manager := ""
		Eventually(func(g Gomega) {
			expectReady(g)
			g.Expect(k8sClient.Get(ctx, key, replica)).To(Succeed())
			g.Expect(replica.Data["tenant"]).To(Equal(tenants[0].Name))
			manager = ""
			prefix := meta.ReplicationFieldOwnerPrefix(parent.GetName(), parent.GetNamespace()) + "/"
			for _, entry := range replica.ManagedFields {
				if strings.HasPrefix(entry.Manager, prefix) {
					manager = entry.Manager
				}
			}
			g.Expect(manager).To(HaveLen(128))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		uid := replica.UID
		By("denying a tenant owner's deletion of the protected replica")
		actor := ownerClient(tenants[0].Spec.Owners[0].UserSpec)
		Expect(actor.CoreV1().ConfigMaps(key.Namespace).Delete(ctx, key.Name, metav1.DeleteOptions{})).To(MatchError(ContainSubstring("replication")))
		Expect(k8sClient.Get(ctx, key, replica)).To(Succeed())
		Expect(replica.UID).To(Equal(uid))

		By("resolving the shortened manager on another reconcile and removing obsolete owned fields")
		Eventually(func() error {
			current := newParent()
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), current); err != nil {
				return err
			}
			switch p := current.(type) {
			case *capsulev1beta2.GlobalTenantResource:
				p.Spec.Resources[0].RawItems = []capsulev1beta2.RawExtension{raw("two")}
			case *capsulev1beta2.TenantResource:
				p.Spec.Resources[0].RawItems = []capsulev1beta2.RawExtension{raw("two")}
			}
			return k8sClient.Update(ctx, current)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			expectReady(g)
			g.Expect(k8sClient.Get(ctx, key, replica)).To(Succeed())
			g.Expect(replica.UID).To(Equal(uid))
			g.Expect(replica.Data).To(Equal(map[string]string{"revision": "two", "tenant": tenants[0].Name}))
			g.Expect(replica.ManagedFields).To(ContainElement(HaveField("Manager", manager)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		for _, ns := range namespaces[1:] {
			Consistently(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: targetName}, &corev1.ConfigMap{})
			}, 2*time.Second, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))
		}
		By("pruning the replica through the same bounded owner")
		Expect(k8sClient.Delete(ctx, parent)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.ConfigMap{}) }, defaultTimeoutInterval, defaultPollInterval).Should(Satisfy(apierrors.IsNotFound))
	}, Entry("GlobalTenantResource", true), Entry("TenantResource", false))
})
