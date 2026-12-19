// Copyright 2020-2023 Project Capsule Authors.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"

	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
)

var _ = Describe("creating a Namespace with Tenant selector when user owns multiple tenants", Ordered, Label("tenant", "assignment"), func() {
	t1 := &capsulev1beta2.Tenant{
		Name: "e2e-tenant-label-one",
		Labels: map[string]string{
			"env": "e2e",
		},
		Spec: capsulev1beta2.TenantSpec{
			Owners: rbac.OwnerListSpec{
				{
					Name: "e2e-tenant-label",
					Kind: "User",
				},
			},
		},
	}
	t2 := &capsulev1beta2.Tenant{
		Name: "e2e-tenant-label-two",
		Labels: map[string]string{
			"env": "e2e",
		},
		Spec: capsulev1beta2.TenantSpec{
			Owners: rbac.OwnerListSpec{
				{
					Name: "e2e-tenant-label",
					Kind: "User",
				},
			},
		},
	}

	JustBeforeEach(func() {
		EventuallyCreation(func() error {
			t1.ResourceVersion = ""
			return k8sClient.Create(context.TODO(), t1)
		}).Should(Succeed())
		TenantReady(t1, metav1.ConditionTrue, defaultTimeoutInterval)

		EventuallyCreation(func() error {
			t2.ResourceVersion = ""
			return k8sClient.Create(context.TODO(), t2)
		}).Should(Succeed())
		TenantReady(t2, metav1.ConditionTrue, defaultTimeoutInterval)
	})
	JustAfterEach(func() {
		EventuallyDeletion(t1)
		EventuallyDeletion(t2)
	})

	It("should be assigned to the selected Tenant with either tenant label", func() {
		for _, labels := range []map[string]string{
			{meta.TenantLabel: t2.Name},
			{meta.NewTenantLabel: t2.Name},
			{meta.TenantLabel: t2.Name, meta.NewTenantLabel: t2.Name},
		} {
			ns := NewNamespace("", labels)

			NamespaceCreation(ns, t2.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(t2, ns).Should(Succeed())

			Eventually(func() error {
				return k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, ns)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(ns.Labels).To(HaveKeyWithValue(meta.TenantLabel, t2.Name))
			Expect(ns.Labels).To(HaveKeyWithValue(meta.NewTenantLabel, t2.Name))
		}
	})

	It("should reject conflicting or explicitly empty tenant labels", func() {
		for _, labels := range []map[string]string{
			{meta.TenantLabel: t1.Name, meta.NewTenantLabel: t2.Name},
			{meta.TenantLabel: t1.Name, meta.NewTenantLabel: ""},
			{meta.TenantLabel: "", meta.NewTenantLabel: t2.Name},
		} {
			ns := NewNamespace("", labels)
			NamespaceCreation(ns, t1.Spec.Owners[0].UserSpec, defaultTimeoutInterval).ShouldNot(Succeed())
		}
	})

	It("prevent reassignment via labels from owners", func() {
		ns := NewNamespace("")
		By("assigning to the Namespace the Capsule Tenant label", func() {
			ns.Labels = map[string]string{
				meta.TenantLabel: t1.Name,
			}

			NamespaceCreation(ns, t1.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(t1, ns).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (Attempt Label Patch)", func() {
			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{
						meta.TenantLabel: t2.Name,
					},
				},
			}

			err := PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).To(HaveOccurred())

			new := &corev1.Namespace{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)).To(Succeed())

			NamespaceIsPartOfTenant(t1, new).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (Attempt Ownerreference Patch)", func() {
			ref, err := GetTenantOwnerReferenceAsPatch(t2)
			Expect(err).NotTo(HaveOccurred())

			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{
						meta.TenantLabel: t1.Name,
					},
					"ownerReferences": []map[string]any{ref},
				},
			}

			err = PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).NotTo(HaveOccurred())

			new := &corev1.Namespace{}
			k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)

			NamespaceIsPartOfTenant(t1, new).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (Attempt Ownerreference Patch) - Without Label", func() {
			ref, err := GetTenantOwnerReferenceAsPatch(t2)
			Expect(err).NotTo(HaveOccurred())

			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{
						meta.TenantLabel: nil,
					},
					"ownerReferences": []map[string]any{ref},
				},
			}

			err = PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).To(HaveOccurred())

			new := &corev1.Namespace{}
			k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)

			NamespaceIsPartOfTenant(t1, new).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (Empty Ownerreferences)", func() {
			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{
						meta.TenantLabel: t2.Name,
					},
					"ownerReferences": []string{},
				},
			}

			err := PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).To(HaveOccurred())

			new := &corev1.Namespace{}
			k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)

			NamespaceIsPartOfTenant(t1, new).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (Empty Ownerreferences) - Without Label", func() {
			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{
						meta.TenantLabel: nil,
					},
					"ownerReferences": []string{},
				},
			}

			err := PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).To(HaveOccurred())

			new := &corev1.Namespace{}
			k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)

			NamespaceIsPartOfTenant(t1, new).Should(Succeed())
		})

		By("assigning to the Namespace the Capsule Tenant label (2nd Tenant Label + Ownerreference)", func() {
			ref, err := GetTenantOwnerReferenceAsPatch(t2)
			Expect(err).NotTo(HaveOccurred())

			patch := map[string]any{
				"metadata": map[string]any{
					"labels": map[string]string{
						meta.TenantLabel: t2.Name,
					},
					"ownerReferences": []map[string]any{ref},
				},
			}

			err = PatchNamespace(ns, ownerClient(t2.Spec.Owners[0].UserSpec), patch)
			Expect(err).To(HaveOccurred())

			new := &corev1.Namespace{}
			k8sClient.Get(context.TODO(), types.NamespacedName{Name: ns.GetName()}, new)

			NamespaceIsPartOfTenant(t1, ns).Should(Succeed())
		})
	})
})
