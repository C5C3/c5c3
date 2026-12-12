// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package controller — rotation output validation. The operator
// validates the contents of the staging Secret before copying its data onto
// the production keys Secret. Validation is defense-in-depth: even if the
// rotation CronJob is compromised via a supply-chain attack, malformed or
// adversarial keys are rejected by the operator before they reach production.
package controller

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
)

// ErrInvalidKeyFormat is returned when a staged key is not a 44-byte base64url
// string decoding to exactly 32 bytes (the format produced by generateFernetKey).
var ErrInvalidKeyFormat = errors.New("invalid key format")

// ErrDuplicateKeys is returned when two staged keys have identical bytes.
var ErrDuplicateKeys = errors.New("duplicate keys detected")

// ErrKeyCountOutOfRange is returned when the staged key count falls outside
// the configured [minKeys, maxKeys] inclusive range.
var ErrKeyCountOutOfRange = errors.New("key count out of range")

// ErrInvalidKeyName is returned when an imported data key is not the name of a
// key file of a Fernet key repository (0, 1, 2, ... without leading zeros).
var ErrInvalidKeyName = errors.New("invalid key name")

// ErrStagedKeyMissing is returned when an import holds no key 0, the staged
// key that keystone-manage fernet_rotate promotes to the next primary key.
var ErrStagedKeyMissing = errors.New("staged key missing")

// validateRotationOutput enforces the rotation-output contract
//   - len(keys) must lie in [minKeys, maxKeys] inclusive;
//   - each value must be 44 bytes long and decode via base64.URLEncoding to
//     exactly 32 bytes (the format produced by generateFernetKey);
//   - all values must be pairwise distinct (byte-for-byte).
//
// Errors are returned wrapped so callers can match with errors.Is against
// ErrKeyCountOutOfRange, ErrInvalidKeyFormat, or ErrDuplicateKeys. Map keys
// are visited in sorted order so error messages are deterministic.
func validateRotationOutput(keys map[string][]byte, minKeys, maxKeys int) error {
	if len(keys) < minKeys || len(keys) > maxKeys {
		return fmt.Errorf("%w: got %d, want [%d, %d]", ErrKeyCountOutOfRange, len(keys), minKeys, maxKeys)
	}

	indices := make([]string, 0, len(keys))
	for k := range keys {
		indices = append(indices, k)
	}
	sort.Strings(indices)

	for _, idx := range indices {
		value := keys[idx]
		if len(value) != 44 {
			return fmt.Errorf("%w: key %q length=%d, want 44", ErrInvalidKeyFormat, idx, len(value))
		}
		decoded, err := base64.URLEncoding.DecodeString(string(value))
		if err != nil {
			return fmt.Errorf("%w: key %q base64 decode: %w", ErrInvalidKeyFormat, idx, err)
		}
		if len(decoded) != 32 {
			return fmt.Errorf("%w: key %q decoded length=%d, want 32", ErrInvalidKeyFormat, idx, len(decoded))
		}
	}

	for i := 0; i < len(indices); i++ {
		for j := i + 1; j < len(indices); j++ {
			if bytes.Equal(keys[indices[i]], keys[indices[j]]) {
				return fmt.Errorf("%w: keys %q and %q", ErrDuplicateKeys, indices[i], indices[j])
			}
		}
	}

	return nil
}

// importedKeyName matches the file names of a Fernet key repository, the names
// keystone's fernet_utils loads.
var importedKeyName = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// validateImportedKeys checks the data of a key import Secret before an
// adopted Keystone copies it into its key Secret, in this order:
//   - len(keys) lies in [minKeys, maxKeys] (ErrKeyCountOutOfRange);
//   - every data key is a key file name, 0 or a number without a leading zero
//     (ErrInvalidKeyName);
//   - the key 0 is present (ErrStagedKeyMissing);
//   - every value is a Fernet key and no two are equal, as validateRotationOutput
//     checks (ErrInvalidKeyFormat, ErrDuplicateKeys).
//
// A nil map counts as empty. The errors name data keys, never a key value.
func validateImportedKeys(keys map[string][]byte, minKeys, maxKeys int) error {
	if len(keys) < minKeys || len(keys) > maxKeys {
		return fmt.Errorf("%w: got %d, want [%d, %d]", ErrKeyCountOutOfRange, len(keys), minKeys, maxKeys)
	}
	names := make([]string, 0, len(keys))
	for name := range keys {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !importedKeyName.MatchString(name) {
			return fmt.Errorf("%w: key %q is not a key file name (0, 1, 2, ...)", ErrInvalidKeyName, name)
		}
	}
	if _, ok := keys["0"]; !ok {
		return fmt.Errorf("%w: key \"0\" is absent", ErrStagedKeyMissing)
	}
	return validateRotationOutput(keys, minKeys, maxKeys)
}
