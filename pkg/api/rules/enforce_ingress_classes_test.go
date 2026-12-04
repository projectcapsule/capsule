// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package rules

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIngressClassesSerializationAndIsolation(t *testing.T) {
	const source = `{"classes":{"gateway":[{"exact":["edge"],"exp":"^public-","selector":{"matchLabels":{"env":"customer"}}}],"ingress":[{"exact":["edge"],"exp":"^public-","selector":{"matchLabels":{"env":"customer"}}}]},"types":["Ingress","Gateway"]}`
	var original NamespaceRuleEnforceIngressBody
	require.NoError(t, json.Unmarshal([]byte(source), &original))
	copy := original.DeepCopy()
	encoded, err := json.Marshal(copy)
	require.NoError(t, err)
	require.JSONEq(t, source, string(encoded))
	copy.Classes.Ingress[0].Exact[0] = "other"
	copy.Classes.Ingress[0].Selector.MatchLabels["env"] = "other"
	copy.Types[0] = IngressTypeRoute
	require.Equal(t, "edge", original.Classes.Ingress[0].Exact[0])
	require.Equal(t, "customer", original.Classes.Ingress[0].Selector.MatchLabels["env"])
	require.Equal(t, IngressTypeIngress, original.Types[0])
	mutation := IngressMutation{Classes: IngressClassMutation{Ingress: "edge"}}
	mutation.DeepCopy().Classes.Ingress = "changed"
	require.Equal(t, "edge", mutation.Classes.Ingress)
}
