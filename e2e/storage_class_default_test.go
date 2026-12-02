// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
)

// The spec creates no StorageClass: the classes it references don't exist,
// which is the case under test, and the Ordered StorageClass suite asserts the
// exact set of classes in the cluster.
var _ = Describe("when Tenant defaults the StorageClass of PersistentVolumeClaims", Label("tenant", "storage", "classes", "storageclass", "persistentvolumeclaim"), func() {
	It("defaults omitted classes per tenant and leaves classes that do not exist to validation", func() {
		ctx := context.Background()

		prefix := "e2e-sc-" + rand.String(6)
		className := func(name string) string { return prefix + "-" + name }
		aGold, aPlatinum, aAbsent := className("a-gold"), className("a-platinum"), className("a-absent")
		bGold, bAbsent := className("b-gold"), className("b-absent")
		missing := className("missing")

		newTenant := func(suffix string, classes *api.DefaultAllowedListSpec) *capsulev1beta2.Tenant {
			name := className(suffix)
			tnt := &capsulev1beta2.Tenant{
				Name: name, Labels: map[string]string{"env": "e2e"},
				Spec: capsulev1beta2.TenantSpec{
					Owners:         rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: name}},
					StorageClasses: classes,
				},
			}
			Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)

			return tnt
		}
		// Tenant A allows its own classes through a regex, tenant B through an
		// exact list: neither allows the classes of the other.
		a := newTenant("a", &api.DefaultAllowedListSpec{Default: aGold, Regex: "^" + prefix + "-a-.*$"})
		b := newTenant("b", &api.DefaultAllowedListSpec{Default: bGold, Exact: []string{bAbsent}})
		ownerA := impersonationClient(a.Spec.Owners[0].Name, withDefaultGroups(nil))
		ownerB := impersonationClient(b.Spec.Owners[0].Name, withDefaultGroups(nil))

		newNS := func(tnt *capsulev1beta2.Tenant) *corev1.Namespace {
			ns := NewNamespace("", map[string]string{meta.TenantLabel: tnt.Name})
			NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(tnt, ns).Should(Succeed())

			return ns
		}
		nsA, nsB := newNS(a), newNS(b)

		claim := func(ns *corev1.Namespace, name string, class *string) *corev1.PersistentVolumeClaim {
			return &corev1.PersistentVolumeClaim{
				Name: name, Namespace: ns.Name, Labels: map[string]string{"env": "e2e"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: class,
					Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
				},
			}
		}
		// created creates a claim and returns the class Kubernetes stored.
		created := func(actor client.Client, obj *corev1.PersistentVolumeClaim) *string {
			EventuallyCreation(func() error { return actor.Create(ctx, obj.DeepCopy()) }).Should(Succeed())
			stored := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), stored)).To(Succeed())

			return stored.Spec.StorageClassName
		}
		// forbidden requires the tenant's StorageClass denial: before the fix
		// the mutating webhook panicked on a class that does not exist.
		forbidden := func(actor client.Client, obj *corev1.PersistentVolumeClaim) {
			Eventually(func(g Gomega) {
				err := actor.Create(ctx, obj.DeepCopy())
				Expect(err).To(HaveOccurred(), "PersistentVolumeClaim %s/%s must not persist", obj.Namespace, obj.Name)
				g.Expect(err.Error()).NotTo(ContainSubstring("panic"))
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected an admission denial: %v", err)
				g.Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("Storage Class %s is forbidden for the current Tenant", *obj.Spec.StorageClassName))))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		}

		By("defaulting an omitted class to the default of the claim's tenant")
		Expect(created(ownerA, claim(nsA, "omitted", nil))).To(Equal(new(aGold)))
		Expect(created(ownerB, claim(nsB, "omitted", nil))).To(Equal(new(bGold)))

		By("keeping an allowed class that does not exist")
		Expect(created(ownerA, claim(nsA, "absent", new(aAbsent)))).To(Equal(new(aAbsent)))
		Expect(created(ownerB, claim(nsB, "absent", new(bAbsent)))).To(Equal(new(bAbsent)))

		By("denying a class that does not exist and is not allowed")
		forbidden(ownerA, claim(nsA, "missing", new(missing)))
		forbidden(ownerB, claim(nsB, "missing", new(missing)))

		By("denying the classes of the other tenant")
		forbidden(ownerA, claim(nsA, "other-default", new(bGold)))
		forbidden(ownerA, claim(nsA, "other-absent", new(bAbsent)))
		forbidden(ownerB, claim(nsB, "other-absent", new(aAbsent)))

		By("replacing the cluster default class with the tenant default")
		classes := &storagev1.StorageClassList{}
		Expect(k8sClient.List(ctx, classes)).To(Succeed())
		clusterDefault := ""
		for _, class := range classes.Items {
			if class.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
				clusterDefault = class.Name

				break
			}
		}
		if clusterDefault == "" {
			GinkgoWriter.Println("the cluster has no default StorageClass to replace")
		} else {
			Expect(created(ownerA, claim(nsA, "cluster-default", new(clusterDefault)))).To(Equal(new(aGold)))
			Expect(created(ownerB, claim(nsB, "cluster-default", new(clusterDefault)))).To(Equal(new(bGold)))
		}

		By("applying a changed policy of tenant A to its new claims only")
		Eventually(func() error {
			tnt := &capsulev1beta2.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(a), tnt); err != nil {
				return err
			}
			tnt.Spec.StorageClasses.Default = aPlatinum
			tnt.Spec.StorageClasses.Exact = []string{missing}

			return k8sClient.Update(ctx, tnt)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		TenantReady(a, metav1.ConditionTrue, defaultTimeoutInterval)
		// The webhook reads the Tenant from the cache: wait until it serves the change.
		Eventually(func(g Gomega) {
			preview := claim(nsA, "preview", nil)
			g.Expect(ownerA.Create(ctx, preview, client.DryRunAll)).To(Succeed())
			g.Expect(preview.Spec.StorageClassName).To(Equal(new(aPlatinum)))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: "preview"}, &corev1.PersistentVolumeClaim{}))).To(BeTrue())

		Expect(created(ownerA, claim(nsA, "after-change", nil))).To(Equal(new(aPlatinum)))
		Expect(created(ownerA, claim(nsA, "missing-allowed", new(missing)))).To(Equal(new(missing)))
		stored := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: "omitted"}, stored)).To(Succeed())
		Expect(stored.Spec.StorageClassName).To(Equal(new(aGold)))

		By("leaving tenant B unaffected by the policy of tenant A")
		Expect(created(ownerB, claim(nsB, "after-change", nil))).To(Equal(new(bGold)))
		forbidden(ownerB, claim(nsB, "missing-after-change", new(missing)))
	})
})
