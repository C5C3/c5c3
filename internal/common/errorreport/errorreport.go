// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package errorreport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
)

const (
	// maxEventsPerStreak bounds a request whose error text differs in every pass
	// even after normalize.
	maxEventsPerStreak = 10

	// flushTimeout bounds the wait for the delivery of events after a panic and at
	// the end of the process.
	flushTimeout = 2 * time.Second

	// managerKind is the kind of an error that ends the process.
	managerKind = "Manager"

	// leaderElectionLost is the text of the error controller-runtime ends the
	// manager with when it loses the lease. The error has no type to match.
	leaderElectionLost = "leader election lost"

	// modulePath is the prefix of every package of this repository.
	modulePath = "github.com/c5c3/cobaltcore/"
)

// active is the reporter Reconciler wraps for, nil without one. Start sets it
// before any controller exists, so nothing reads it concurrently.
var active *Reporter

// Options configures a Reporter.
type Options struct {
	// ReportAfter is how long a request has to fail without a success before its
	// errors become events. 0 sends the first failure.
	ReportAfter time.Duration
	// OperatorNamespace is the namespace of the operator pod. It is left out of
	// the text that groups events. Empty when it is unknown.
	OperatorNamespace string
}

// Reporter sends events and remembers which ones it has sent.
type Reporter struct {
	opts Options
	hub  *sentry.Hub
	log  logr.Logger
	now  func() time.Time

	// mu guards streaks.
	mu      sync.Mutex
	streaks map[streakKey]*streak

	// panics maps the message and location of every panic to the *sync.Once that
	// captures its event.
	panics sync.Map
}

// streakKey identifies a request of one controller. Two controllers can hold the
// same request.
type streakKey struct {
	kind    string
	request any
}

// streak is a run of failures of one request without a success.
type streak struct {
	since time.Time
	// sent holds the normalized messages that became events.
	sent []string
}

// Start switches error tracking on for this process when SENTRY_DSN is set. It
// returns nil, and changes nothing, when the variable is empty or holds no valid
// DSN. Call it before the first controller is registered: Reconciler looks for
// the reporter once.
func Start(opts Options) *Reporter {
	dsn := os.Getenv("SENTRY_DSN")
	if dsn == "" {
		return nil
	}
	log := ctrl.Log.WithName("error-tracking")
	client := clientOptions(dsn, log)
	r, err := newReporter(opts, client, log)
	if err != nil {
		// The error repeats the DSN and with it the key.
		log.Error(nil, "error tracking is off: SENTRY_DSN is not a valid DSN")
		return nil
	}
	active = r
	utilruntime.PanicHandlers = append(utilruntime.PanicHandlers, r.handlePanic)
	log.Info("error tracking enabled", "environment", client.Environment, "release", client.Release,
		"reportAfter", opts.ReportAfter.String())
	return r
}

// clientOptions returns the options of the SDK client. The client sends error
// events only.
func clientOptions(dsn string, log logr.Logger) sentry.ClientOptions {
	return sentry.ClientOptions{
		Dsn:     dsn,
		Release: os.Getenv("SENTRY_RELEASE"),
		// The SDK of the service images sends the same default. This one has none.
		Environment:          cmp.Or(os.Getenv("SENTRY_ENVIRONMENT"), "production"),
		DisableClientReports: true,
		// A clone of the default transport honors HTTPS_PROXY and NO_PROXY.
		HTTPTransport: &loggingTransport{next: http.DefaultTransport.(*http.Transport).Clone(), log: log},
	}
}

func newReporter(opts Options, client sentry.ClientOptions, log logr.Logger) (*Reporter, error) {
	c, err := sentry.NewClient(client)
	if err != nil {
		return nil, fmt.Errorf("creating the client: %w", err)
	}
	return &Reporter{
		opts:    opts,
		hub:     sentry.NewHub(c, sentry.NewScope()),
		log:     log,
		now:     time.Now,
		streaks: map[streakKey]*streak{},
	}, nil
}

// Close sends err, the error the process ends with, and waits up to two seconds
// for events that are not delivered yet. It sends nothing for a nil err, nor for
// a lost leader election, which the restart resolves. A nil Reporter does
// nothing.
func (r *Reporter) Close(err error) {
	if r == nil {
		return
	}
	if err != nil && !strings.Contains(err.Error(), leaderElectionLost) {
		event := newEvent(sentry.LevelFatal, sentry.Exception{Type: managerKind, Value: err.Error()})
		event.Fingerprint = []string{managerKind, normalize(err.Error(), "", "", r.opts.OperatorNamespace)}
		r.hub.CaptureEvent(event)
	}
	r.flush()
}

// Reconciler returns a reconciler that calls rec and reports the errors it keeps
// returning. kind names the resource the controller owns and becomes the
// exception type of the event. It is the Kubernetes kind where the resource has
// one of its own. The result and the error of rec stay as they are. Without a
// reporter it returns rec itself.
func Reconciler[request comparable](kind string, rec reconcile.TypedReconciler[request]) reconcile.TypedReconciler[request] {
	r := active
	if r == nil {
		return rec
	}
	return reconcile.TypedFunc[request](func(ctx context.Context, req request) (reconcile.Result, error) {
		// A panic in rec leaves the streak of req as it is.
		result, err := rec.Reconcile(ctx, req)
		r.observe(ctx, kind, req, err)
		return result, err
	})
}

// observe records the outcome of one pass and sends an event when it is due.
func (r *Reporter) observe(ctx context.Context, kind string, req any, err error) {
	key := streakKey{kind: kind, request: req}
	if err == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.streaks, key)
		return
	}
	// The process is shutting down. An expired deadline is a failure.
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	cluster, name := requestName(req)
	message := normalize(err.Error(), name.Name, name.Namespace, r.opts.OperatorNamespace)
	since, due := r.recordFailure(key, message, errors.Is(err, reconcile.TerminalError(nil)))
	if !due {
		return
	}

	event := newEvent(sentry.LevelError, sentry.Exception{Type: kind, Value: err.Error()})
	event.Fingerprint = []string{kind, message}
	event.Tags = map[string]string{"controller": kind, "namespace": name.Namespace, "name": name.Name}
	log := r.log.WithValues("controller", kind, "namespace", name.Namespace, "name", name.Name)
	if cluster != "" {
		event.Tags["cluster"] = cluster
		log = log.WithValues("cluster", cluster)
	}
	id := r.hub.CaptureEvent(event)
	if id == nil {
		log.Error(nil, "the error tracking client dropped an event")
		return
	}
	log.Info("error sent to the error tracking backend", "eventID", *id,
		"firstFailure", since.UTC().Format(time.RFC3339))
}

// recordFailure adds a failure with the normalized message to the streak of key.
// It returns the start of the streak and whether the failure is due as an event,
// which it then counts as sent. A terminal error does not wait for ReportAfter,
// because controller-runtime does not retry it.
func (r *Reporter) recordFailure(key streakKey, message string, terminal bool) (since time.Time, due bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	s, found := r.streaks[key]
	if !found {
		s = &streak{since: now}
		r.streaks[key] = s
	}
	if !terminal && now.Sub(s.since) < r.opts.ReportAfter {
		return s.since, false
	}
	if len(s.sent) >= maxEventsPerStreak || slices.Contains(s.sent, message) {
		return s.since, false
	}
	s.sent = append(s.sent, message)
	return s.since, true
}

// requestName returns the cluster, the namespace and the name of req, empty for
// a request type that carries none. The cluster is also empty for the management
// cluster.
func requestName(req any) (cluster string, name types.NamespacedName) {
	switch req := req.(type) {
	case reconcile.Request:
		return "", req.NamespacedName
	case mcreconcile.Request:
		return string(req.ClusterName), req.NamespacedName
	default:
		return "", types.NamespacedName{}
	}
}

// handlePanic is a function for utilruntime.PanicHandlers. It sends one event per
// panic value and location, and waits for the delivery, because the process may
// end directly afterward. A repeated panic waits as well: its goroutine may end
// the process while the event of the first one is on its way.
func (r *Reporter) handlePanic(_ context.Context, value any) {
	// net/http aborts a handler with this value on purpose.
	if err, ok := value.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		return
	}
	// The SDK leaves out the frames below the panic, those of this handler.
	stack := sentry.NewStacktrace()
	message := fmt.Sprint(value)
	once, _ := r.panics.LoadOrStore(message+" at "+location(stack), new(sync.Once))
	once.(*sync.Once).Do(func() {
		r.hub.CaptureEvent(newEvent(sentry.LevelFatal,
			sentry.Exception{Type: "panic", Value: message, Stacktrace: stack}))
	})
	r.flush()
}

// location returns the innermost frame of stack that belongs to this repository,
// empty when there is none.
func location(stack *sentry.Stacktrace) string {
	for _, frame := range slices.Backward(stack.Frames) {
		if strings.HasPrefix(frame.Module, modulePath) {
			return fmt.Sprintf("%s.%s:%d", frame.Module, frame.Function, frame.Lineno)
		}
	}
	return ""
}

// flush waits up to flushTimeout for the delivery of events.
func (r *Reporter) flush() {
	if !r.hub.Flush(flushTimeout) {
		r.log.Info("stopped waiting for the delivery of events", "timeout", flushTimeout.String())
	}
}

func newEvent(level sentry.Level, exception sentry.Exception) *sentry.Event {
	event := sentry.NewEvent()
	event.Level = level
	event.Exception = []sentry.Exception{exception}
	return event
}

// loggingTransport logs each event the backend does not take. The SDK drops such
// an event without a word. The key of the DSN is in a header of the request, so
// neither the host nor an error of next contains it.
type loggingTransport struct {
	next http.RoundTripper
	log  logr.Logger
}

const notTakenMessage = "the error tracking backend did not take an event"

// RoundTrip implements http.RoundTripper.
func (t *loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil:
		t.log.Error(err, notTakenMessage, "host", req.URL.Host)
	case resp.StatusCode >= http.StatusMultipleChoices:
		t.log.Error(nil, notTakenMessage, "host", req.URL.Host, "status", resp.StatusCode)
	}
	return resp, err
}
