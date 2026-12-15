// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package validation

import (
	"fmt"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/projectcapsule/capsule/pkg/api/rules"
)

func BenchmarkGatewayHostnameVersionAdmission(b *testing.B) {
	for _, version := range []string{"v1", "v1beta1"} {
		for _, size := range []struct{ tenants, rules int }{{1, 1}, {100, 32}} {
			for _, state := range []string{"allow", "deny", "skip"} {
				for _, parallel := range []bool{false, true} {
					b.Run(fmt.Sprintf("%s/tenants=%d/rules=%d/%s/parallel=%v", version, size.tenants, size.rules, state, parallel), func(b *testing.B) {
						f := newGatewayHostnameFixture(b, size.tenants, size.rules)
						requests := makeGatewayBenchmarkRequests(b, size.tenants, version, state)
						for _, req := range requests {
							f.admit(b.Context(), req)
						}
						f.gets.Store(0)
						f.lists.Store(0)
						b.ReportAllocs()
						b.ResetTimer()
						if parallel {
							var next atomic.Uint64
							b.RunParallel(func(pb *testing.PB) {
								for pb.Next() {
									f.admit(b.Context(), requests[next.Add(1)%uint64(len(requests))])
								}
							})
						} else {
							for i := 0; b.Loop(); i++ {
								f.admit(b.Context(), requests[i%len(requests)])
							}
						}
						b.StopTimer()
						b.ReportMetric(float64(f.gets.Load())/float64(b.N), "GET/op")
						b.ReportMetric(float64(f.lists.Load())/float64(b.N), "LIST/op")
					})
				}
			}
		}
	}
}

func makeGatewayBenchmarkRequests(b *testing.B, tenants int, version, state string) []admission.Request {
	b.Helper()
	requests := make([]admission.Request, tenants)
	for i := range tenants {
		host := fmt.Sprintf("tenant-%d.example.com", i)
		if state == "deny" {
			host = "platform.example.com"
		}
		requests[i] = gatewayHostnameRequest(b, i, rules.IngressTypeHTTPRoute, version, host)
		if state == "skip" {
			requests[i].SubResource = "status"
		}
	}
	return requests
}
