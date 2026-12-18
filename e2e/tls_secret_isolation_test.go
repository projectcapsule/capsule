// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/base64"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/projectcapsule/capsule/pkg/api/rbac"
	"github.com/projectcapsule/capsule/pkg/runtime/cert"
)

var _ = Describe("TLS Secret isolation", Serial, Label("tls", "tls-secret-isolation"), func() {
	It("ignores tenant CA injection while renewing the controller certificate with its established CA", func() {
		ctx := context.Background()
		configuration := &capsulev1beta2.CapsuleConfiguration{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: defaultConfigurationName}, configuration)).To(Succeed())
		Expect(configuration.Spec.EnableTLSReconciler).To(BeTrue(), "requires the self-signed TLS e2e installation")
		secretKey := client.ObjectKey{Namespace: ControllerNamespace, Name: configuration.Spec.CapsuleResources.TLSSecretName}
		original := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, original)).To(Succeed())
		trustedCA := original.Data[corev1.ServiceAccountRootCAKey]
		Expect(trustedCA).NotTo(BeEmpty())
		Expect(original.Data["ca.key"]).NotTo(BeEmpty())
		serving, err := cert.GetCertificateFromBytes(original.Data[corev1.TLSCertKey])
		Expect(err).NotTo(HaveOccurred())

		targets := []client.Object{
			&admissionv1.MutatingWebhookConfiguration{Name: string(configuration.Spec.Admission.Mutating.Name)},
			&admissionv1.ValidatingWebhookConfiguration{Name: string(configuration.Spec.Admission.Validating.Name)},
		}
		for _, name := range []string{"tenants.capsule.clastix.io", "capsuleconfigurations.capsule.clastix.io"} {
			crd := &unstructured.Unstructured{}
			crd.SetAPIVersion("apiextensions.k8s.io/v1")
			crd.SetKind("CustomResourceDefinition")
			crd.SetName(name)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), crd)).To(Succeed())
			conversion, hadConversion, err := unstructured.NestedFieldCopy(crd.Object, "spec", "conversion")
			Expect(err).NotTo(HaveOccurred())
			// Helm CRDs may use None conversion. Install a real webhook conversion
			// fixture so this scenario also exercises the TLS controller's CRD watch.
			DeferCleanup(func() {
				Eventually(func() error {
					fresh := crd.DeepCopy()
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), fresh); err != nil {
						return err
					}
					if hadConversion {
						if err := unstructured.SetNestedField(fresh.Object, conversion, "spec", "conversion"); err != nil {
							return err
						}
					} else {
						unstructured.RemoveNestedField(fresh.Object, "spec", "conversion")
					}
					return k8sClient.Update(ctx, fresh)
				}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			})
			Eventually(func() error {
				fresh := crd.DeepCopy()
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(crd), fresh); err != nil {
					return err
				}
				if err := unstructured.SetNestedField(fresh.Object, map[string]any{
					"strategy": "Webhook",
					"webhook": map[string]any{
						"conversionReviewVersions": []any{"v1"},
						"clientConfig": map[string]any{
							"caBundle": base64.StdEncoding.EncodeToString(trustedCA),
							"service":  map[string]any{"namespace": ControllerNamespace, "name": configuration.Spec.Admission.ServiceName, "path": "/convert", "port": int64(443)},
						},
					},
				}, "spec", "conversion"); err != nil {
					return err
				}
				return k8sClient.Update(ctx, fresh)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			targets = append(targets, crd)
		}
		checkTrust := func(g Gomega) {
			for _, target := range targets {
				fresh := target.DeepCopyObject().(client.Object)
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(target), fresh)).To(Succeed())
				switch obj := fresh.(type) {
				case *admissionv1.MutatingWebhookConfiguration:
					g.Expect(obj.Webhooks).NotTo(BeEmpty())
					for _, hook := range obj.Webhooks {
						g.Expect(hook.ClientConfig.CABundle).To(Equal(trustedCA), "mutating trust must come from the controller namespace")
					}
				case *admissionv1.ValidatingWebhookConfiguration:
					g.Expect(obj.Webhooks).NotTo(BeEmpty())
					for _, hook := range obj.Webhooks {
						g.Expect(hook.ClientConfig.CABundle).To(Equal(trustedCA), "validating trust must come from the controller namespace")
					}
				case *unstructured.Unstructured:
					bundle, found, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "conversion", "webhook", "clientConfig", "caBundle")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(found).To(BeTrue(), "expected managed conversion trust on %s", obj.GetName())
					g.Expect(bundle).To(Equal(base64.StdEncoding.EncodeToString(trustedCA)))
				}
			}
		}
		Eventually(checkTrust, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		// If a regression poisons trust, enqueue the legitimate Secret before
		// fixture cleanup so admission can recover with the established CA.
		restoreTrust := func() {
			Eventually(func() error {
				fresh := &corev1.Secret{}
				if err := k8sClient.Get(ctx, secretKey, fresh); err != nil {
					return err
				}
				if fresh.Annotations == nil {
					fresh.Annotations = map[string]string{}
				}
				fresh.Annotations["e2e.projectcapsule.dev/tls-reconcile"] = rand.String(8)
				return k8sClient.Update(ctx, fresh)
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Eventually(checkTrust, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		}

		var fixtures []struct {
			namespace string
			owner     rbac.UserSpec
		}
		for _, suffix := range []string{"a", "b"} {
			name := "tls-isolation-" + suffix + "-" + rand.String(6)
			tnt := &capsulev1beta2.Tenant{Name: name, Labels: map[string]string{"env": "e2e"}, Spec: capsulev1beta2.TenantSpec{Owners: rbac.OwnerListSpec{{Name: name, Kind: "User"}}}}
			Expect(k8sClient.Create(ctx, tnt)).To(Succeed())
			DeferCleanup(DeleteInBackground, tnt)
			TenantReadyTrue(tnt)
			ns := NewNamespace(name, map[string]string{meta.TenantLabel: tnt.Name})
			owner := tnt.Spec.Owners[0].UserSpec
			NamespaceCreation(ns, owner, defaultTimeoutInterval).Should(Succeed())
			DeferCleanup(func() { DeleteNamespaceInBackground(ctx, ns.Name) })
			DeferCleanup(restoreTrust)
			TenantNamespaceReady(tnt, ns, 1)
			fixtures = append(fixtures, struct {
				namespace string
				owner     rbac.UserSpec
			}{ns.Name, owner})
		}
		for _, fixture := range fixtures {
			actor := ownerClient(fixture.owner)
			ca, err := cert.GenerateCertificateAuthority()
			Expect(err).NotTo(HaveOccurred())
			caPEM, err := ca.CACertificatePem()
			Expect(err).NotTo(HaveOccurred())
			crt, key, err := ca.GenerateCertificate(cert.NewCertOpts(time.Now().Add(180*24*time.Hour), cert.CertificateSANs{DNSNames: serving.DNSNames, IPAddrs: serving.IPAddresses}))
			Expect(err).NotTo(HaveOccurred())
			data := map[string][]byte{corev1.ServiceAccountRootCAKey: caPEM.Bytes(), corev1.TLSCertKey: crt.Bytes(), corev1.TLSPrivateKeyKey: key.Bytes()}
			foreign := &corev1.Secret{Name: secretKey.Name, Namespace: fixture.namespace, Labels: map[string]string{"env": "e2e"}, Type: corev1.SecretTypeTLS, Data: data}
			By("allowing a tenant owner to store a valid same-name TLS Secret without changing global trust")
			_, err = actor.CoreV1().Secrets(fixture.namespace).Create(ctx, foreign, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				persisted, err := actor.CoreV1().Secrets(fixture.namespace).Get(ctx, foreign.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(persisted.Data).To(Equal(data))
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Consistently(checkTrust, 5*time.Second, defaultPollInterval).Should(Succeed())
			Eventually(func() error {
				fresh, err := actor.CoreV1().Secrets(fixture.namespace).Get(ctx, foreign.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				if fresh.Annotations == nil {
					fresh.Annotations = map[string]string{}
				}
				fresh.Annotations["e2e.projectcapsule.dev/update"] = "true"
				_, err = actor.CoreV1().Secrets(fixture.namespace).Update(ctx, fresh, metav1.UpdateOptions{})
				return err
			}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
			Consistently(checkTrust, 5*time.Second, defaultPollInterval).Should(Succeed())
			Expect(actor.CoreV1().Secrets(fixture.namespace).Delete(ctx, foreign.Name, metav1.DeleteOptions{})).To(Succeed())
			Consistently(checkTrust, 5*time.Second, defaultPollInterval).Should(Succeed())
		}

		By("renewing missing serving material only in the configured controller Secret")
		Eventually(func() error {
			fresh := &corev1.Secret{}
			if err := k8sClient.Get(ctx, secretKey, fresh); err != nil {
				return err
			}
			fresh.Data[corev1.TLSCertKey] = []byte{}
			fresh.Data[corev1.TLSPrivateKeyKey] = []byte{}
			return k8sClient.Update(ctx, fresh)
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			fresh := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, secretKey, fresh)).To(Succeed())
			g.Expect(fresh.Data[corev1.ServiceAccountRootCAKey]).To(Equal(trustedCA))
			g.Expect(fresh.Data[corev1.TLSCertKey]).NotTo(BeEmpty())
			g.Expect(fresh.Data[corev1.TLSCertKey]).NotTo(Equal(original.Data[corev1.TLSCertKey]))
			g.Expect(fresh.Data[corev1.TLSPrivateKeyKey]).NotTo(BeEmpty())
		}, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
		Eventually(checkTrust, defaultTimeoutInterval, defaultPollInterval).Should(Succeed())
	})
})
