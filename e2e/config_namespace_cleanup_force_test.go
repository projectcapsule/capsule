// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/runtime/configuration"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
)

var _ = Describe("namespace cleanup forced finalizer removal", Serial, Label("config", "namespace-cleanup", "termination"), func() {
	const hold = "e2e.projectcapsule.dev/release-hardware"

	It("leaves finalizers to their controllers while disabled, removes them once enabled and preserves other tenants", func() {
		ctx := context.Background()
		preserveNamespaceCleanup(ctx)

		// No grace period, so only the switch can hold the finalizers.
		ModifyCapsuleConfigurationOpts(func(configuration *capsulev1beta2.CapsuleConfiguration) {
			configuration.Spec.NamespaceCleanup = capsulev1beta2.NamespaceCleanupConfiguration{
				GracePeriod:           &metav1.Duration{},
				ForceFinalizerRemoval: new(false),
			}
		})

		prefix := "e2e-cleanup-force-" + rand.String(6)
		nsA := cleanupTenantNamespace(ctx, prefix+"-a")
		nsB := cleanupTenantNamespace(ctx, prefix+"-b")
		plain := heldConfigMap(ctx, nsA.Name, "plain")
		released := heldConfigMap(ctx, nsA.Name, "released", hold)
		held := heldConfigMap(ctx, nsA.Name, "held", hold)
		preserved := heldConfigMap(ctx, nsB.Name, "preserved", hold)

		By("deleting tenant A's namespace")
		Expect(k8sClient.Delete(ctx, nsA)).To(Succeed())

		By("deleting its objects but keeping the finalizers across cleanup passes")
		expectConfigMapRemoved(ctx, plain)
		Consistently(func(g Gomega) {
			for _, obj := range []*corev1.ConfigMap{released, held} {
				current := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed())
				g.Expect(current.DeletionTimestamp).NotTo(BeNil())
				g.Expect(current.Finalizers).To(ConsistOf(hold))
			}
		}, 4*namespaceCleanupRetryPeriod, defaultPollInterval).Should(Succeed())
		Expect(forcedCleanupEvents(ctx, nsA.Name)).To(BeEmpty())

		By("completing an object whose controller releases its finalizer")
		releaseFinalizers(ctx, released)
		expectConfigMapRemoved(ctx, released)

		By("removing the remaining finalizer once the switch is enabled")
		ModifyCapsuleConfigurationOpts(func(configuration *capsulev1beta2.CapsuleConfiguration) {
			configuration.Spec.NamespaceCleanup.ForceFinalizerRemoval = new(true)
		})
		expectFinalizerReleased(ctx, held, hold)
		expectNamespaceRemoved(ctx, nsA)

		By("reporting the forced cleanup on tenant A's namespace only")
		Eventually(func(g Gomega) {
			reported := forcedCleanupEvents(ctx, nsA.Name)
			g.Expect(reported).NotTo(BeEmpty())
			g.Expect(reported[0].Type).To(Equal(corev1.EventTypeWarning))
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Expect(forcedCleanupEvents(ctx, nsB.Name)).To(BeEmpty())

		By("leaving tenant B's namespace and its finalizer untouched")
		expectUntouched(ctx, nsB, preserved, hold)
	})

	It("warns about retained finalizers relying on the default or having no effect", func() {
		ctx := context.Background()
		preserveNamespaceCleanup(ctx)

		tenantNamespace := cleanupTenantNamespace(ctx, "e2e-cleanup-warn-"+rand.String(6))
		preserved := heldConfigMap(ctx, tenantNamespace.Name, "preserved", hold)

		var warnings bytes.Buffer

		config := rest.CopyConfig(cfg)
		config.WarningHandler = rest.NewWarningWriter(&warnings, rest.WarningWriterOptions{})
		admin, err := client.New(config, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		for _, tc := range []struct {
			force    *bool
			present  string
			excluded []string
		}{
			{present: configuration.ForceFinalizerRemovalDefaultWarning, excluded: []string{configuration.RetainedFinalizersIgnoredWarning}},
			{force: new(false), present: configuration.RetainedFinalizersIgnoredWarning, excluded: []string{configuration.ForceFinalizerRemovalDefaultWarning}},
			{force: new(true), excluded: []string{configuration.ForceFinalizerRemovalDefaultWarning, configuration.RetainedFinalizersIgnoredWarning}},
		} {
			Eventually(func() error {
				warnings.Reset()

				current := &capsulev1beta2.CapsuleConfiguration{}
				if err := admin.Get(ctx, client.ObjectKey{Name: defaultConfigurationName}, current); err != nil {
					return err
				}

				current.Spec.NamespaceCleanup.RetainedFinalizers = []string{hold}
				current.Spec.NamespaceCleanup.ForceFinalizerRemoval = tc.force

				return admin.Update(ctx, current)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())

			Expect(storedNamespaceCleanup(ctx).ForceFinalizerRemoval).To(Equal(tc.force))
			Expect(warnings.String()).To(ContainSubstring(tc.present))
			for _, excluded := range tc.excluded {
				Expect(warnings.String()).NotTo(ContainSubstring(excluded))
			}
		}

		expectUntouched(ctx, tenantNamespace, preserved, hold)
	})
})

func expectConfigMapRemoved(ctx context.Context, obj *corev1.ConfigMap) {
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.ConfigMap{}))
	}, defaultTerminationTimeoutInterval, defaultPollInterval).Should(BeTrue())
}

// forcedCleanupEvents lists the forced cleanups reported on a namespace.
func forcedCleanupEvents(ctx context.Context, namespace string) []eventsv1.Event {
	list := &eventsv1.EventList{}
	// Events regarding cluster-scoped objects are stored in the default namespace.
	Expect(k8sClient.List(ctx, list, client.InNamespace(metav1.NamespaceDefault))).To(Succeed())

	var reported []eventsv1.Event

	for _, event := range list.Items {
		if event.Reason == events.ReasonForcedNamespaceCleanup && event.Regarding.Name == namespace {
			reported = append(reported, event)
		}
	}

	return reported
}
