// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errorreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
)

// processLog receives what Start logs. controller-runtime takes one logger per
// process, so the tests share it. None of the tests that change it, the active
// reporter or the panic handlers runs in parallel.
var processLog logLines

func TestMain(m *testing.M) {
	ctrl.SetLogger(processLog.logger())
	os.Exit(m.Run())
}

// logLines collects log lines.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, prefix+" "+args)
	}, funcr.Options{})
}

// with returns the lines that contain text.
func (l *logLines) with(text string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.lines), func(line string) bool { return !strings.Contains(line, text) })
}

// startWith runs Start with dsn and undoes its effect on the process at the end
// of the test.
func startWith(t *testing.T, dsn string, opts Options) *Reporter {
	t.Helper()
	processLog.mu.Lock()
	processLog.lines = nil
	processLog.mu.Unlock()
	handlers := slices.Clone(utilruntime.PanicHandlers)
	t.Cleanup(func() {
		active = nil
		utilruntime.PanicHandlers = handlers
	})
	t.Setenv("SENTRY_DSN", dsn)
	return Start(opts)
}

// backend is an HTTP server that answers every event with status.
type backend struct {
	*httptest.Server
	mu     sync.Mutex
	events []sentry.Event
}

func newBackend(t *testing.T, status int) *backend {
	t.Helper()
	b := &backend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading an envelope: %v", err)
		}
		// An envelope is a header, then a header and a payload per item.
		lines := strings.Split(strings.TrimSpace(string(body)), "\n")
		if len(lines) != 3 || !strings.Contains(lines[1], `"type":"event"`) {
			t.Errorf("the envelope does not hold one event:\n%s", body)
			return
		}
		var event sentry.Event
		if err := json.Unmarshal([]byte(lines[2]), &event); err != nil {
			t.Errorf("decoding an event: %v", err)
		}
		b.mu.Lock()
		b.events = append(b.events, event)
		b.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(b.Close)
	return b
}

// dsn returns the DSN of the backend with the key secretkey.
func (b *backend) dsn() string {
	return strings.Replace(b.URL, "http://", "http://secretkey@", 1) + "/1"
}

// received returns the events that arrived so far.
func (b *backend) received() []sentry.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.events)
}

// rig is an active reporter with a clock the test sets. Its events stay in
// memory.
type rig struct {
	*Reporter
	transport sentry.MockTransport
	lines     logLines
	clock     time.Time
}

var epoch = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

func newRig(t *testing.T, reportAfter time.Duration) *rig {
	t.Helper()
	f := &rig{clock: epoch}
	r, err := newReporter(Options{ReportAfter: reportAfter, OperatorNamespace: "keystone-system"},
		sentry.ClientOptions{Dsn: "http://key@backend.invalid/1", Transport: &f.transport}, f.lines.logger())
	if err != nil {
		t.Fatalf("creating a reporter: %v", err)
	}
	r.now = func() time.Time { return f.clock }
	f.Reporter = r
	active = r
	t.Cleanup(func() { active = nil })
	return f
}

// values returns the exception values of the events sent so far.
func (f *rig) values() []string {
	var values []string
	for _, event := range f.transport.Events() {
		values = append(values, event.Exception[0].Value)
	}
	return values
}

func request(namespace, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}
}

// returning is a reconciler that returns res and err for every request.
func returning[req comparable](res reconcile.Result, err error) reconcile.TypedReconciler[req] {
	return reconcile.TypedFunc[req](func(context.Context, req) (reconcile.Result, error) { return res, err })
}

// pass runs one pass of the controller for kind that ends with err.
func (f *rig) pass(ctx context.Context, kind string, req reconcile.Request, err error) {
	_, _ = Reconciler(kind, returning[reconcile.Request](reconcile.Result{}, err)).Reconcile(ctx, req)
}

type pointerReconciler struct{}

func (*pointerReconciler) Reconcile(context.Context, reconcile.Request) (reconcile.Result, error) {
	return reconcile.Result{}, nil
}

func TestStart_WithoutDSN(t *testing.T) {
	for name, unset := range map[string]bool{"unset": true, "empty": false} {
		t.Run(name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			t.Setenv("SENTRY_DSN", "")
			if unset {
				g.Expect(os.Unsetenv("SENTRY_DSN")).To(gomega.Succeed())
			}
			handlers := len(utilruntime.PanicHandlers)

			g.Expect(Start(Options{})).To(gomega.BeNil())

			g.Expect(utilruntime.PanicHandlers).To(gomega.HaveLen(handlers))
			rec := &pointerReconciler{}
			g.Expect(Reconciler("Keystone", rec)).To(gomega.BeIdenticalTo(rec))
		})
	}
}

func TestStart_InvalidDSN(t *testing.T) {
	g := gomega.NewWithT(t)
	handlers := len(utilruntime.PanicHandlers)

	g.Expect(startWith(t, "http://secretkey@", Options{})).To(gomega.BeNil())

	g.Expect(utilruntime.PanicHandlers).To(gomega.HaveLen(handlers))
	g.Expect(processLog.with("error tracking is off: SENTRY_DSN is not a valid DSN")).To(gomega.HaveLen(1))
	g.Expect(processLog.with("secretkey")).To(gomega.BeEmpty())
}

func TestStart_ReleaseAndEnvironmentOfAnEvent(t *testing.T) {
	for _, tc := range []struct{ environment, want string }{
		{environment: "staging", want: "staging"},
		{environment: "", want: "production"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			g := gomega.NewWithT(t)
			t.Setenv("SENTRY_RELEASE", "keystone-operator@1.2.3")
			t.Setenv("SENTRY_ENVIRONMENT", tc.environment)
			b := newBackend(t, http.StatusOK)
			r := startWith(t, b.dsn(), Options{ReportAfter: 90 * time.Second})

			r.Close(errors.New("unable to start manager: boom"))

			events := b.received()
			g.Expect(events).To(gomega.HaveLen(1))
			g.Expect(events[0].Release).To(gomega.Equal("keystone-operator@1.2.3"))
			g.Expect(events[0].Environment).To(gomega.Equal(tc.want))
			g.Expect(processLog.with(`"msg"="error tracking enabled" "environment"="` + tc.want +
				`" "release"="keystone-operator@1.2.3" "reportAfter"="1m30s"`)).To(gomega.HaveLen(1))
		})
	}
}

func TestStart_LogsAnEventTheBackendDoesNotTake(t *testing.T) {
	const message = "the error tracking backend did not take an event"
	refusing := newBackend(t, http.StatusOK)
	refusing.Close()

	for _, tc := range []struct {
		name string
		dsn  string
		want string
	}{
		{name: "the backend takes the event", dsn: newBackend(t, http.StatusOK).dsn()},
		{name: "the backend rejects the event", dsn: newBackend(t, http.StatusForbidden).dsn(), want: `"status"=403`},
		{name: "nothing listens", dsn: refusing.dsn(), want: "connect: connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			startWith(t, tc.dsn, Options{}).Close(errors.New("boom"))

			lines := processLog.with(message)
			if tc.want == "" {
				g.Expect(lines).To(gomega.BeEmpty())
			} else {
				g.Expect(lines).To(gomega.HaveExactElements(gomega.And(
					gomega.ContainSubstring(tc.want), gomega.ContainSubstring(`"error"=`))))
			}
			g.Expect(processLog.with("secretkey")).To(gomega.BeEmpty())
		})
	}
}

func TestStart_SendsWhenTheSharedTransportChanges(t *testing.T) {
	g := gomega.NewWithT(t)
	b := newBackend(t, http.StatusOK)
	r := startWith(t, b.dsn(), Options{})
	shared := http.DefaultTransport.(*http.Transport)
	proxy := shared.Proxy
	t.Cleanup(func() { shared.Proxy = proxy })
	shared.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("no proxy for anyone") }

	r.Close(errors.New("boom"))

	g.Expect(b.received()).To(gomega.HaveLen(1))
}

// step is one pass of a request, at a time after the first one.
type step struct {
	at  time.Duration
	res reconcile.Result
	err error
	ctx context.Context
}

func TestReconciler_WhichFailuresBecomeEvents(t *testing.T) {
	const after = 5 * time.Minute
	boom, bang := errors.New("boom"), errors.New("bang")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancel := context.WithDeadline(t.Context(), epoch)
	defer cancel()

	repeated := []step{{err: boom}}
	for i := range 101 {
		repeated = append(repeated, step{at: after + time.Duration(i)*30*time.Second, err: boom})
	}
	var distinct []step
	var firstTen []string
	for i := range 20 {
		err := fmt.Errorf("step %c failed", 'a'+i)
		distinct = append(distinct, step{at: time.Duration(i) * time.Second, err: err})
		if i < 10 {
			firstTen = append(firstTen, err.Error())
		}
	}

	for _, tc := range []struct {
		name  string
		after time.Duration
		steps []step
		want  []string
	}{
		{name: "a failure of 299 s", after: after, steps: []step{{err: boom}, {at: 299 * time.Second, err: boom}}},
		{
			name: "a failure of 300 s", after: after,
			steps: []step{{err: boom}, {at: 299 * time.Second, err: boom}, {at: 300 * time.Second, err: boom}},
			want:  []string{"boom"},
		},
		{
			name: "a success between two failures", after: after,
			steps: []step{{err: boom}, {at: 200 * time.Second}, {at: 400 * time.Second, err: boom}},
		},
		{
			name: "the same error after a recovery", after: after,
			steps: []step{{err: boom}, {at: after, err: boom}, {at: 2 * after}, {at: 3 * after, err: boom}, {at: 4 * after, err: boom}},
			want:  []string{"boom", "boom"},
		},
		{
			name: "a success that asks for a requeue between two failures", after: after,
			steps: []step{
				{err: boom},
				{at: 200 * time.Second, res: reconcile.Result{RequeueAfter: time.Second}},
				{at: 400 * time.Second, err: boom},
			},
		},
		{name: "one error in every pass", after: after, steps: repeated, want: []string{"boom"}},
		{
			name: "a second error in one streak", after: after,
			steps: []step{{err: boom}, {at: after, err: boom}, {at: after + time.Second, err: bang}, {at: after + time.Minute, err: bang}},
			want:  []string{"boom", "bang"},
		},
		{
			name: "the streak of one error counts for the next", after: after,
			steps: []step{{err: boom}, {at: after, err: bang}},
			want:  []string{"bang"},
		},
		{name: "twenty errors in one streak", steps: distinct, want: firstTen},
		{name: "no wait", steps: []step{{err: boom}}, want: []string{"boom"}},
		{
			name: "a terminal error", after: after,
			steps: []step{{err: fmt.Errorf("creating the user: %w", reconcile.TerminalError(boom))}},
			want:  []string{"creating the user: terminal error: boom"},
		},
		{
			name: "a canceled pass starts no streak", after: after,
			steps: []step{{err: boom, ctx: canceled}, {at: after, err: boom}},
		},
		{
			name: "a canceled pass sends no event", after: after,
			steps: []step{{err: boom}, {at: after, err: boom, ctx: canceled}},
		},
		{
			name:  "a pass that ran into its deadline is a failure",
			steps: []step{{err: boom, ctx: expired}},
			want:  []string{"boom"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newRig(t, tc.after)
			for _, s := range tc.steps {
				f.clock = epoch.Add(s.at)
				ctx := s.ctx
				if ctx == nil {
					ctx = t.Context()
				}

				res, err := Reconciler("Keystone", returning[reconcile.Request](s.res, s.err)).
					Reconcile(ctx, request("openstack", "keystone"))

				g.Expect(res).To(gomega.Equal(s.res))
				if s.err == nil {
					g.Expect(err).NotTo(gomega.HaveOccurred())
				} else {
					g.Expect(err).To(gomega.BeIdenticalTo(s.err))
				}
			}
			g.Expect(f.values()).To(gomega.Equal(tc.want))
		})
	}
}

func TestReconciler_StreaksAreSeparate(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 5*time.Minute)
	ctx := t.Context()
	first, second := request("openstack", "one"), request("openstack", "two")

	f.pass(ctx, "Keystone", first, errors.New("boom"))
	f.clock = epoch.Add(4 * time.Minute)
	f.pass(ctx, "Keystone", second, errors.New("boom"))
	f.pass(ctx, "KeystoneIdentityBackend", first, errors.New("boom"))
	f.clock = epoch.Add(5 * time.Minute)
	f.pass(ctx, "Keystone", second, errors.New("boom"))
	f.pass(ctx, "KeystoneIdentityBackend", first, errors.New("boom"))
	g.Expect(f.values()).To(gomega.BeEmpty())

	// The success of one does not end the streak of another.
	f.pass(ctx, "Keystone", second, nil)
	f.pass(ctx, "KeystoneIdentityBackend", first, nil)
	f.pass(ctx, "Keystone", first, errors.New("boom"))
	g.Expect(f.values()).To(gomega.Equal([]string{"boom"}))
}

func TestReconciler_Event(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 5*time.Minute)
	err := errors.New(`secret "keystone-db" of openstack is 4711 bytes`)
	f.pass(t.Context(), "Keystone", request("openstack", "keystone"), err)
	f.clock = epoch.Add(5 * time.Minute)
	f.pass(t.Context(), "Keystone", request("openstack", "keystone"), err)

	g.Expect(f.transport.Events()).To(gomega.HaveLen(1))
	event := f.transport.Events()[0]
	g.Expect(event.Level).To(gomega.Equal(sentry.LevelError))
	g.Expect(event.Exception).To(gomega.Equal([]sentry.Exception{{Type: "Keystone", Value: err.Error()}}))
	g.Expect(event.Threads).To(gomega.BeEmpty())
	g.Expect(event.Tags).To(gomega.Equal(map[string]string{
		"controller": "Keystone", "namespace": "openstack", "name": "keystone",
	}))
	g.Expect(event.Fingerprint).To(gomega.Equal([]string{"Keystone", `secret "<name>-db" of <namespace> is <n> bytes`}))

	g.Expect(f.lines.with("")).To(gomega.HaveExactElements(gomega.And(
		gomega.ContainSubstring(`"level"=0 "msg"="error sent to the error tracking backend"`),
		gomega.ContainSubstring(`"eventID"="`+string(event.EventID)+`"`),
		gomega.ContainSubstring(`"controller"="Keystone" "namespace"="openstack" "name"="keystone"`),
		gomega.ContainSubstring(`"firstFailure"="2026-01-01T00:00:00Z"`),
	)))
}

func TestReconciler_LogsAnEventTheClientDrops(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 0)
	f.hub.Scope().AddEventProcessor(func(*sentry.Event, *sentry.EventHint) *sentry.Event { return nil })

	f.pass(t.Context(), "Keystone", request("openstack", "keystone"), errors.New("boom"))

	g.Expect(f.transport.Events()).To(gomega.BeEmpty())
	g.Expect(f.lines.with("")).To(gomega.HaveExactElements(gomega.And(
		gomega.ContainSubstring(`"msg"="the error tracking client dropped an event" "error"=`),
		gomega.ContainSubstring(`"controller"="Keystone" "namespace"="openstack" "name"="keystone"`),
	)))
}

func TestReconciler_RequestTypes(t *testing.T) {
	type unknown struct{ Name string }
	named := map[string]string{"controller": "Keystone", "namespace": "openstack", "name": "keystone"}
	req := request("openstack", "keystone")

	for _, tc := range []struct {
		name string
		pass func(ctx context.Context) error
		want map[string]string
	}{
		{
			name: "controller-runtime",
			pass: func(ctx context.Context) error {
				_, err := Reconciler("Keystone", returning[reconcile.Request](reconcile.Result{}, errors.New("boom"))).Reconcile(ctx, req)
				return err
			},
			want: named,
		},
		{
			name: "multicluster-runtime",
			pass: func(ctx context.Context) error {
				_, err := Reconciler("Keystone", returning[mcreconcile.Request](reconcile.Result{}, errors.New("boom"))).
					Reconcile(ctx, mcreconcile.Request{Request: req, ClusterName: "edge"})
				return err
			},
			want: map[string]string{"controller": "Keystone", "namespace": "openstack", "name": "keystone", "cluster": "edge"},
		},
		{
			name: "multicluster-runtime on the management cluster",
			pass: func(ctx context.Context) error {
				_, err := Reconciler("Keystone", returning[mcreconcile.Request](reconcile.Result{}, errors.New("boom"))).
					Reconcile(ctx, mcreconcile.Request{Request: req})
				return err
			},
			want: named,
		},
		{
			name: "a type without a name",
			pass: func(ctx context.Context) error {
				_, err := Reconciler("Keystone", returning[unknown](reconcile.Result{}, errors.New("boom"))).
					Reconcile(ctx, unknown{Name: "keystone"})
				return err
			},
			want: map[string]string{"controller": "Keystone", "namespace": "", "name": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newRig(t, 0)
			g.Expect(tc.pass(t.Context())).To(gomega.MatchError("boom"))
			g.Expect(f.transport.Events()).To(gomega.HaveLen(1))
			g.Expect(f.transport.Events()[0].Tags).To(gomega.Equal(tc.want))
			for tag, value := range tc.want {
				g.Expect(f.lines.with(fmt.Sprintf("%q=%q", tag, value))).To(gomega.HaveLen(1), "the log line has the tag %s", tag)
			}
		})
	}
}

func TestReconciler_Concurrent(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 0)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			req := request("openstack", fmt.Sprintf("cr-%d", i%5))
			for range 20 {
				f.pass(t.Context(), "Keystone", req, errors.New("boom"))
			}
		})
	}
	wg.Wait()
	g.Expect(f.values()).To(gomega.HaveLen(5), "one event per request")
}

func panicInReconcile() { panic("boom in a reconciler") }

func panicInWebhook() { panic(errors.New("boom in a webhook")) }

// The panics take the way through controller-runtime that recovers them.
func TestPanic_LeavesOneEventWithItsStack(t *testing.T) {
	inReconcile := func(ctx context.Context) {
		c, err := controller.NewUnmanaged("panics", controller.Options{
			SkipNameValidation: ptr.To(true),
			Reconciler: Reconciler("Keystone", reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
				panicInReconcile()
				return reconcile.Result{}, nil
			})),
		})
		if err != nil {
			t.Fatalf("creating a controller: %v", err)
		}
		_, _ = c.Reconcile(ctx, request("openstack", "keystone"))
	}
	inWebhook := func(ctx context.Context) {
		hook := &admission.Webhook{Handler: admission.HandlerFunc(func(context.Context, admission.Request) admission.Response {
			panicInWebhook()
			return admission.Allowed("")
		})}
		hook.Handle(ctx, admission.Request{})
	}

	for _, tc := range []struct {
		name  string
		pass  func(ctx context.Context)
		value string
		frame string
	}{
		{name: "a reconciler", pass: inReconcile, value: "boom in a reconciler", frame: "panicInReconcile"},
		{name: "an admission webhook", pass: inWebhook, value: "boom in a webhook", frame: "panicInWebhook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newRig(t, 0)
			handlers := utilruntime.PanicHandlers
			utilruntime.PanicHandlers = []func(context.Context, any){f.handlePanic}
			t.Cleanup(func() { utilruntime.PanicHandlers = handlers })

			for range 10 {
				tc.pass(t.Context())
			}

			g.Expect(f.transport.Events()).To(gomega.HaveLen(1))
			event := f.transport.Events()[0]
			g.Expect(event.Level).To(gomega.Equal(sentry.LevelFatal))
			g.Expect(event.Exception).To(gomega.HaveLen(1))
			g.Expect(event.Exception[0].Type).To(gomega.Equal("panic"))
			g.Expect(event.Exception[0].Value).To(gomega.Equal(tc.value))
			own := slices.DeleteFunc(slices.Clone(event.Exception[0].Stacktrace.Frames), func(f sentry.Frame) bool {
				return !strings.HasPrefix(f.Module, "github.com/c5c3/cobaltcore/")
			})
			g.Expect(own).NotTo(gomega.BeEmpty())
			g.Expect(own[len(own)-1].Function).To(gomega.Equal(tc.frame))
			g.Expect(f.streaks).To(gomega.BeEmpty(), "a panic is no failure of the request")
		})
	}
}

// recovered calls fn and passes its panic to the handler of f.
func (f *rig) recovered(fn func()) {
	defer func() { f.handlePanic(context.Background(), recover()) }()
	fn()
}

func TestPanic_OneEventPerValueAndLocation(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 0)

	f.recovered(func() { panic("boom") })
	f.recovered(func() { panic("boom") })
	f.recovered(func() { panic(fmt.Errorf("proxying: %w", http.ErrAbortHandler)) })
	f.recovered(func() { panic(http.ErrAbortHandler) })
	g.Expect(f.values()).To(gomega.Equal([]string{"boom", "boom"}))
}

func TestPanic_KeepsTheStreak(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newRig(t, 5*time.Minute)
	req := request("openstack", "keystone")
	panics := Reconciler("Keystone", reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		panic("bang")
	}))

	f.pass(t.Context(), "Keystone", req, errors.New("boom"))
	f.clock = epoch.Add(2 * time.Minute)
	g.Expect(func() { _, _ = panics.Reconcile(t.Context(), req) }).To(gomega.Panic())
	f.clock = epoch.Add(5 * time.Minute)
	f.pass(t.Context(), "Keystone", req, errors.New("boom"))

	g.Expect(f.values()).To(gomega.Equal([]string{"boom"}))
}

// The goroutine of the second panic may end the process, and with it the
// delivery the first one waits for.
func TestPanic_ARepeatedOneWaitsForTheEventOfTheFirst(t *testing.T) {
	g := gomega.NewWithT(t)
	arrived, answered := make(chan struct{}, 1), make(chan struct{})
	answer := sync.OnceFunc(func() { close(answered) })
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		arrived <- struct{}{}
		<-answered
	}))
	t.Cleanup(server.Close)
	// Close waits for the handler, also after a failed assertion.
	t.Cleanup(answer)
	r := startWith(t, strings.Replace(server.URL, "http://", "http://secretkey@", 1)+"/1", Options{})
	handled := func() chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { r.handlePanic(context.Background(), recover()) }()
			panic("boom")
		}()
		return done
	}

	first := handled()
	g.Eventually(arrived).Should(gomega.Receive())
	second := handled()

	g.Consistently(second, 200*time.Millisecond).ShouldNot(gomega.BeClosed())
	answer()
	g.Eventually(first).Should(gomega.BeClosed())
	g.Eventually(second).Should(gomega.BeClosed())
	g.Expect(arrived).To(gomega.BeEmpty(), "one event for both")
}

// The panic ends the process, so it runs in a second process of this test
// binary.
func TestPanic_ThatEndsTheProcessLeavesAnEvent(t *testing.T) {
	const child = "ERRORREPORT_PANIC_CHILD"
	if os.Getenv(child) != "" {
		Start(Options{})
		go func() {
			defer utilruntime.HandleCrash()
			panic("boom in a goroutine")
		}()
		// Exit with 0 only when the panic did not end the process.
		time.Sleep(10 * time.Second)
		return
	}

	g := gomega.NewWithT(t)
	b := newBackend(t, http.StatusOK)
	self, err := os.Executable()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	cmd := exec.Cmd{
		Path: self,
		Args: []string{self, "-test.run=^" + t.Name() + "$"},
		Env:  append(os.Environ(), child+"=1", "SENTRY_DSN="+b.dsn()),
	}
	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError
	g.Expect(errors.As(err, &exit)).To(gomega.BeTrue(), "the process must end with an error, got %v:\n%s", err, out)
	events := b.received()
	g.Expect(events).To(gomega.HaveLen(1))
	g.Expect(events[0].Level).To(gomega.Equal(sentry.LevelFatal))
	g.Expect(events[0].Exception).To(gomega.HaveLen(1))
	g.Expect(events[0].Exception[0].Value).To(gomega.Equal("boom in a goroutine"))
}

func TestClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "an error that ends the process",
			err:  errors.New("unable to start manager: dial tcp 10.96.0.1:443 from keystone-system"),
			want: []string{"Manager", "unable to start manager: dial tcp <ip>:443 from <operator-namespace>"},
		},
		{name: "a lost leader election", err: fmt.Errorf("problem running manager: %w", errors.New("leader election lost"))},
		{name: "the end after a SIGTERM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newRig(t, 5*time.Minute)

			f.Close(tc.err)

			if tc.want == nil {
				g.Expect(f.transport.Events()).To(gomega.BeEmpty())
				return
			}
			g.Expect(f.transport.Events()).To(gomega.HaveLen(1))
			event := f.transport.Events()[0]
			g.Expect(event.Level).To(gomega.Equal(sentry.LevelFatal))
			g.Expect(event.Exception).To(gomega.Equal([]sentry.Exception{{Type: "Manager", Value: tc.err.Error()}}))
			g.Expect(event.Fingerprint).To(gomega.Equal(tc.want))
		})
	}
}

func TestClose_NilReporter(t *testing.T) {
	var r *Reporter
	r.Close(errors.New("boom"))
}

func TestClose_DoesNotWaitForABackendThatDoesNotAnswer(t *testing.T) {
	g := gomega.NewWithT(t)
	// Nothing accepts a connection of this listener.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(func() { _ = listener.Close() })
	r := startWith(t, "http://secretkey@"+listener.Addr().String()+"/1", Options{})

	start := time.Now()
	r.Close(errors.New("boom"))

	g.Expect(time.Since(start)).To(gomega.BeNumerically("<", 3*time.Second))
	g.Expect(processLog.with("stopped waiting for the delivery of events")).To(gomega.HaveLen(1))
}
