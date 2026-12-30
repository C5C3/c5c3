// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// TestCacheTLS runs the contract of the cache block that every service shares.
func TestCacheTLS(t *testing.T) {
	r := &HorizonReconciler{}
	for name, backend := range map[string]string{
		"default backend": horizonv1alpha1.DefaultCacheBackend,
		// A stored CR may have none.
		"empty backend": "",
	} {
		t.Run(name, func(t *testing.T) {
			testutil.CacheTLSContract[*horizonv1alpha1.Horizon]{
				Scheme: testScheme,
				New: func() *horizonv1alpha1.Horizon {
					horizon := testHorizon()
					horizon.Spec.Cache.Backend = backend
					return horizon
				},
				Cache:      func(horizon *horizonv1alpha1.Horizon) *commonv1.CacheSpec { return &horizon.Spec.Cache },
				Status:     func(horizon *horizonv1alpha1.Horizon) *commonv1.CacheTLSStatus { return horizon.Status.CacheTLS },
				Conditions: func(horizon *horizonv1alpha1.Horizon) []metav1.Condition { return horizon.Status.Conditions },
				Step: func(ctx context.Context, c client.Client, horizon *horizonv1alpha1.Horizon) (ctrl.Result, error) {
					return r.reconcileCacheTLS(ctx, c, horizon)
				},
				IndexedSecrets: horizonSecretNameExtractor,
				PlainBackend:   "django.core.cache.backends.memcached.PyLibMCCache",
				// Django keeps this one in the process.
				ConnectionlessBackend: "django.core.cache.backends.locmem.LocMemCache",
			}.Run(t)
		})
	}
}

func TestEveryPodWithTheConfigCarriesTheCacheCA(t *testing.T) {
	testutil.CacheTLSMountGuard(t, "config", func(tls *commonv1.CacheTLSStatus) map[string]testutil.PodTemplate {
		horizon := testHorizon()
		horizon.Status.CacheTLS = tls
		return horizonPodTemplates(horizon, nil)
	},
		"dashboard")
}

// encryptedHorizon is testHorizon with sessions in the cache, on a Memcached with
// TLS the CacheTLS step has resolved.
func encryptedHorizon() *horizonv1alpha1.Horizon {
	horizon := testHorizon()
	horizon.Spec.Cache.TLS = nil
	horizon.Spec.Session = &horizonv1alpha1.SessionSpec{Backend: horizonv1alpha1.SessionBackendCache}
	horizon.Status.CacheTLS = &commonv1.CacheTLSStatus{
		Enabled: true, CABundleSecretName: "memcached-ca", CABundleSecretKey: "ca.crt",
	}
	return horizon
}

// wantCacheTLSLines are the last lines of local_settings.py while TLS is on. The
// names, the path and the backend are spelled out, because verify_horizon.sh runs
// a copy of them in the image.
const wantCacheTLSLines = `
import ssl

_cache_tls_context = ssl.create_default_context(cafile="/etc/c5c3/cache-ca/ca.crt")
for _cache in CACHES.values():
    if _cache["BACKEND"] == "django.core.cache.backends.memcached.PyMemcacheCache":
        _cache["OPTIONS"]["tls_context"] = _cache_tls_context
`

func TestRenderLocalSettings_EndsWithTheCacheTLSLines(t *testing.T) {
	g := NewGomegaWithT(t)
	clearText := encryptedHorizon()
	clearText.Status.CacheTLS = &commonv1.CacheTLSStatus{}
	want, err := renderLocalSettings(clearText, "memcached:11211")
	g.Expect(err).NotTo(HaveOccurred())

	got, err := renderLocalSettings(encryptedHorizon(), "memcached:11211")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(want + wantCacheTLSLines))
}

// TestRenderLocalSettings_DropsCachesWhileTheCacheServesTLS covers an extraConfig
// CACHES that a stored CR carries. It would replace the caches with their TLS.
func TestRenderLocalSettings_DropsCachesWhileTheCacheServesTLS(t *testing.T) {
	g := NewGomegaWithT(t)
	const override = `{"default": {"BACKEND": "django.core.cache.backends.memcached.PyMemcacheCache", "LOCATION": "stored:11211"}}`
	horizon := encryptedHorizon()
	horizon.Spec.Session = nil
	want, err := renderLocalSettings(horizon, "memcached:11211")
	g.Expect(err).NotTo(HaveOccurred())

	horizon.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{horizonv1alpha1.SettingCaches: {Raw: []byte(override)}}
	g.Expect(renderLocalSettings(horizon, "memcached:11211")).To(Equal(want))

	horizon.Status.CacheTLS = &commonv1.CacheTLSStatus{}
	g.Expect(renderLocalSettings(horizon, "memcached:11211")).To(ContainSubstring("stored:11211"),
		"a cache in clear text keeps the override")
}

// TestLocalSettings_PythonBuildsTheCacheTLSContext runs the rendered module. The CA
// path does not exist here, so the test points the module at a bundle of its own.
func TestLocalSettings_PythonBuildsTheCacheTLSContext(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	g := NewGomegaWithT(t)
	rendered, err := renderLocalSettings(encryptedHorizon(), "memcached:11211")
	g.Expect(err).NotTo(HaveOccurred())
	_, bundle := testutil.TLSServer(t)
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	g.Expect(os.WriteFile(ca, bundle, 0o600)).To(Succeed())
	settings := filepath.Join(dir, "local_settings.py")
	g.Expect(os.WriteFile(settings, []byte(strings.ReplaceAll(rendered, "/etc/c5c3/cache-ca/ca.crt", ca)), 0o600)).To(Succeed())

	//nolint:gosec // G204: the script is this test's constant and the argument a temp path the test chose.
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-c", `
import json, runpy, ssl, sys
settings = runpy.run_path(sys.argv[1])
report = {}
for alias, cache in settings["CACHES"].items():
    context = cache.get("OPTIONS", {}).get("tls_context")
    report[alias] = context is not None and {
        "authorities": len(context.get_ca_certs()),
        "check_hostname": context.check_hostname,
        "verified": context.verify_mode == ssl.CERT_REQUIRED,
    }
print(json.dumps(report))
`, settings)
	cmd.Env = append(os.Environ(), "HORIZON_SECRET_KEY=key")
	out, err := cmd.Output()
	g.Expect(err).NotTo(HaveOccurred(), "%s", out)

	var report map[string]any
	g.Expect(json.Unmarshal(out, &report)).To(Succeed())
	verified := map[string]any{"authorities": 1.0, "check_hostname": true, "verified": true}
	g.Expect(report).To(Equal(map[string]any{
		"default": verified, "sessions": verified, "template_fragments": false,
	}))
}
