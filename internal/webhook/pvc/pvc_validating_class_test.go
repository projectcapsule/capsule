// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package pvc

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	"github.com/projectcapsule/capsule/pkg/api"
	"github.com/projectcapsule/capsule/pkg/runtime/events"
)

// Kubernetes resolves a claim's class from the deprecated
// volume.beta.kubernetes.io/storage-class annotation before spec.storageClassName
// (k8s.io/component-helpers/storage/volume.GetPersistentVolumeClaimClass). The API
// server doesn't require both to match on CREATE, and lets an unset class be set
// on UPDATE. The Tenant's StorageClass allow-list must validate the class
// Kubernetes uses. Cases from GHSA-j46m-jg7v-mcch.
func TestPersistentVolumeValidatingClass(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}

	allowList := func(defaultClass string, exact ...string) *api.DefaultAllowedListSpec {
		return &api.DefaultAllowedListSpec{
			Default:     defaultClass,
			Exact:       exact,
			MatchLabels: map[string]string{"tier": "tenant"},
		}
	}

	type claim struct {
		spec       *string
		annotation *string
	}

	const (
		forbidden = "Storage Class premium is forbidden for the current Tenant"
		mismatch  = `Storage Class "premium" of annotation volume.beta.kubernetes.io/storage-class does not match spec.storageClassName "gold"`
	)

	cases := []struct {
		name        string
		storage     *api.DefaultAllowedListSpec
		noAllowList bool
		update      bool
		old         claim
		new         claim
		wantDenial  string
		wantGets    int
	}{
		// CREATE
		{name: "create: allowed spec, no annotation", new: claim{spec: new("gold")}},
		{name: "create: forbidden spec, no annotation", new: claim{spec: new("premium")}, wantDenial: forbidden, wantGets: 1},
		{name: "create: allowed spec, forbidden annotation", new: claim{spec: new("gold"), annotation: new("premium")}, wantDenial: mismatch},
		{name: "create: forbidden annotation only", new: claim{annotation: new("premium")}, wantDenial: forbidden, wantGets: 1},
		{name: "create: allowed annotation only", new: claim{annotation: new("gold")}},
		{name: "create: matching spec and annotation", new: claim{spec: new("gold"), annotation: new("gold")}},
		{name: "create: matching forbidden spec and annotation", new: claim{spec: new("premium"), annotation: new("premium")}, wantDenial: forbidden, wantGets: 1},
		{name: "create: allowed spec, empty annotation", new: claim{spec: new("gold"), annotation: new("")}, wantDenial: `Storage Class "" of annotation`},
		{name: "create: no class", new: claim{}, wantDenial: "A valid Storage Class must be used"},
		{name: "create: spec selected by label", new: claim{spec: new("labelled")}, wantGets: 1},
		{name: "create: annotation selected by label", new: claim{annotation: new("labelled")}, wantGets: 1},
		{name: "create: allowed non-default annotation with a tenant default", storage: allowList("gold", "gold", "silver"), new: claim{annotation: new("silver")}},
		{name: "create: no allow-list", noAllowList: true, new: claim{spec: new("gold"), annotation: new("premium")}},
		// UPDATE
		{name: "update: unchanged class", update: true, old: claim{spec: new("gold")}, new: claim{spec: new("gold")}},
		{name: "update: unset class stays unset", update: true},
		{name: "update: unset class set to a forbidden one", update: true, new: claim{spec: new("premium")}, wantDenial: forbidden, wantGets: 1},
		{name: "update: unset class set to an allowed one", update: true, new: claim{spec: new("gold")}},
		{name: "update: unset class set to one selected by label", update: true, new: claim{spec: new("labelled")}, wantGets: 1},
		{name: "update: spec set to the annotation's class", update: true, old: claim{annotation: new("gold")}, new: claim{spec: new("gold"), annotation: new("gold")}},
		{name: "update: claim admitted before the fix keeps its class", update: true, old: claim{spec: new("gold"), annotation: new("premium")}, new: claim{spec: new("gold"), annotation: new("premium")}},
		{name: "update: no allow-list", noAllowList: true, update: true, new: claim{spec: new("premium")}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			storage := tc.storage
			switch {
			case tc.noAllowList:
				storage = nil
			case storage == nil:
				storage = allowList("", "gold")
			}

			tnt := &capsulev1beta2.Tenant{
				Name: "solar",
				Spec: capsulev1beta2.TenantSpec{StorageClasses: storage},
			}

			build := func(c claim) *corev1.PersistentVolumeClaim {
				pvc := &corev1.PersistentVolumeClaim{
					Name: "data", Namespace: "solar",
					Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: c.spec},
				}
				if c.annotation != nil {
					pvc.Annotations = map[string]string{corev1.BetaStorageClassAnnotation: *c.annotation}
				}

				return pvc
			}

			reader := &pvcCountingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				&storagev1.StorageClass{Name: "labelled", Labels: map[string]string{"tier": "tenant"}},
			).Build()}
			decoder := admission.NewDecoder(scheme)
			recorder := events.NewDiscardRecorder()
			pvc := build(tc.new)

			var response *admission.Response
			if tc.update {
				old := build(tc.old)
				response = PersistentVolumeValidatingClass().OnUpdate(nil, reader, old, pvc, decoder, recorder, tnt)(
					context.Background(), pvcUpdateAdmissionRequest(t, old, pvc))
			} else {
				response = PersistentVolumeValidatingClass().OnCreate(nil, reader, pvc, decoder, recorder, tnt)(
					context.Background(), pvcAdmissionRequest(t, pvc))
			}

			switch {
			case tc.wantDenial == "" && response != nil && !response.Allowed:
				t.Fatalf("denied: %s", response.Result.Message)
			case tc.wantDenial != "" && (response == nil || response.Allowed):
				t.Fatalf("allowed, want a denial containing %q", tc.wantDenial)
			case tc.wantDenial != "" && !strings.Contains(response.Result.Message, tc.wantDenial):
				t.Fatalf("denial = %q, want it to contain %q", response.Result.Message, tc.wantDenial)
			}

			if reader.gets != tc.wantGets {
				t.Fatalf("StorageClass gets = %d, want %d", reader.gets, tc.wantGets)
			}
		})
	}
}

// A claim's annotation and spec are never mutated by the validation.
func TestPersistentVolumeValidatingClassDoesNotMutateTheClaim(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	tnt := &capsulev1beta2.Tenant{
		Name: "solar",
		Spec: capsulev1beta2.TenantSpec{StorageClasses: &api.DefaultAllowedListSpec{
			Exact: []string{"gold"},
		}},
	}
	pvc := &corev1.PersistentVolumeClaim{
		Name: "data", Namespace: "solar",
		Annotations: map[string]string{corev1.BetaStorageClassAnnotation: "gold"},
	}
	want := pvc.DeepCopy()
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()

	if response := PersistentVolumeValidatingClass().OnCreate(nil, reader, pvc, admission.NewDecoder(scheme), events.NewDiscardRecorder(), tnt)(
		context.Background(), pvcAdmissionRequest(t, pvc)); response != nil && !response.Allowed {
		t.Fatalf("denied: %s", response.Result.Message)
	}

	if pvc.Spec.StorageClassName != nil || pvc.Annotations[corev1.BetaStorageClassAnnotation] != want.Annotations[corev1.BetaStorageClassAnnotation] {
		t.Fatalf("claim was mutated: %#v", pvc)
	}
}
