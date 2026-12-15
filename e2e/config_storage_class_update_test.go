// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsule "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
)

const defaultStorageClassAnnotation = "storageclass.kubernetes.io/is-default-class"

// withoutDefaultStorageClass removes the default StorageClass of the cluster
// until the spec ends. Specs using it change cluster-wide state and must run
// serially, hence the config label.
func withoutDefaultStorageClass(ctx context.Context) {
	list := &storagev1.StorageClassList{}
	Expect(k8sClient.List(ctx, list)).To(Succeed())

	setDefault := func(name, value string) {
		Eventually(func() error {
			class := &storagev1.StorageClass{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
				return err
			}
			if class.Annotations == nil {
				class.Annotations = map[string]string{}
			}
			class.Annotations[defaultStorageClassAnnotation] = value

			return k8sClient.Update(ctx, class)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	}

	for _, class := range list.Items {
		if class.Annotations[defaultStorageClassAnnotation] != "true" {
			continue
		}

		DeferCleanup(setDefault, class.Name, "true")
		setDefault(class.Name, "false")
	}
}

// Kubernetes lets anyone allowed to update a claim set spec.storageClassName
// when the claim has no class (GHSA-j46m-jg7v-mcch).
var _ = Describe("StorageClass allow-list on claims updated without a class", Label("config", "tenant", "storage", "classes", "storageclass", "persistentvolumeclaim"), func() {
	It("validates a class set on an existing claim that has none", func() {
		ctx := context.Background()
		prefix := "e2e-" + rand.String(6)
		gold, premium := prefix+"-gold", prefix+"-premium"

		// Restored last, once the claims are gone: the default is assigned to
		// claims without a class.
		withoutDefaultStorageClass(ctx)

		// Both tenants get their allow-list only once their claims exist.
		newTenant := func(suffix string) (*capsule.Tenant, client.Client, *corev1.Namespace) {
			name := prefix + "-" + suffix
			tnt := &capsule.Tenant{
				Name: name, Labels: map[string]string{"env": "e2e"},
				Spec: capsule.TenantSpec{Owners: rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: name}}},
			}
			Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)

			ns := NewNamespace("", map[string]string{meta.TenantLabel: tnt.Name})
			NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(tnt, ns).Should(Succeed())

			return tnt, impersonationClient(name, withDefaultGroups(nil)), ns
		}
		tntA, ownerA, nsA := newTenant("a")
		tntB, ownerB, nsB := newTenant("b")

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

		By("creating claims without a class while the tenants have no allow-list")
		// The DefaultStorageClass admission plugin reads StorageClasses from a cache.
		Eventually(func(g Gomega) {
			probe := claim(nsA, "probe", nil)
			g.Expect(ownerA.Create(ctx, probe, client.DryRunAll)).To(Succeed())
			g.Expect(probe.Spec.StorageClassName).To(BeNil())
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		for _, c := range []*corev1.PersistentVolumeClaim{claim(nsA, "forbidden", nil), claim(nsA, "allowed", nil), claim(nsB, "allowed", nil)} {
			actor := ownerA
			if c.Namespace == nsB.Name {
				actor = ownerB
			}
			EventuallyCreation(func() error { return actor.Create(ctx, c.DeepCopy()) }).Should(Succeed())
			// An unbound claim without a class binds any available PersistentVolume
			// without one: delete it before the next spec can create such a volume.
			DeferCleanup(EventuallyDeletion, c)
		}
		Consistently(func(g Gomega) {
			for _, key := range []client.ObjectKey{{Namespace: nsA.Name, Name: "forbidden"}, {Namespace: nsA.Name, Name: "allowed"}, {Namespace: nsB.Name, Name: "allowed"}} {
				stored := &corev1.PersistentVolumeClaim{}
				g.Expect(k8sClient.Get(ctx, key, stored)).To(Succeed())
				g.Expect(stored.Spec.StorageClassName).To(BeNil(), "claim %s must keep no class", key)
			}
		}, 3*time.Second, defaultPollInterval).Should(Succeed())

		By("adding an allow-list to each tenant")
		allow := func(tnt *capsule.Tenant, class string) {
			Eventually(func() error {
				current := &capsule.Tenant{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(tnt), current); err != nil {
					return err
				}
				current.Spec.StorageClasses = &api.DefaultAllowedListSpec{
					Exact: []string{class},
				}

				return k8sClient.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		allow(tntA, gold)
		allow(tntB, premium)

		forbiddenFor := func(actor client.Client, ns *corev1.Namespace, class string) {
			Eventually(func(g Gomega) {
				err := actor.Create(ctx, claim(ns, "probe", new(class)), client.DryRunAll)
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected an admission denial: %v", err)
				g.Expect(err).To(MatchError(ContainSubstring("Storage Class " + class + " is forbidden for the current Tenant")))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}
		forbiddenFor(ownerA, nsA, premium)
		forbiddenFor(ownerB, nsB, gold)

		setClass := func(actor client.Client, key client.ObjectKey, class string) error {
			obj := &corev1.PersistentVolumeClaim{}
			if err := actor.Get(ctx, key, obj); err != nil {
				return err
			}
			obj.Spec.StorageClassName = new(class)

			return actor.Update(ctx, obj)
		}

		By("rejecting a forbidden class set on an existing claim")
		forbidden := client.ObjectKey{Namespace: nsA.Name, Name: "forbidden"}
		Eventually(func(g Gomega) {
			err := setClass(ownerA, forbidden, premium)
			Expect(err).To(HaveOccurred(), "the forbidden class must not be set")
			g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected an admission denial: %v", err)
			g.Expect(err).To(MatchError(ContainSubstring("Storage Class " + premium + " is forbidden for the current Tenant")))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		stored := &corev1.PersistentVolumeClaim{}
		Expect(k8sClient.Get(ctx, forbidden, stored)).To(Succeed())
		Expect(stored.Spec.StorageClassName).To(BeNil())

		By("admitting an allowed class set on an existing claim")
		for _, tc := range []struct {
			actor client.Client
			key   client.ObjectKey
			class string
		}{
			{actor: ownerA, key: client.ObjectKey{Namespace: nsA.Name, Name: "allowed"}, class: gold},
			// The class tenant A may not use is the one tenant B is allowed.
			{actor: ownerB, key: client.ObjectKey{Namespace: nsB.Name, Name: "allowed"}, class: premium},
		} {
			Eventually(func() error { return setClass(tc.actor, tc.key, tc.class) }, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(k8sClient.Get(ctx, tc.key, stored)).To(Succeed())
			Expect(stored.Spec.StorageClassName).To(Equal(new(tc.class)))
		}
	})
})
