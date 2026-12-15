// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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

// Kubernetes uses the class of the deprecated volume.beta.kubernetes.io/storage-class
// annotation before spec.storageClassName, and doesn't require both to match on
// creation (GHSA-j46m-jg7v-mcch). Exact allow-lists don't read the StorageClass,
// so the classes below don't need to exist.
var _ = Describe("StorageClass allow-list with the beta storage class annotation", Label("tenant", "storage", "classes", "storageclass", "persistentvolumeclaim"), func() {
	It("validates the class Kubernetes uses for claims created by owners and controllers", func() {
		ctx := context.Background()
		prefix := "e2e-" + rand.String(6)
		gold, silver, premium := prefix+"-gold", prefix+"-silver", prefix+"-premium"

		newTenant := func(suffix string, classes *api.DefaultAllowedListSpec) (*capsule.Tenant, client.Client, *corev1.Namespace) {
			name := prefix + "-" + suffix
			tnt := &capsule.Tenant{
				Name: name, Labels: map[string]string{"env": "e2e"},
				Spec: capsule.TenantSpec{
					Owners:         rbac.OwnerListSpec{{Kind: rbac.UserOwner, Name: name}},
					StorageClasses: classes,
				},
			}
			Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReady(tnt, metav1.ConditionTrue, defaultTimeoutInterval)

			ns := NewNamespace("", map[string]string{meta.TenantLabel: tnt.Name})
			NamespaceCreation(ns, tnt.Spec.Owners[0].UserSpec, defaultTimeoutInterval).Should(Succeed())
			NamespaceIsPartOfTenant(tnt, ns).Should(Succeed())

			return tnt, impersonationClient(name, withDefaultGroups(nil)), ns
		}
		allowed := func(defaultClass string, classes ...string) *api.DefaultAllowedListSpec {
			return &api.DefaultAllowedListSpec{
				Default: defaultClass,
				Exact:   classes,
			}
		}
		// Tenant B is the only one allowed to use the premium class.
		_, ownerA, nsA := newTenant("a", allowed("", gold))
		_, ownerB, nsB := newTenant("b", allowed("", premium))
		_, ownerC, nsC := newTenant("c", allowed(gold, gold, silver))

		claimSpec := func(class *string) corev1.PersistentVolumeClaimSpec {
			return corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: class,
				Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			}
		}
		annotations := func(annotation *string) map[string]string {
			if annotation == nil {
				return nil
			}

			return map[string]string{corev1.BetaStorageClassAnnotation: *annotation}
		}
		claim := func(ns *corev1.Namespace, name string, spec, annotation *string) *corev1.PersistentVolumeClaim {
			return &corev1.PersistentVolumeClaim{
				Name: name, Namespace: ns.Name, Labels: map[string]string{"env": "e2e"}, Annotations: annotations(annotation),
				Spec: claimSpec(spec),
			}
		}
		// admitted creates the claim and returns it as Kubernetes stored it.
		admitted := func(actor client.Client, obj *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
			EventuallyCreation(func() error { return actor.Create(ctx, obj.DeepCopy()) }).Should(Succeed())
			stored := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), stored)).To(Succeed())

			return stored
		}
		// denied expects Capsule to reject the claim for the given reason, and
		// fails immediately if the claim is admitted.
		denied := func(actor client.Client, obj *corev1.PersistentVolumeClaim, reason string) {
			Eventually(func(g Gomega) {
				err := actor.Create(ctx, obj.DeepCopy())
				Expect(err).To(HaveOccurred(), "claim %s/%s must not be admitted", obj.Namespace, obj.Name)
				g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected an admission denial: %v", err)
				g.Expect(err).To(MatchError(ContainSubstring(reason)))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
		}
		forbidden := func(class string) string {
			return fmt.Sprintf("Storage Class %s is forbidden for the current Tenant", class)
		}
		mismatch := func(annotation, spec string) string {
			return fmt.Sprintf("Storage Class %q of annotation %s does not match spec.storageClassName %q", annotation, corev1.BetaStorageClassAnnotation, spec)
		}

		By("rejecting an annotation that names another class than the spec")
		denied(ownerA, claim(nsA, "mismatch", new(gold), new(premium)), mismatch(premium, gold))
		denied(ownerA, claim(nsA, "empty-annotation", new(gold), new("")), mismatch("", gold))

		By("validating the class of a claim that only sets the annotation")
		denied(ownerA, claim(nsA, "annotation-forbidden", nil, new(premium)), forbidden(premium))
		stored := admitted(ownerA, claim(nsA, "annotation-allowed", nil, new(gold)))
		Expect(stored.Annotations).To(HaveKeyWithValue(corev1.BetaStorageClassAnnotation, gold))
		Expect(stored.Spec.StorageClassName).To(BeNil())

		By("admitting a claim whose annotation and spec match an allowed class")
		stored = admitted(ownerA, claim(nsA, "match", new(gold), new(gold)))
		Expect(stored.Spec.StorageClassName).To(Equal(new(gold)))
		denied(ownerA, claim(nsA, "match-forbidden", new(premium), new(premium)), forbidden(premium))

		By("letting Kubernetes copy the annotation's class into the spec of an existing claim")
		Eventually(func() error {
			obj := &corev1.PersistentVolumeClaim{}
			if err := ownerA.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: "annotation-allowed"}, obj); err != nil {
				return err
			}
			obj.Spec.StorageClassName = new(gold)

			return ownerA.Update(ctx, obj)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		By("evaluating each tenant's own allow-list")
		stored = admitted(ownerB, claim(nsB, "annotation-allowed", nil, new(premium)))
		Expect(stored.Annotations).To(HaveKeyWithValue(corev1.BetaStorageClassAnnotation, premium))
		denied(ownerB, claim(nsB, "annotation-forbidden", nil, new(gold)), forbidden(gold))
		denied(ownerB, claim(nsB, "mismatch", new(premium), new(gold)), mismatch(gold, premium))

		By("not applying the tenant default to a claim that sets the annotation")
		stored = admitted(ownerC, claim(nsC, "annotation-allowed", nil, new(silver)))
		Expect(stored.Spec.StorageClassName).To(BeNil(), "the default must not override the annotation's class")
		denied(ownerC, claim(nsC, "annotation-forbidden", nil, new(premium)), forbidden(premium))

		By("still applying the tenant default to a claim without a class")
		stored = admitted(ownerC, claim(nsC, "omitted", nil, nil))
		Expect(stored.Spec.StorageClassName).To(Equal(new(gold)))
		Expect(stored.Annotations).NotTo(HaveKey(corev1.BetaStorageClassAnnotation))

		By("validating the claims the StatefulSet controller creates from templates")
		statefulSet := func(name string, spec, annotation *string) *appsv1.StatefulSet {
			labels := map[string]string{"app": name}

			return &appsv1.StatefulSet{
				Name: name, Namespace: nsA.Name, Labels: map[string]string{"env": "e2e"},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(1)),
					Selector: &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec: corev1.PodSpec{
							SecurityContext: nobodyPodSecurityContext(),
							Containers:      []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10", SecurityContext: restrictedContainerSecurityContext()}},
						},
					},
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{Name: "data", Annotations: annotations(annotation), Spec: claimSpec(spec)}},
				},
			}
		}
		controllerClaim := func(name string) client.ObjectKey {
			return client.ObjectKey{Namespace: nsA.Name, Name: "data-" + name + "-0"}
		}

		EventuallyCreation(func() error { return ownerA.Create(ctx, statefulSet("allowed", new(gold), new(gold))) }).Should(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, controllerClaim("allowed"), &corev1.PersistentVolumeClaim{})
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

		EventuallyCreation(func() error { return ownerA.Create(ctx, statefulSet("bypass", new(gold), new(premium))) }).Should(Succeed())
		// The controller reports why it couldn't create the claim on the StatefulSet.
		Eventually(func(g Gomega) {
			list := &corev1.EventList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(nsA.Name))).To(Succeed())
			g.Expect(list.Items).To(ContainElement(Satisfy(func(event corev1.Event) bool {
				return event.InvolvedObject.Kind == "StatefulSet" && event.InvolvedObject.Name == "bypass" &&
					event.Reason == "FailedCreate" && strings.Contains(event.Message, mismatch(premium, gold))
			})))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, controllerClaim("bypass"), &corev1.PersistentVolumeClaim{}))).To(BeTrue())
	})
})
