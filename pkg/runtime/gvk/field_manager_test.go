// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package gvk_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/projectcapsule/capsule/pkg/runtime/gvk"
)

func TestResourceFieldManagerLength(t *testing.T) {
	const prefix = "3bzzrpaonu5zb"
	for _, length := range []int{127, 128, 129, 300} {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			id := gvk.ResourceID{Namespace: "namespace", Tenant: "tenant"}
			id.Origin = strings.Repeat("x", length-len(prefix+"/"+id.FieldOwner("")))
			legacy := prefix + "/" + id.FieldOwner("")
			got := id.FieldManager(prefix)
			if len(got) > 128 || !utf8.ValidString(got) {
				t.Fatalf("invalid bounded manager (%d bytes): %q", len(got), got)
			}
			if errors := metav1validation.ValidateFieldManager(got, field.NewPath("fieldManager")); len(errors) != 0 {
				t.Fatal(errors)
			}
			if length <= 128 {
				if got != legacy {
					t.Fatalf("valid legacy manager changed: %q != %q", got, legacy)
				}
				return
			}
			sum := sha256.Sum256([]byte(legacy))
			if !strings.HasPrefix(got, prefix+"/namespace/tenant/") || !strings.HasSuffix(got, "/"+hex.EncodeToString(sum[:16])+"/") {
				t.Fatalf("manager must preserve the prefix and hash the complete name: %q", got)
			}
		})
	}
}

func TestResourceFieldManagerIdentity(t *testing.T) {
	const prefix = "3bzzrpaonu5zb"
	id := gvk.ResourceID{Namespace: strings.Repeat("n", 63), Tenant: strings.Repeat("t", 63), Origin: "0/raw-0"}
	want := id.FieldManager(prefix)
	if len(want) != 128 || id.FieldManager(prefix) != want {
		t.Fatalf("expected a deterministic 128-byte manager, got %q", want)
	}
	for _, change := range []string{"tenant", "origin", "namespace", "parent"} {
		other := id
		parent := prefix
		switch change {
		case "tenant":
			other.Tenant = strings.Repeat("t", 62) + "b"
		case "origin":
			other.Origin = "0/raw-1"
		case "namespace":
			other.Namespace = strings.Repeat("n", 62) + "b"
		case "parent":
			parent = "2elz2dfz41umt"
		}
		if other.FieldManager(parent) == want {
			t.Fatalf("changing %s must change the manager", change)
		}
	}
	id.Tenant = strings.Repeat("界", 100)
	if got := id.FieldManager(prefix); !utf8.ValidString(got) || len(got) > 128 {
		t.Fatalf("truncation split a UTF-8 character: %q", got)
	}
	if got := (gvk.ResourceID{}).FieldManager(""); got != "////" {
		t.Fatalf("empty identity changed: %q", got)
	}
}

func BenchmarkResourceFieldManager(b *testing.B) {
	for _, length := range []int{10, 63} {
		b.Run(fmt.Sprintf("name-length=%d", length), func(b *testing.B) {
			id := gvk.ResourceID{Namespace: strings.Repeat("n", length), Tenant: strings.Repeat("t", length), Origin: "0/raw-0"}
			b.ReportAllocs()
			for b.Loop() {
				id.FieldManager("3bzzrpaonu5zb")
			}
		})
	}
}
