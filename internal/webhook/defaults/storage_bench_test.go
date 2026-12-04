// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package defaults

import (
	"fmt"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/pkg/api"
)

func BenchmarkPVCStorageClassDefaults(b *testing.B) {
	cases := []struct {
		name      string
		namespace string
		class     *string
		mutated   bool
	}{
		{name: "omitted-class", namespace: "solar-prod", mutated: true},
		{name: "tenant-default", namespace: "solar-prod", class: new("solar-gold")},
		{name: "existing-class", namespace: "solar-prod", class: new("solar-silver")},
		{name: "cluster-default", namespace: "solar-prod", class: new("standard"), mutated: true},
		{name: "missing-class", namespace: "solar-prod", class: new("default")},
		{name: "no-tenant", namespace: "kube-system", class: new("default")},
	}

	scheme := storageScheme(b)
	decoder := admission.NewDecoder(scheme)

	for _, tenants := range []int{1, 100} {
		// The measured solar tenant, then unrelated tenants with their own
		// defaults growing the indexed lookup, so the cluster holds exactly
		// the number of tenants in the label.
		objects := append([]client.Object{solarTenant()}, storageClasses()...)
		objects = append(objects, storageNamespaceFixtures(solarTenant())...)
		for i := range tenants - 1 {
			objects = append(objects, storageTenant(
				fmt.Sprintf("unrelated-%d", i),
				&api.DefaultAllowedListSpec{Default: fmt.Sprintf("unrelated-%d-gold", i)},
				fmt.Sprintf("unrelated-%d-prod", i),
			))
		}

		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/tenants=%d", tc.name, tenants), func(b *testing.B) {
				c := newStorageClient(b, scheme, nil, objects...)
				request := pvcRequest(b, admissionv1.Create, tc.namespace, tc.class)

				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					response := runPVCDefaults(c, decoder, request)
					if response == nil || !response.Allowed {
						b.Fatalf("unexpected response: %#v", response)
					}

					if mutated := len(response.Patches) > 0; mutated != tc.mutated {
						b.Fatalf("expected mutated=%t, got patches %#v", tc.mutated, response.Patches)
					}
				}

				b.ReportMetric(float64(c.gets.Load())/float64(b.N), "gets/op")
				b.ReportMetric(float64(c.lists.Load())/float64(b.N), "lists/op")
			})
		}
	}
}
