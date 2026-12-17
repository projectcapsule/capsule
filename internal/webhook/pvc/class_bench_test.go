// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package pvc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
	"github.com/projectcapsule/capsule/pkg/runtime/handlers"
)

// BenchmarkPVCStorageClassAdmission measures the validating PVC chain, as
// registered by the controller, deciding on the class Kubernetes uses for a
// claim: the beta annotation first, then spec.storageClassName.
func BenchmarkPVCStorageClassAdmission(b *testing.B) {
	type claim struct {
		spec       *string
		annotation *string
	}

	cases := []struct {
		name    string
		update  bool
		old     claim
		new     claim
		allowed bool
	}{
		{name: "create/spec-allowed", new: claim{spec: new("gold")}, allowed: true},
		{name: "create/spec-forbidden", new: claim{spec: new("premium")}},
		{name: "create/spec-selector", new: claim{spec: new("labelled")}, allowed: true},
		{name: "create/annotation-match", new: claim{spec: new("gold"), annotation: new("gold")}, allowed: true},
		{name: "create/annotation-mismatch", new: claim{spec: new("gold"), annotation: new("premium")}},
		{name: "create/annotation-only-allowed", new: claim{annotation: new("gold")}, allowed: true},
		{name: "update/class-unchanged", update: true, old: claim{spec: new("gold")}, new: claim{spec: new("gold")}, allowed: true},
		{name: "update/class-set-allowed", update: true, new: claim{spec: new("gold")}, allowed: true},
		{name: "update/class-set-forbidden", update: true, new: claim{spec: new("premium")}},
	}

	for _, tenants := range []int{1, 100} {
		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/tenants=%d", tc.name, tenants), func(b *testing.B) {
				scheme := runtime.NewScheme()
				for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme, capsulev1beta2.AddToScheme} {
					if err := add(scheme); err != nil {
						b.Fatal(err)
					}
				}

				objects := make([]client.Object, 0, tenants+2)
				for i := range tenants {
					objects = append(objects, &capsulev1beta2.Tenant{
						Name: fmt.Sprintf("tenant-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i)),
						Spec: capsulev1beta2.TenantSpec{StorageClasses: &api.DefaultAllowedListSpec{
							Exact:       []string{"gold"},
							MatchLabels: map[string]string{"tier": "tenant"},
						}},
					})
				}
				objects = append(objects,
					&corev1.Namespace{
						Name: "solar", OwnerReferences: []metav1.OwnerReference{{
							APIVersion: capsulev1beta2.GroupVersion.String(), Kind: "Tenant", Name: "tenant-0", UID: "uid-0",
						}}},
					&storagev1.StorageClass{Name: "labelled", Labels: map[string]string{"tier": "tenant"}},
				)
				reader := &pvcCountingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}

				build := func(c claim) []byte {
					pvc := &corev1.PersistentVolumeClaim{
						Name: "data", Namespace: "solar",
						Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: c.spec},
					}
					if c.annotation != nil {
						pvc.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: *c.annotation}
					}

					raw, err := json.Marshal(pvc)
					if err != nil {
						b.Fatal(err)
					}

					return raw
				}

				request := admission.Request{
					Operation: admissionv1.Create, Namespace: "solar",
					Object: runtime.RawExtension{Raw: build(tc.new)}}
				chain := Handler(PersistentVolumeValidatingVolume(nil), PersistentVolumeValidatingClass())
				decoder := admission.NewDecoder(scheme)
				recorder := events.NewDiscardRecorder()

				var handler handlers.Func
				if tc.update {
					request.Operation = admissionv1.Update
					request.OldObject = runtime.RawExtension{Raw: build(tc.old)}
					handler = chain.OnUpdate(nil, reader, decoder, recorder)
				} else {
					handler = chain.OnCreate(nil, reader, decoder, recorder)
				}

				ctx := context.Background()

				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					response := handler(ctx, request)
					if allowed := response == nil || response.Allowed; allowed != tc.allowed {
						b.Fatalf("allowed = %v, want %v: %#v", allowed, tc.allowed, response)
					}
				}

				b.ReportMetric(float64(reader.gets)/float64(b.N), "gets/op")
			})
		}
	}
}
