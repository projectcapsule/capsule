// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package ruleengine

import "github.com/projectcapsule/capsule/pkg/api/rules"

func validateStorageMutation(path string, storage rules.StorageMutation) error {
	for _, family := range []struct{ name, value string }{{"storage", storage.Classes.Storage}, {"attributes", storage.Classes.Attributes}, {"snapshot", storage.Classes.Snapshot}} {
		if err := validateClassMutationName(path+".classes."+family.name, family.value); err != nil {
			return err
		}
	}

	return nil
}
