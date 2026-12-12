// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for validateRotationOutput.
package controller

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

// TestValidateRotationOutput_CC0081 drives validateRotationOutput through its
// documented success and failure paths.
func TestValidateRotationOutput_CC0081(t *testing.T) {
	mustGenKey := func(t *testing.T) string {
		t.Helper()
		k, err := generateFernetKey()
		if err != nil {
			t.Fatalf("generateFernetKey: %v", err)
		}
		return k
	}

	genKeys := func(t *testing.T, n int) map[string][]byte {
		t.Helper()
		out := make(map[string][]byte, n)
		for i := 0; i < n; i++ {
			out[strconv.Itoa(i)] = []byte(mustGenKey(t))
		}
		return out
	}

	tests := []struct {
		name       string
		keys       func(t *testing.T) map[string][]byte
		minKeys    int
		maxKeys    int
		wantErrIs  error
		wantNilErr bool
	}{
		{
			name:       "accepts_valid_keys",
			keys:       func(t *testing.T) map[string][]byte { return genKeys(t, 3) },
			minKeys:    3,
			maxKeys:    4,
			wantNilErr: true,
		},
		{
			name: "rejects_wrong_length",
			keys: func(t *testing.T) map[string][]byte {
				k := genKeys(t, 3)
				// Replace one value with 32 raw bytes (wrong length, not 44).
				k["1"] = bytes.Repeat([]byte{0xAB}, 32)
				return k
			},
			minKeys:   3,
			maxKeys:   4,
			wantErrIs: ErrInvalidKeyFormat,
		},
		{
			name: "rejects_non_base64",
			keys: func(t *testing.T) map[string][]byte {
				k := genKeys(t, 3)
				// Replace one value with a 44-char string that is not valid base64url.
				k["0"] = []byte(strings.Repeat("!", 44))
				return k
			},
			minKeys:   3,
			maxKeys:   4,
			wantErrIs: ErrInvalidKeyFormat,
		},
		{
			name: "rejects_duplicate_keys",
			keys: func(t *testing.T) map[string][]byte {
				k := genKeys(t, 3)
				// Force two keys to be byte-identical.
				k["2"] = append([]byte(nil), k["1"]...)
				return k
			},
			minKeys:   3,
			maxKeys:   4,
			wantErrIs: ErrDuplicateKeys,
		},
		{
			name:      "rejects_too_few_keys",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, 2) },
			minKeys:   3,
			maxKeys:   4,
			wantErrIs: ErrKeyCountOutOfRange,
		},
		{
			name:      "rejects_too_many_keys",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, 5) },
			minKeys:   3,
			maxKeys:   4,
			wantErrIs: ErrKeyCountOutOfRange,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			err := validateRotationOutput(tc.keys(t), tc.minKeys, tc.maxKeys)
			if tc.wantNilErr {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(errors.Is(err, tc.wantErrIs)).To(BeTrue(), "expected err to wrap %v, got %v", tc.wantErrIs, err)
		})
	}
}

// TestValidateRotationOutput_AcceptsRealFernetKeys_CC0081 confirms that
// keys produced by the real generateFernetKey() helper pass validation
// across the supported count range.
func TestValidateRotationOutput_AcceptsRealFernetKeys_CC0081(t *testing.T) {
	g := NewGomegaWithT(t)

	const maxKeys = 4

	for _, n := range []int{3, 4, maxKeys} {
		data := make(map[string][]byte, n)
		for i := 0; i < n; i++ {
			k, err := generateFernetKey()
			g.Expect(err).NotTo(HaveOccurred())

			// Sanity: the helper must produce the 44-char base64url format we validate.
			g.Expect(k).To(HaveLen(44))
			decoded, derr := base64.URLEncoding.DecodeString(k)
			g.Expect(derr).NotTo(HaveOccurred())
			g.Expect(decoded).To(HaveLen(32))

			data[strconv.Itoa(i)] = []byte(k)
		}

		g.Expect(validateRotationOutput(data, 3, maxKeys)).To(Succeed(), "n=%d", n)
	}
}

// TestValidateImportedKeys drives validateImportedKeys through every rule it
// checks, in order, and pins that no error names a key value.
func TestValidateImportedKeys(t *testing.T) {
	genKeys := func(t *testing.T, names ...string) map[string][]byte {
		t.Helper()
		out := make(map[string][]byte, len(names))
		for _, name := range names {
			k, err := generateFernetKey()
			if err != nil {
				t.Fatalf("generateFernetKey: %v", err)
			}
			out[name] = []byte(k)
		}
		return out
	}

	tests := []struct {
		name      string
		keys      func(t *testing.T) map[string][]byte
		wantErrIs error
		wantSub   string
	}{
		{name: "accepts_staged_and_primary", keys: func(t *testing.T) map[string][]byte { return genKeys(t, "0", "1") }},
		{name: "accepts_maximum", keys: func(t *testing.T) map[string][]byte { return genKeys(t, "0", "1", "2") }},
		{name: "accepts_gap", keys: func(t *testing.T) map[string][]byte { return genKeys(t, "0", "7") }},
		{
			name:      "rejects_nil_map",
			keys:      func(*testing.T) map[string][]byte { return nil },
			wantErrIs: ErrKeyCountOutOfRange,
			wantSub:   "key count out of range: got 0, want [2, 3]",
		},
		{
			name:      "rejects_empty_map",
			keys:      func(*testing.T) map[string][]byte { return map[string][]byte{} },
			wantErrIs: ErrKeyCountOutOfRange,
			wantSub:   "got 0, want [2, 3]",
		},
		{
			name:      "rejects_one_key",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, "0") },
			wantErrIs: ErrKeyCountOutOfRange,
			wantSub:   "got 1, want [2, 3]",
		},
		{
			name:      "rejects_max_plus_one",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, "0", "1", "2", "3") },
			wantErrIs: ErrKeyCountOutOfRange,
			wantSub:   "got 4, want [2, 3]",
		},
		{
			name:      "rejects_letter_name",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, "0", "a") },
			wantErrIs: ErrInvalidKeyName,
			wantSub:   `key "a"`,
		},
		{
			name:      "rejects_leading_zero",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, "0", "01") },
			wantErrIs: ErrInvalidKeyName,
			wantSub:   `key "01"`,
		},
		{
			name:      "rejects_missing_staged_key",
			keys:      func(t *testing.T) map[string][]byte { return genKeys(t, "1", "2") },
			wantErrIs: ErrStagedKeyMissing,
			wantSub:   `key "0" is absent`,
		},
		{
			name: "rejects_trailing_newline",
			keys: func(t *testing.T) map[string][]byte {
				k := genKeys(t, "0", "1")
				k["1"] = append(k["1"], '\n')
				return k
			},
			wantErrIs: ErrInvalidKeyFormat,
			wantSub:   `key "1" length=45`,
		},
		{
			name: "rejects_duplicate",
			keys: func(t *testing.T) map[string][]byte {
				k := genKeys(t, "0", "1")
				k["1"] = k["0"]
				return k
			},
			wantErrIs: ErrDuplicateKeys,
			wantSub:   `keys "0" and "1"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			keys := tc.keys(t)
			err := validateImportedKeys(keys, 2, 3)
			if tc.wantErrIs == nil {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(errors.Is(err, tc.wantErrIs)).To(BeTrue(), "got %v, want errors.Is %v", err, tc.wantErrIs)
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
			for _, v := range keys {
				g.Expect(err.Error()).NotTo(ContainSubstring(strings.TrimSpace(string(v))),
					"an error must name keys, never a key value")
			}
		})
	}
}
