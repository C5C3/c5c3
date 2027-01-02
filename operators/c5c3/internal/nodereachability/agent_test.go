// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package nodereachability

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
)

const testNamespace = "node-reachability-system"

var testStart = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

// testLog collects the lines of a logger.
type testLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *testLog) logger() logr.Logger {
	return funcr.New(func(_, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, args)
	}, funcr.Options{})
}

func (l *testLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// agentPod returns an agent pod on node that is Ready since the given time.
func agentPod(name, node, ip string, since time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: testNamespace, UID: types.UID("uid-" + name),
			Labels: map[string]string{labelName: agentName},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			PodIP: ip,
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since),
			}},
		},
	}
}

// agentRig runs the rounds of one agent, the pod "own" on node "a", against a fake API
// server and a fake network.
type agentRig struct {
	*agent
	t      *testing.T
	log    testLog
	clock  time.Time
	writes int
	// applyErr is the answer of the API server to a write.
	applyErr error
	// results are the results of a dial by address. An address without one answers.
	results map[string]error
	mu      sync.Mutex
	dialed  []string
}

func newAgentRig(t *testing.T, pods ...client.Object) *agentRig {
	t.Helper()
	rig := &agentRig{t: t, clock: testStart, results: map[string]error{}}
	c := fake.NewClientBuilder().WithScheme(bootstrap.NewScheme()).WithObjects(pods...).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				expectDeadline(t, ctx, 5*time.Second)
				if rig.applyErr != nil {
					return rig.applyErr
				}
				rig.writes++
				return c.Apply(ctx, obj, opts...)
			},
		}).Build()
	rig.agent = &agent{
		client: c,
		pod:    podIdentity{name: "own", uid: "uid-own", namespace: testNamespace, node: "a"},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			expectDeadline(t, ctx, 2*time.Second)
			NewWithT(t).Expect(network).To(Equal("tcp"))
			rig.dialed = append(rig.dialed, address)
			if err := rig.results[address]; err != nil {
				return nil, err
			}
			conn, _ := net.Pipe()
			return conn, nil
		},
		now: func() time.Time { return rig.clock },
	}
	rig.agent.log = rig.log.logger()
	return rig
}

// expectDeadline checks that a call without an answer holds up the round for at most limit.
func expectDeadline(t *testing.T, ctx context.Context, limit time.Duration) {
	t.Helper()
	g := NewWithT(t)
	deadline, ok := ctx.Deadline()
	g.Expect(ok).To(BeTrue(), "the call has no timeout")
	g.Expect(time.Until(deadline)).To(BeNumerically("<=", limit))
}

// rounds runs count rounds, 10 seconds apart, and returns the error of the last one.
func (r *agentRig) rounds(count int) error {
	r.t.Helper()
	var err error
	for range count {
		r.dialed = nil
		err = r.round(context.Background())
		r.clock = r.clock.Add(roundInterval)
	}
	return err
}

func (r *agentRig) report() (*corev1.ConfigMap, report) {
	r.t.Helper()
	g := NewWithT(r.t)
	var cm corev1.ConfigMap
	g.Expect(r.client.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "own"}, &cm)).To(Succeed())
	var rep report
	g.Expect(json.Unmarshal([]byte(cm.Data[reportKey]), &rep)).To(Succeed())
	return &cm, rep
}

// dialError has the form net.Dialer gives an error of connect.
func dialError(err error) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", err)}
}

func TestAgent_DialsTheReadyAgentsOfOtherNodes(t *testing.T) {
	g := NewWithT(t)
	notReady := agentPod("not-ready", "b", "10.0.1.9", testStart)
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	noCondition := agentPod("no-condition", "b", "10.0.1.8", testStart)
	noCondition.Status.Conditions = nil
	other := agentPod("controller", "b", "10.0.1.7", testStart)
	other.Labels[labelName] = "node-reachability-controller"

	rig := newAgentRig(t,
		agentPod("own", "a", "10.0.0.1", testStart),
		agentPod("neighbour", "a", "10.0.0.2", testStart),
		agentPod("b-1", "b", "10.0.1.1", testStart),
		agentPod("c-1", "c", "fd00::1", testStart),
		agentPod("no-ip", "b", "", testStart),
		notReady, noCondition, other,
	)
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.dialed).To(ConsistOf("10.0.1.1:8081", "[fd00::1]:8081"))
}

func TestAgent_JudgesTheResultOfADial(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	_, timeout := (&net.Dialer{}).DialContext(expired, "tcp", "127.0.0.1:1")

	for name, tc := range map[string]struct {
		err                error
		reached, unreached bool
	}{
		"accepted":                 {err: nil, reached: true},
		"refused":                  {err: dialError(syscall.ECONNREFUSED), reached: true},
		"timeout of the dialer":    {err: timeout, unreached: true},
		"timeout of the kernel":    {err: dialError(syscall.ETIMEDOUT), unreached: true},
		"no route to the host":     {err: dialError(syscall.EHOSTUNREACH), unreached: true},
		"no route to the network":  {err: dialError(syscall.ENETUNREACH), unreached: true},
		"no file descriptor":       {err: dialError(syscall.EMFILE)},
		"no port":                  {err: dialError(syscall.EADDRNOTAVAIL)},
		"refused by a policy":      {err: dialError(syscall.EPERM)},
		"no memory for the socket": {err: dialError(syscall.EAGAIN)},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(reached(tc.err)).To(Equal(tc.reached), "%v", tc.err)
			g.Expect(unreached(tc.err)).To(Equal(tc.unreached), "%v", tc.err)
		})
	}
}

func TestAgent_ReportsAPairAtItsNinthFailure(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart), agentPod("b-2", "b", "10.0.1.2", testStart))
	rig.results["10.0.1.2:8081"] = dialError(syscall.EHOSTUNREACH)

	g.Expect(rig.rounds(8)).To(Succeed())
	_, rep := rig.report()
	g.Expect(rep.Broken).To(BeEmpty())

	g.Expect(rig.rounds(1)).To(Succeed())
	_, rep = rig.report()
	g.Expect(rep.Broken).To(Equal([]string{"b-2"}))

	// The window holds 9 failures: after 21 successes they are still among the last 30.
	delete(rig.results, "10.0.1.2:8081")
	g.Expect(rig.rounds(21)).To(Succeed())
	_, rep = rig.report()
	g.Expect(rep.Broken).To(Equal([]string{"b-2"}))
	g.Expect(rig.rounds(1)).To(Succeed())
	_, rep = rig.report()
	g.Expect(rep.Broken).To(BeEmpty())
}

func TestAgent_LeavesOutAnAttemptThatSaysNothing(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
	rig.results["10.0.1.1:8081"] = dialError(syscall.EHOSTUNREACH)
	g.Expect(rig.rounds(8)).To(Succeed())

	rig.results["10.0.1.1:8081"] = dialError(syscall.EMFILE)
	g.Expect(rig.rounds(40)).To(Succeed())
	window := rig.windows[pairKey{uid: "uid-b-1", ip: "10.0.1.1"}]
	g.Expect(window.failures).To(HaveLen(8), "the window stays as it is")
	g.Expect(rig.log.text()).To(And(ContainSubstring(`"pod"="b-1"`), ContainSubstring(syscall.EMFILE.Error())))
}

func TestAgent_ForgetsATargetThatLeft(t *testing.T) {
	g := NewWithT(t)
	pod := agentPod("b-1", "b", "10.0.1.1", testStart)
	rig := newAgentRig(t, pod)
	rig.results["10.0.1.1:8081"] = dialError(syscall.EHOSTUNREACH)
	rig.results["10.0.1.2:8081"] = dialError(syscall.EHOSTUNREACH)
	g.Expect(rig.rounds(9)).To(Succeed())
	_, rep := rig.report()
	g.Expect(rep.Broken).To(Equal([]string{"b-1"}))

	// The same pod with another IP is another target.
	pod.Status.PodIP = "10.0.1.2"
	g.Expect(rig.client.Status().Update(context.Background(), pod)).To(Succeed())
	g.Expect(rig.rounds(1)).To(Succeed())
	_, rep = rig.report()
	g.Expect(rep.Broken).To(BeEmpty())
	g.Expect(rig.windows).To(HaveLen(1))

	g.Expect(rig.client.Delete(context.Background(), pod)).To(Succeed())
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.windows).To(BeEmpty())
}

func TestAgent_ANewUIDOnTheSameIPStartsEmpty(t *testing.T) {
	g := NewWithT(t)
	pod := agentPod("b-1", "b", "10.0.1.1", testStart)
	rig := newAgentRig(t, pod)
	rig.results["10.0.1.1:8081"] = dialError(syscall.EHOSTUNREACH)
	g.Expect(rig.rounds(9)).To(Succeed())
	_, rep := rig.report()
	g.Expect(rep.Broken).To(Equal([]string{"b-1"}))

	g.Expect(rig.client.Delete(t.Context(), pod)).To(Succeed())
	g.Expect(rig.client.Create(t.Context(), agentPod("b-2", "b", "10.0.1.1", testStart))).To(Succeed())
	g.Expect(rig.rounds(1)).To(Succeed())
	_, rep = rig.report()
	g.Expect(rep.Broken).To(BeEmpty(), "b-2 does not inherit the failures of b-1")
}

func TestAgent_ReportsWithoutATarget(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("own", "a", "10.0.0.1", testStart))
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.dialed).To(BeEmpty())

	cm, _ := rig.report()
	g.Expect(cm.Data[reportKey]).To(Equal(`{"time":"2027-01-02T10:00:00Z","broken":[]}`))
	g.Expect(cm.Labels).To(Equal(map[string]string{"app.kubernetes.io/name": "node-reachability-report"}))
	g.Expect(cm.OwnerReferences).To(Equal([]metav1.OwnerReference{
		{APIVersion: "v1", Kind: "Pod", Name: "own", UID: "uid-own"},
	}), "the report goes with the pod, and blockOwnerDeletion stays out")
}

func TestAgent_WritesAnUnchangedReportInEveryThirdRound(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.writes).To(Equal(1))
	g.Expect(rig.rounds(2)).To(Succeed())
	g.Expect(rig.writes).To(Equal(1))
	// The ticker can be early.
	rig.clock = rig.clock.Add(-time.Millisecond)
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.writes).To(Equal(2))
}

func TestAgent_GoesOnWithoutTheAPIServer(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
	g.Expect(rig.rounds(1)).To(Succeed())

	rig.applyErr = context.DeadlineExceeded
	g.Expect(rig.rounds(2)).To(Succeed(), "no write is due")
	rig.results["10.0.1.1:8081"] = dialError(syscall.EHOSTUNREACH)
	for range 9 {
		err := rig.rounds(1)
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err).To(MatchError(ContainSubstring("writing the report")))
		g.Expect(rig.dialed).To(Equal([]string{"10.0.1.1:8081"}), "the agent goes on dialing")
	}

	rig.applyErr = nil
	g.Expect(rig.rounds(1)).To(Succeed())
	_, rep := rig.report()
	g.Expect(rep.Broken).To(Equal([]string{"b-1"}), "the first round with an answer writes the report")
}

// A write can reach the API server although its answer is lost. The next round writes
// again, even when its list is the one of the last write that was answered.
func TestAgent_RepeatsAWriteWithoutAnAnswer(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
	g.Expect(rig.rounds(1)).To(Succeed())
	pod := agentPod("b-1", "b", "10.0.1.1", testStart)
	rig.windows[keyOf(pod)] = &window{failures: []bool{true, true, true, true, true, true, true, true, true}}
	rig.applyErr = context.DeadlineExceeded
	g.Expect(rig.rounds(1)).NotTo(Succeed())

	rig.applyErr = nil
	rig.windows[keyOf(pod)] = &window{}
	g.Expect(rig.rounds(1)).To(Succeed())
	g.Expect(rig.writes).To(Equal(2))
}

func TestAgent_StartLogsTheErrorOfARoundAndGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewWithT(t)
		rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
		rig.applyErr = context.DeadlineExceeded
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- rig.Start(ctx) }()

		time.Sleep(2*roundInterval + time.Second)
		synctest.Wait()
		g.Expect(rig.log.text()).To(ContainSubstring(context.DeadlineExceeded.Error()))
		g.Expect(rig.dialed).To(HaveLen(3), "a round that fails is followed by the next one")

		cancel()
		g.Expect(<-done).To(Succeed())
		g.Expect(rig.NeedLeaderElection()).To(BeFalse())
	})
}

func TestAgent_RecordsNoDialThatTheShutdownCutShort(t *testing.T) {
	g := NewWithT(t)
	rig := newAgentRig(t, agentPod("b-1", "b", "10.0.1.1", testStart))
	rig.results["10.0.1.1:8081"] = errors.New("operation was canceled")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.Expect(rig.round(ctx)).To(MatchError(context.Canceled))
	g.Expect(rig.writes).To(BeZero())
}

func TestConnect_AgainstTheLoopback(t *testing.T) {
	g := NewWithT(t)
	// Nothing listens on port 8081 of this address, so the kernel refuses the connection.
	a := &agent{dial: (&net.Dialer{}).DialContext}
	err := a.connect(context.Background(), "127.83.17.91")
	if err == nil {
		t.Skip("a process of this host listens on port 8081 of every address")
	}
	g.Expect(reached(err)).To(BeTrue(), "%v", err)
}

func TestIdentityFromEnv(t *testing.T) {
	all := map[string]string{
		envPodName: "own", envPodUID: "uid-own", envPodNamespace: testNamespace, envNodeName: "a",
	}
	for _, missing := range []string{envPodName, envPodUID, envPodNamespace, envNodeName} {
		t.Run("without "+missing, func(t *testing.T) {
			for name, value := range all {
				t.Setenv(name, value)
			}
			t.Setenv(missing, "")
			NewWithT(t).Expect(setupAgent(nil, bootstrap.SetupOptions{})).
				To(MatchError("the environment variable " + missing + " is empty"))
		})
	}
	t.Run("complete", func(t *testing.T) {
		for name, value := range all {
			t.Setenv(name, value)
		}
		identity, err := identityFromEnv()
		g := NewWithT(t)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(identity).To(Equal(podIdentity{name: "own", uid: "uid-own", namespace: testNamespace, node: "a"}))
	})
}
