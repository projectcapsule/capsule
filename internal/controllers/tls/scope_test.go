// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
)

func TestTLSSecretPredicate(t *testing.T) {
	t.Parallel()
	key := client.ObjectKey{Namespace: "custom-system", Name: "custom-tls"}
	p := tlsSecretPredicate(key)
	for _, tt := range []struct {
		name   string
		object client.Object
		want   bool
	}{
		{name: "configured secret", object: &corev1.Secret{Namespace: key.Namespace, Name: key.Name}, want: true},
		{name: "tenant secret", object: &corev1.Secret{Namespace: "tenant-a", Name: key.Name}},
		{name: "other tenant secret", object: &corev1.Secret{Namespace: "tenant-b", Name: key.Name}},
		{name: "other name", object: &corev1.Secret{Namespace: key.Namespace, Name: testSecretName}},
		{name: "empty namespace", object: &corev1.Secret{Name: key.Name}},
		{name: "nil object"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for operation, got := range map[string]bool{
				"create":  p.Create(event.CreateEvent{Object: tt.object}),
				"update":  p.Update(event.UpdateEvent{ObjectOld: tt.object, ObjectNew: tt.object}),
				"delete":  p.Delete(event.DeleteEvent{Object: tt.object}),
				"generic": p.Generic(event.GenericEvent{Object: tt.object}),
			} {
				if got != tt.want {
					t.Errorf("%s = %t, want %t", operation, got, tt.want)
				}
			}
		})
	}
}

func TestReconcileIgnoresUnmanagedSecrets(t *testing.T) {
	t.Parallel()

	ca, crt, key := generateTestTLSMaterial(t, testWebhookSANs())
	for _, request := range []reconcile.Request{
		{Namespace: "tenant-a", Name: testSecretName},
		{Namespace: "tenant-b", Name: testSecretName},
		{Namespace: "tenant-a"},
		{Namespace: testNamespace, Name: "other-secret"},
		{Name: "other-secret"},
	} {
		t.Run(request.NamespacedName.String(), func(t *testing.T) {
			foreign := testTLSSecret(ca, crt, key)
			foreign.Namespace, foreign.Name = request.Namespace, request.Name
			if foreign.Namespace == "" {
				foreign.Namespace = testNamespace
			}
			if foreign.Name == "" {
				foreign.Name = testSecretName
			}
			objects := append(testTrustObjects([]byte("original-ca")), testTLSSecret(nil, nil, nil), foreign)
			r, base := newTestTLSReconciler(t, objects...)
			before := snapshotTestObjects(t, base, objects)
			// A foreign request must stop before reading any Secret or trust target.
			// Configuration access is permitted for the configured-name check.
			r.Client = interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					t.Fatalf("unmanaged request read %T %s", obj, k)
					return nil
				},
			})
			result, err := r.Reconcile(t.Context(), request)
			if err != nil || result != (reconcile.Result{}) {
				t.Fatalf("unmanaged request = (%+v, %v), want no-op", result, err)
			}
			assertTestObjectsUnchanged(t, base, before)
		})
	}
}

func TestReconcileManagedSecretDefaultsAndCustomKey(t *testing.T) {
	t.Parallel()

	for _, request := range []reconcile.Request{
		{Namespace: "custom-system", Name: "custom-tls"},
		{Namespace: "custom-system"},
		{Name: "custom-tls"},
		{},
	} {
		t.Run(request.NamespacedName.String(), func(t *testing.T) {
			r, c := newTestTLSReconciler(t, testTrustObjects([]byte("old-ca"))...)
			r.Namespace = "custom-system"
			cfg := &capsulev1beta2.CapsuleConfiguration{}
			if err := c.Get(t.Context(), client.ObjectKey{Name: "capsule"}, cfg); err != nil {
				t.Fatal(err)
			}
			cfg.Spec.CapsuleResources.TLSSecretName = "custom-tls"
			if err := c.Update(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			result, err := r.Reconcile(t.Context(), request)
			if err != nil || result.RequeueAfter <= 0 {
				t.Fatalf("managed request = (%+v, %v), want scheduled renewal", result, err)
			}
			secret := &corev1.Secret{}
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: r.Namespace, Name: "custom-tls"}, secret); err != nil {
				t.Fatal(err)
			}
			for _, obj := range testTrustObjects(secret.Data[corev1.ServiceAccountRootCAKey]) {
				got := obj.DeepCopyObject().(client.Object)
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), got); err != nil {
					t.Fatal(err)
				}
				switch v := got.(type) {
				case *admissionv1.MutatingWebhookConfiguration:
					if !reflect.DeepEqual(v.Webhooks, obj.(*admissionv1.MutatingWebhookConfiguration).Webhooks) {
						t.Fatal("mutating trust was not updated")
					}
				case *admissionv1.ValidatingWebhookConfiguration:
					if !reflect.DeepEqual(v.Webhooks, obj.(*admissionv1.ValidatingWebhookConfiguration).Webhooks) {
						t.Fatal("validating trust was not updated")
					}
				case *apiextensionsv1.CustomResourceDefinition:
					if !reflect.DeepEqual(v.Spec.Conversion, obj.(*apiextensionsv1.CustomResourceDefinition).Spec.Conversion) {
						t.Fatal("conversion trust was not updated")
					}
				}
			}
		})
	}
}

func TestReconcileCertificatesRejectsUnmanagedSecret(t *testing.T) {
	t.Parallel()
	for _, key := range []client.ObjectKey{
		{Namespace: "tenant-a", Name: testSecretName},
		{Namespace: testNamespace, Name: "other-secret"},
	} {
		t.Run(key.String(), func(t *testing.T) {
			secret := testTLSSecret(nil, nil, nil)
			secret.Namespace, secret.Name = key.Namespace, key.Name
			r, c := newTestTLSReconciler(t, secret)
			persisted := snapshotTestObjects(t, c, []client.Object{secret})
			before := secret.DeepCopy()
			err := r.ReconcileCertificates(t.Context(), logr.Discard(), secret)
			if err == nil || !strings.Contains(err.Error(), "unmanaged TLS Secret") {
				t.Fatalf("expected unmanaged TLS Secret error, got %v", err)
			}
			if !reflect.DeepEqual(before, secret) {
				t.Fatal("unmanaged input was mutated")
			}
			assertTestObjectsUnchanged(t, c, persisted)
		})
	}
}

func testTrustObjects(ca []byte) []client.Object {
	objects := []client.Object{
		&admissionv1.MutatingWebhookConfiguration{Name: testMutatingConfiguration, Webhooks: []admissionv1.MutatingWebhook{{Name: "mutating.example.com", ClientConfig: admissionv1.WebhookClientConfig{CABundle: ca}}}},
		&admissionv1.ValidatingWebhookConfiguration{Name: testValidatingConfiguration, Webhooks: []admissionv1.ValidatingWebhook{{Name: "validating.example.com", ClientConfig: admissionv1.WebhookClientConfig{CABundle: ca}}}},
	}
	for _, name := range []string{"tenants.capsule.clastix.io", "capsuleconfigurations.capsule.clastix.io"} {
		objects = append(objects, &apiextensionsv1.CustomResourceDefinition{Name: name, Spec: apiextensionsv1.CustomResourceDefinitionSpec{Conversion: &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.WebhookConverter, Webhook: &apiextensionsv1.WebhookConversion{ClientConfig: &apiextensionsv1.WebhookClientConfig{CABundle: ca}}}}})
	}
	return objects
}

func assertTestObjectsUnchanged(t *testing.T, c client.Client, objects []client.Object) {
	t.Helper()
	for _, obj := range objects {
		got := obj.DeepCopyObject().(client.Object)
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(obj, got) {
			t.Fatalf("unmanaged request changed %T %s", obj, client.ObjectKeyFromObject(obj))
		}
	}
}

func snapshotTestObjects(t *testing.T, c client.Client, objects []client.Object) []client.Object {
	t.Helper()
	snapshots := make([]client.Object, 0, len(objects))
	for _, obj := range objects {
		fresh := obj.DeepCopyObject().(client.Object)
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), fresh); err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, fresh)
	}
	return snapshots
}
