// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
)

func TestManagerConfig_validate_nilScheme(t *testing.T) {
	cfg := ManagerConfig{
		Scheme:           nil,
		LeaderElectionID: "test.c5c3.io",
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected error for nil Scheme, got nil")
	}
	if err.Error() != "bootstrap: Scheme must not be nil" {
		t.Fatalf("unexpected error message: %s", err.Error())
	}
}

func TestManagerConfig_validate_emptyLeaderElectionID(t *testing.T) {
	cfg := ManagerConfig{
		Scheme:           runtime.NewScheme(),
		LeaderElectionID: "",
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected error for empty LeaderElectionID, got nil")
	}
	if err.Error() != "bootstrap: LeaderElectionID must not be empty" {
		t.Fatalf("unexpected error message: %s", err.Error())
	}
}

func TestManagerConfig_validate_valid(t *testing.T) {
	cfg := ManagerConfig{
		Scheme:           runtime.NewScheme(),
		LeaderElectionID: "test.c5c3.io",
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("expected no error for valid config, got: %v", err)
	}
}

func TestManagerConfig_validate_validWithSetupFunc(t *testing.T) {
	cfg := ManagerConfig{
		Scheme:           runtime.NewScheme(),
		LeaderElectionID: "test.c5c3.io",
		SetupFunc: func(_ mcmanager.Manager, _ SetupOptions) error {
			return nil
		},
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("expected no error for valid config with SetupFunc, got: %v", err)
	}
}

// TestManagerConfig_validate_validWithNamespace verifies that a ManagerConfig
// with a Namespace field set passes validation, allowing callers to opt into
// namespace scoping programmatically.
func TestManagerConfig_validate_validWithNamespace(t *testing.T) {
	cfg := ManagerConfig{
		Scheme:           runtime.NewScheme(),
		LeaderElectionID: "test.c5c3.io",
		Namespace:        "tenant-a",
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("expected no error for valid config with Namespace, got: %v", err)
	}
}

// TestParseRunOptions_defaults verifies the flag defaults when no args are
// supplied, including that namespace defaults to ManagerConfig.Namespace.
func TestParseRunOptions_defaults(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io", Namespace: "tenant-a"}

	opts, err := parseRunOptions(cfg, nil)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if opts.metricsAddr != ":8080" {
		t.Fatalf("metricsAddr = %q, want :8080", opts.metricsAddr)
	}
	if opts.metricsCertDir != "" || opts.metricsAcceptClearText {
		t.Fatalf("metricsCertDir, metricsAcceptClearText = %q, %t, want the metrics over HTTP",
			opts.metricsCertDir, opts.metricsAcceptClearText)
	}
	if opts.probeAddr != ":8081" {
		t.Fatalf("probeAddr = %q, want :8081", opts.probeAddr)
	}
	if !opts.enableWebhooks {
		t.Fatal("enableWebhooks = false, want true (default)")
	}
	if !opts.enableControllers {
		t.Fatal("enableControllers = false, want true (default)")
	}
	if opts.enableLeaderElection {
		t.Fatal("enableLeaderElection = true, want false (default)")
	}
	if opts.syncPeriod != 10*time.Minute {
		t.Fatalf("syncPeriod = %v, want 10m", opts.syncPeriod)
	}
	if opts.namespace != "tenant-a" {
		t.Fatalf("namespace = %q, want tenant-a (from cfg)", opts.namespace)
	}
	if opts.clustersNamespace != "c5c3-clusters" {
		t.Fatalf("clustersNamespace = %q, want c5c3-clusters (default)", opts.clustersNamespace)
	}
	// The flag defaults to the shared default of 2.
	if opts.maxConcurrentReconciles != DefaultMaxConcurrentReconciles {
		t.Fatalf("maxConcurrentReconciles = %d, want %d (shared default)",
			opts.maxConcurrentReconciles, DefaultMaxConcurrentReconciles)
	}
	// Without the flag the operator default stays unset, so the rule applies.
	if opts.defaultImagePullPolicy != "" {
		t.Fatalf("defaultImagePullPolicy = %q, want the empty string", opts.defaultImagePullPolicy)
	}
	if opts.errorTrackingReportAfter != 5*time.Minute {
		t.Fatalf("errorTrackingReportAfter = %v, want 5m", opts.errorTrackingReportAfter)
	}
}

// TestParseRunOptions_defaultImagePullPolicy pins the values the
// --default-image-pull-policy flag accepts and the error any other value
// returns before a manager exists.
func TestParseRunOptions_defaultImagePullPolicy(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	for _, v := range []string{"Always", "IfNotPresent", "Never", ""} {
		t.Run("accepts "+v, func(t *testing.T) {
			opts, err := parseRunOptions(cfg, []string{"--default-image-pull-policy=" + v})
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if opts.defaultImagePullPolicy != v {
				t.Fatalf("defaultImagePullPolicy = %q, want %q", opts.defaultImagePullPolicy, v)
			}
		})
	}

	for _, v := range []string{"Sometimes", "always", " Always"} {
		t.Run("rejects "+v, func(t *testing.T) {
			_, err := parseRunOptions(cfg, []string{"--default-image-pull-policy=" + v})
			if err == nil {
				t.Fatalf("expected an error for %q, got nil", v)
			}
			want := `invalid --default-image-pull-policy "` + v + `": must be one of Always, IfNotPresent, Never`
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want it to contain %q", err, want)
			}
		})
	}
}

// TestParseRunOptions_errorTrackingReportAfter pins the durations the
// --error-tracking-report-after flag accepts and that the error for any other
// value names the flag.
func TestParseRunOptions_errorTrackingReportAfter(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	for v, want := range map[string]time.Duration{"90s": 90 * time.Second, "0": 0} {
		t.Run("accepts "+v, func(t *testing.T) {
			opts, err := parseRunOptions(cfg, []string{"--error-tracking-report-after=" + v})
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
			if opts.errorTrackingReportAfter != want {
				t.Fatalf("errorTrackingReportAfter = %v, want %v", opts.errorTrackingReportAfter, want)
			}
		})
	}

	for _, v := range []string{"-1s", "soon"} {
		t.Run("rejects "+v, func(t *testing.T) {
			_, err := parseRunOptions(cfg, []string{"--error-tracking-report-after=" + v})
			if err == nil {
				t.Fatalf("expected an error for %q, got nil", v)
			}
			if !strings.Contains(err.Error(), "-error-tracking-report-after") {
				t.Fatalf("error = %q, want it to name the flag", err)
			}
		})
	}
}

// TestRun_reportsTheErrorThatEndsIt verifies that run hands the error it returns
// to the error tracking backend. run installs the signal handler, which works
// once per process, so it runs in a second process of this test binary.
func TestRun_reportsTheErrorThatEndsIt(t *testing.T) {
	const child = "BOOTSTRAP_RUN_CHILD"
	if os.Getenv(child) != "" {
		cfg := ManagerConfig{
			Scheme:           runtime.NewScheme(),
			LeaderElectionID: "test.c5c3.io",
			SetupFunc:        func(mcmanager.Manager, SetupOptions) error { return errors.New("no such kind") },
		}
		opts, err := parseRunOptions(cfg, []string{"--metrics-bind-address=0", "--health-probe-bind-address=0"})
		if err != nil {
			t.Fatalf("parsing the flags: %v", err)
		}
		if err := run(cfg, opts); err == nil {
			t.Fatal("expected run to return an error, got nil")
		}
		return
	}

	bodies := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the event: %v", err)
		}
		bodies <- string(body)
	}))
	defer backend.Close()
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`{"apiVersion":"v1","kind":"Config","current-context":"test",`+
		`"contexts":[{"name":"test","context":{"cluster":"test"}}],`+
		`"clusters":[{"name":"test","cluster":{"server":"http://127.0.0.1:1"}}]}`), 0o600); err != nil {
		t.Fatalf("writing the kubeconfig: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("finding the test binary: %v", err)
	}
	cmd := exec.Cmd{
		Path: self,
		Args: []string{self, "-test.run=^" + t.Name() + "$"},
		Env: append(os.Environ(), child+"=1", "KUBECONFIG="+kubeconfig,
			"SENTRY_DSN="+strings.Replace(backend.URL, "http://", "http://key@", 1)+"/1"),
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the second process failed: %v\n%s", err, out)
	}

	select {
	case body := <-bodies:
		if want := `"type":"Manager","value":"unable to set up controllers: no such kind"`; !strings.Contains(body, want) {
			t.Fatalf("event = %s, want it to contain %s", body, want)
		}
	default:
		t.Fatal("the process ended without an event")
	}
}

// TestParseRunOptions_standaloneWebhook pins the arguments the chart renders
// under webhook.standalone: the controllers are off and the webhooks stay on.
func TestParseRunOptions_standaloneWebhook(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	opts, err := parseRunOptions(cfg, []string{"--enable-controllers=false"})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if opts.enableControllers {
		t.Fatal("enableControllers = true, want false")
	}
	if !opts.enableWebhooks {
		t.Fatal("enableWebhooks = false, want true (default)")
	}
}

// TestParseRunOptions_noControllersNoWebhooks verifies that a manager with
// neither controllers nor webhooks is refused before it exists, with an error
// that names the flag to set.
func TestParseRunOptions_noControllersNoWebhooks(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	_, err := parseRunOptions(cfg, []string{"--enable-controllers=false", "--enable-webhooks=false"})
	if err == nil {
		t.Fatal("expected an error with controllers and webhooks both off, got nil")
	}
	want := "--enable-controllers=false requires --enable-webhooks=true: " +
		"a manager with neither controllers nor webhooks has nothing to run"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

// TestParseRunOptions_metricsClearTextWithoutCertDir verifies that the clear-text
// flag alone is refused: the endpoint would serve HTTP only, where the flag
// promises HTTPS beside it. The error is printed, because the caller has no
// logger yet.
func TestParseRunOptions_metricsClearTextWithoutCertDir(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}
	const want = "--metrics-accept-clear-text requires --metrics-cert-dir"

	output, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatalf("creating the output file: %v", err)
	}
	stderr := os.Stderr
	os.Stderr = output
	_, parseErr := parseRunOptions(cfg, []string{"--metrics-accept-clear-text", "--metrics-cert-dir="})
	os.Stderr = stderr
	if err := output.Close(); err != nil {
		t.Fatalf("closing the output file: %v", err)
	}

	if parseErr == nil || parseErr.Error() != want {
		t.Fatalf("error = %v, want %q", parseErr, want)
	}
	printed, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatalf("reading the output: %v", err)
	}
	if string(printed) != want+"\n" {
		t.Fatalf("printed = %q, want the error", printed)
	}
}

// TestParseRunOptions_injectedArgs verifies that flag values are read from the
// supplied args, and that --namespace overrides ManagerConfig.Namespace.
func TestParseRunOptions_injectedArgs(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io", Namespace: "tenant-a"}

	args := []string{
		"--metrics-bind-address=:9090",
		"--metrics-cert-dir=/certs",
		"--metrics-accept-clear-text",
		"--health-probe-bind-address=:9091",
		"--leader-elect=true",
		"--enable-webhooks=false",
		"--sync-period=5m",
		"--namespace=tenant-b",
		"--clusters-namespace=foo",
		"--max-concurrent-reconciles=8",
	}
	opts, err := parseRunOptions(cfg, args)
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if opts.metricsAddr != ":9090" || opts.probeAddr != ":9091" {
		t.Fatalf("addresses = %q/%q, want :9090/:9091", opts.metricsAddr, opts.probeAddr)
	}
	if opts.metricsCertDir != "/certs" || !opts.metricsAcceptClearText {
		t.Fatalf("metricsCertDir, metricsAcceptClearText = %q, %t, want /certs, true",
			opts.metricsCertDir, opts.metricsAcceptClearText)
	}
	// An explicit --max-concurrent-reconciles wins over the cfg default.
	if opts.maxConcurrentReconciles != 8 {
		t.Fatalf("maxConcurrentReconciles = %d, want 8 (CLI)", opts.maxConcurrentReconciles)
	}
	if !opts.enableLeaderElection {
		t.Fatal("enableLeaderElection = false, want true")
	}
	if opts.enableWebhooks {
		t.Fatal("enableWebhooks = true, want false")
	}
	if opts.syncPeriod != 5*time.Minute {
		t.Fatalf("syncPeriod = %v, want 5m", opts.syncPeriod)
	}
	if opts.namespace != "tenant-b" {
		t.Fatalf("namespace = %q, want tenant-b (CLI override)", opts.namespace)
	}
	if opts.clustersNamespace != "foo" {
		t.Fatalf("clustersNamespace = %q, want foo (CLI override)", opts.clustersNamespace)
	}
}

// TestParseRunOptions_emptyClustersNamespace pins the form the namespace-scoped
// chart renders: `--clusters-namespace=` has to parse to the empty string, the
// value that switches target clusters off.
func TestParseRunOptions_emptyClustersNamespace(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	opts, err := parseRunOptions(cfg, []string{"--clusters-namespace="})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if opts.clustersNamespace != "" {
		t.Fatalf("clustersNamespace = %q, want the empty string", opts.clustersNamespace)
	}
}

// TestParseRunOptions_reentrant proves the parser is callable more than once
// with different args, without the flag-redefinition panic that the previous
// flag.CommandLine + flag.Parse implementation would raise on a second call.
func TestParseRunOptions_reentrant(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	first, err := parseRunOptions(cfg, []string{"--metrics-bind-address=:1111"})
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	second, err := parseRunOptions(cfg, []string{"--metrics-bind-address=:2222"})
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if first.metricsAddr != ":1111" {
		t.Fatalf("first.metricsAddr = %q, want :1111", first.metricsAddr)
	}
	if second.metricsAddr != ":2222" {
		t.Fatalf("second.metricsAddr = %q, want :2222", second.metricsAddr)
	}
}

// TestParseRunOptions_invalidArgReturnsError verifies that an unknown flag is
// reported as an error rather than exiting the process (ContinueOnError),
// keeping the parser testable.
func TestParseRunOptions_invalidArgReturnsError(t *testing.T) {
	cfg := ManagerConfig{Scheme: runtime.NewScheme(), LeaderElectionID: "test.c5c3.io"}

	if _, err := parseRunOptions(cfg, []string{"--no-such-flag"}); err == nil {
		t.Fatal("expected an error for an unknown flag, got nil")
	}
}

// TestParseRunOptions_registerFlags verifies that a RegisterFlags hook can
// register an operator-specific flag on the shared flag set and that an
// injected custom arg is parsed into the bound variable, while the shared
// flag defaults (metricsAddr) remain intact.
func TestParseRunOptions_registerFlags(t *testing.T) {
	var custom string
	cfg := ManagerConfig{
		Scheme:           runtime.NewScheme(),
		LeaderElectionID: "test.c5c3.io",
		RegisterFlags: func(fs *flag.FlagSet) {
			fs.StringVar(&custom, "custom", "", "An operator-specific flag.")
		},
	}

	opts, err := parseRunOptions(cfg, []string{"--custom=x"})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if custom != "x" {
		t.Fatalf("custom = %q, want x (from RegisterFlags hook)", custom)
	}
	if opts.metricsAddr != ":8080" {
		t.Fatalf("metricsAddr = %q, want :8080 (shared default)", opts.metricsAddr)
	}
}

// applyClusterOptions applies the options for the given scheme to a fresh
// cluster.Options and returns the result.
func applyClusterOptions(scheme *runtime.Scheme, into cluster.Options) cluster.Options {
	for _, opt := range clusterOptions(scheme, 10*time.Minute, nil) {
		opt(&into)
	}
	return into
}

// TestClusterOptions_appliesTheOperatorScheme verifies that a target cluster
// the kubeconfig provider engages is built with the operator's own scheme.
// Leaving it unset would hand the cluster the client-go global scheme, which
// knows no CRD kind, and every child write of a CRD-backed kind would fail on
// the target cluster.
func TestClusterOptions_appliesTheOperatorScheme(t *testing.T) {
	s := runtime.NewScheme()

	applied := applyClusterOptions(s, cluster.Options{})
	if applied.Scheme != s {
		t.Fatalf("cluster Scheme = %v, want the operator scheme", applied.Scheme)
	}
}

// TestClusterOptions_overridesAPresetScheme covers the case where the options
// are applied on top of a cluster.Options that already carries a scheme: the
// operator's scheme has to win, otherwise a caller-side default would decide
// which kinds the target cluster can decode.
func TestClusterOptions_overridesAPresetScheme(t *testing.T) {
	s := runtime.NewScheme()
	preset := runtime.NewScheme()

	applied := applyClusterOptions(s, cluster.Options{Scheme: preset})
	if applied.Scheme != s {
		t.Fatal("expected the operator scheme to replace the preset one")
	}
}

// TestClusterOptions_clusterWideOperatorKeepsAnUnrestrictedTargetCache pins the
// default these options hand every engaged cluster: no namespace restriction,
// and the operator's sync period. Whether a given target cluster is cached
// cluster-wide or per namespace is decided by the namespaces key of its
// registration Secret, which the provider reads and this function knows nothing
// about, so what is left here is the unrestricted default it starts from.
func TestClusterOptions_clusterWideOperatorKeepsAnUnrestrictedTargetCache(t *testing.T) {
	applied := applyClusterOptions(runtime.NewScheme(), cluster.Options{})

	if applied.Cache.DefaultNamespaces != nil {
		t.Fatalf("expected an unrestricted target cache, got: %v", applied.Cache.DefaultNamespaces)
	}
	// The registration Secrets are read on the management cluster, so no
	// per-object widening travels to the target: it would pull a second
	// namespace of Secrets out of every engaged cluster.
	if applied.Cache.ByObject != nil {
		t.Fatalf("expected no per-object cache scoping on the target cluster, got: %v", applied.Cache.ByObject)
	}
	if applied.Cache.SyncPeriod == nil || *applied.Cache.SyncPeriod != 10*time.Minute {
		t.Fatalf("expected the operator's sync period on the target cache, got: %v", applied.Cache.SyncPeriod)
	}
}

// TestProviderOptions_narrowsTheTargetCacheByObject verifies that an operator's
// CacheByObject entries reach the cache of a target cluster, so a watch leg on
// the kind there caches no more than the one at home, and that two clusters do
// not share the map. An operator without entries keeps an unrestricted cache.
func TestProviderOptions_narrowsTheTargetCacheByObject(t *testing.T) {
	selector := labels.SelectorFromSet(labels.Set{"example.com/check": "true"})
	jobs := &batchv1.Job{}
	engage := func(cfg ManagerConfig) cache.Options {
		cfg.Scheme = runtime.NewScheme()
		var o cluster.Options
		for _, opt := range providerOptions(cfg, "c5c3-clusters", 10*time.Minute).ClusterOptions {
			opt(&o)
		}
		return o.Cache
	}

	cfg := ManagerConfig{CacheByObject: map[client.Object]cache.ByObject{jobs: {Label: selector}}}
	first, second := engage(cfg), engage(cfg)
	if got := first.ByObject[jobs].Label; got == nil || got.String() != selector.String() {
		t.Fatalf("Job selector on the target cluster = %v, want %s", got, selector)
	}
	delete(first.ByObject, jobs)
	if len(second.ByObject) != 1 || len(cfg.CacheByObject) != 1 {
		t.Fatal("expected every target cluster to get its own copy of the entries")
	}

	if got := engage(ManagerConfig{}).ByObject; got != nil {
		t.Fatalf("expected no per-object cache scoping without entries, got: %v", got)
	}
}

// TestProviderOptions_carriesTheAssignedNamespaceKinds verifies that the kinds
// an operator names reach the kubeconfig provider unchanged, and that an
// operator naming none hands it none: that empty list is what keeps every
// service operator's cache off an owner's namespace on a target.
func TestProviderOptions_carriesTheAssignedNamespaceKinds(t *testing.T) {
	kinds := []client.Object{&corev1.Secret{}, &corev1.ConfigMap{}}

	opts := providerOptions(ManagerConfig{Scheme: runtime.NewScheme(), AssignedNamespaceKinds: kinds},
		"c5c3-clusters", 10*time.Minute)
	if !reflect.DeepEqual(opts.AssignedNamespaceKinds, kinds) {
		t.Fatalf("AssignedNamespaceKinds = %v, want %v", opts.AssignedNamespaceKinds, kinds)
	}
	if opts.Namespace != "c5c3-clusters" {
		t.Fatalf("Namespace = %q, want c5c3-clusters", opts.Namespace)
	}
	if len(opts.ClusterOptions) == 0 {
		t.Fatal("expected the cluster options every target cluster is built with")
	}

	opts = providerOptions(ManagerConfig{Scheme: runtime.NewScheme()}, "c5c3-clusters", 10*time.Minute)
	if opts.AssignedNamespaceKinds != nil {
		t.Fatalf("expected no assigned-namespace kinds without the field, got: %v", opts.AssignedNamespaceKinds)
	}
}

// TestTargetClustersNamespace verifies the single gate that decides whether an
// operator pays for target clusters at all. An operator that never resolves
// spec.targetClusterRef must not engage clusters or widen its Secret informer,
// and an install that clears --clusters-namespace must be able to switch the
// whole feature off — a namespace-scoped deployment relies on it, because its
// Role covers its own namespace only and a widened informer would never sync.
//
// A standalone webhook (--enable-controllers=false) engages nothing either: no
// reconciler resolves a target cluster, and its ClusterRole grants no Secret
// read for the registration-Secret watch.
func TestTargetClustersNamespace(t *testing.T) {
	tests := []struct {
		name              string
		targetClusters    bool
		enableControllers bool
		clustersNamespace string
		want              string
	}{
		{"enabled", true, true, "c5c3-clusters", "c5c3-clusters"},
		{"operator opts out", false, true, "c5c3-clusters", ""},
		{"install opts out", true, true, "", ""},
		{"both off", false, true, "", ""},
		{"standalone webhook", true, false, "c5c3-clusters", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ManagerConfig{TargetClusters: tc.targetClusters}
			opts := runOptions{clustersNamespace: tc.clustersNamespace, enableControllers: tc.enableControllers}
			if got := targetClustersNamespace(cfg, opts); got != tc.want {
				t.Fatalf("targetClustersNamespace() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLeaderElectionEnabled verifies that only a manager with controllers
// competes for the leader lease: --leader-elect on a standalone webhook is
// ignored, because every replica serves the webhooks and its ClusterRole
// carries no leases grant.
func TestLeaderElectionEnabled(t *testing.T) {
	tests := []struct {
		name                 string
		enableLeaderElection bool
		enableControllers    bool
		want                 bool
	}{
		{"controllers with leader election", true, true, true},
		{"controllers without leader election", false, true, false},
		{"standalone webhook with leader election", true, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := runOptions{enableLeaderElection: tc.enableLeaderElection, enableControllers: tc.enableControllers}
			if got := leaderElectionEnabled(opts); got != tc.want {
				t.Fatalf("leaderElectionEnabled() = %t, want %t", got, tc.want)
			}
		})
	}
}

// secretNamespaces returns the namespaces the options scope the Secret
// informer to. ByObject is keyed by a client.Object pointer, so a lookup with a
// fresh &corev1.Secret{} never matches the stored key and the entry has to be
// found by type.
func secretNamespaces(t *testing.T, opts cache.Options) map[string]cache.Config {
	t.Helper()
	for obj, byObject := range opts.ByObject {
		if _, ok := obj.(*corev1.Secret); ok {
			return byObject.Namespaces
		}
	}
	t.Fatal("expected a ByObject entry for *corev1.Secret")
	return nil
}

// TestCacheOptions_withNamespace verifies that cacheOptions with a non-empty
// namespace returns cache.Options with DefaultNamespaces containing that
// namespace key.
func TestCacheOptions_withNamespace(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "tenant-a", "c5c3-clusters")

	if opts.DefaultNamespaces == nil {
		t.Fatal("expected DefaultNamespaces to be non-nil when namespace is set")
	}
	if _, ok := opts.DefaultNamespaces["tenant-a"]; !ok {
		t.Fatal("expected DefaultNamespaces to contain 'tenant-a'")
	}
}

// TestCacheOptions_withoutNamespace verifies that cacheOptions with an empty
// namespace returns cache.Options with nil DefaultNamespaces, allowing
// cluster-wide watches. A cluster-wide cache already reaches the clusters
// namespace, so Secrets need no per-object scope either.
func TestCacheOptions_withoutNamespace(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "", "c5c3-clusters")

	if opts.DefaultNamespaces != nil {
		t.Fatalf("expected DefaultNamespaces to be nil when namespace is empty, got: %v", opts.DefaultNamespaces)
	}
	if opts.ByObject != nil {
		t.Fatalf("expected ByObject to be nil when namespace is empty, got: %v", opts.ByObject)
	}
}

// TestCacheOptions_syncPeriodPreserved verifies that SyncPeriod is always
// configured regardless of the namespace value.
func TestCacheOptions_syncPeriodPreserved(t *testing.T) {
	syncPeriod := 10 * time.Minute

	opts := cacheOptions(syncPeriod, "tenant-a", "c5c3-clusters")
	if opts.SyncPeriod == nil || *opts.SyncPeriod != syncPeriod {
		t.Fatalf("expected SyncPeriod %v with namespace set, got: %v", syncPeriod, opts.SyncPeriod)
	}

	opts = cacheOptions(syncPeriod, "", "c5c3-clusters")
	if opts.SyncPeriod == nil || *opts.SyncPeriod != syncPeriod {
		t.Fatalf("expected SyncPeriod %v without namespace, got: %v", syncPeriod, opts.SyncPeriod)
	}
}

// TestCacheOptions_singleNamespaceEntry verifies that DefaultNamespaces has
// exactly one entry with an empty cache.Config value when namespace is set
func TestCacheOptions_singleNamespaceEntry(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "tenant-a", "c5c3-clusters")

	if len(opts.DefaultNamespaces) != 1 {
		t.Fatalf("expected exactly 1 entry in DefaultNamespaces, got: %d", len(opts.DefaultNamespaces))
	}
	cfg := opts.DefaultNamespaces["tenant-a"]
	if !reflect.DeepEqual(cfg, cache.Config{}) {
		t.Fatalf("expected empty cache.Config value, got: %+v", cfg)
	}
}

// TestCacheOptions_scopedSecretsSpanTheClustersNamespace verifies that under
// namespace scoping the Secret informer covers the clusters namespace as well.
// Without it the kubeconfig provider would never observe a registration Secret,
// and no target cluster would ever be engaged.
func TestCacheOptions_scopedSecretsSpanTheClustersNamespace(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "tenant-a", "c5c3-clusters")

	nss := secretNamespaces(t, opts)
	if len(nss) != 2 {
		t.Fatalf("expected the Secret informer to span 2 namespaces, got %d: %v", len(nss), nss)
	}
	for _, ns := range []string{"tenant-a", "c5c3-clusters"} {
		if _, ok := nss[ns]; !ok {
			t.Fatalf("expected the Secret informer to cover %q, got: %v", ns, nss)
		}
	}
}

// TestCacheOptions_scopedSecretsCollapseEqualNamespaces verifies that an
// operator watching the clusters namespace itself ends up with a single Secret
// informer entry rather than a duplicated one.
func TestCacheOptions_scopedSecretsCollapseEqualNamespaces(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "c5c3-clusters", "c5c3-clusters")

	nss := secretNamespaces(t, opts)
	if len(nss) != 1 {
		t.Fatalf("expected exactly 1 Secret namespace when both are equal, got %d: %v", len(nss), nss)
	}
	if _, ok := nss["c5c3-clusters"]; !ok {
		t.Fatalf("expected the Secret informer to cover 'c5c3-clusters', got: %v", nss)
	}
}

// TestCacheOptions_scopedSecretsDropEmptyClustersNamespace verifies that an
// empty clusters namespace is left out of the map. The empty string is the
// cache's all-namespaces key, so writing it would widen the Secret informer
// cluster-wide and break the namespace scoping the operator was started with.
func TestCacheOptions_scopedSecretsDropEmptyClustersNamespace(t *testing.T) {
	syncPeriod := 10 * time.Minute
	opts := cacheOptions(syncPeriod, "tenant-a", "")

	nss := secretNamespaces(t, opts)
	if len(nss) != 1 {
		t.Fatalf("expected exactly 1 Secret namespace, got %d: %v", len(nss), nss)
	}
	if _, ok := nss[cache.AllNamespaces]; ok {
		t.Fatalf("expected no all-namespaces key in the Secret informer, got: %v", nss)
	}
}

// TestLocalCacheOptions_addsTheOperatorsByObject verifies that the local
// manager's cache carries the operator's CacheByObject entries beside the
// Secret scope cacheOptions sets, in a namespaced and in a cluster-wide
// operator, and that an operator without entries keeps cacheOptions as is.
func TestLocalCacheOptions_addsTheOperatorsByObject(t *testing.T) {
	selector := labels.SelectorFromSet(labels.Set{"example.com/check": "true"})
	withJobs := ManagerConfig{CacheByObject: map[client.Object]cache.ByObject{&batchv1.Job{}: {Label: selector}}}
	for _, tt := range []struct {
		name            string
		cfg             ManagerConfig
		namespace       string
		wantJobSelector string
		wantSecretScope bool
	}{
		{name: "namespaced", cfg: withJobs, namespace: "tenant-a", wantJobSelector: selector.String(), wantSecretScope: true},
		{name: "cluster-wide", cfg: withJobs, wantJobSelector: selector.String()},
		{name: "without entries", namespace: "tenant-a", wantSecretScope: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := localCacheOptions(tt.cfg, 10*time.Minute, tt.namespace, "c5c3-clusters")
			jobSelector, secretScope := "", false
			for obj, byObject := range opts.ByObject {
				switch obj.(type) {
				case *batchv1.Job:
					jobSelector = byObject.Label.String()
				case *corev1.Secret:
					secretScope = true
				}
			}
			if jobSelector != tt.wantJobSelector {
				t.Fatalf("Job selector %q, want %q", jobSelector, tt.wantJobSelector)
			}
			if secretScope != tt.wantSecretScope {
				t.Fatalf("Secret scope %t, want %t", secretScope, tt.wantSecretScope)
			}
		})
	}
}
