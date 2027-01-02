// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package nodereachability finds a node that has lost part of its pod-to-pod
// connections and takes the control plane off it.
//
// It holds two commands of the c5c3-operator image. The agents open TCP connections to
// the agents on the other nodes and report the pairs that fail. The controller compares
// the reports, avoids a node that most of the other nodes cannot reach, and returns it
// once the connections work again.
//
// The rights of both are written by hand in deploy/bases/node-reachability. A kubebuilder
// RBAC marker in this package would give them to the c5c3-operator.
package nodereachability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
)

// AgentLeaderElectionID names the lease of the agent command. bootstrap.Run wants a name
// from every command, but the agents run without leader election.
const AgentLeaderElectionID = "node-reachability-agent.openstack.c5c3.io"

const (
	// labelName is the label that tells the agent pods and the reports from the rest of
	// the namespace.
	labelName = "app.kubernetes.io/name"

	// agentName is the labelName value of the agent pods.
	agentName = "node-reachability-agent"

	// agentPort is the health endpoint every agent serves.
	agentPort = "8081"

	// roundInterval is the time between two rounds of an agent or of the controller.
	roundInterval = 10 * time.Second

	// dialTimeout is how long an agent waits for the answer of a target.
	dialTimeout = 2 * time.Second

	// reportInterval is the age at which an agent writes an unchanged report again.
	reportInterval = 30 * time.Second

	// reportTimeout bounds the write of a report. With dialTimeout it keeps a round
	// inside roundInterval.
	reportTimeout = 5 * time.Second
)

// RunAgent runs the agent command until the process gets a signal.
func RunAgent() error {
	return bootstrap.Run(bootstrap.ManagerConfig{
		Scheme:           bootstrap.NewScheme(),
		LeaderElectionID: AgentLeaderElectionID,
		Namespace:        os.Getenv(envPodNamespace),
		SetupFunc:        setupAgent,
	})
}

// The environment the manifests fill from the downward API.
const (
	envPodName      = "POD_NAME"
	envPodUID       = "POD_UID"
	envPodNamespace = "POD_NAMESPACE"
	envNodeName     = "NODE_NAME"
)

// requiredEnv returns the value of an environment variable, or an error with its name
// when it is empty.
func requiredEnv(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("the environment variable %s is empty", name)
	}
	return value, nil
}

// podIdentity is the pod an agent runs in.
type podIdentity struct {
	name      string
	uid       types.UID
	namespace string
	node      string
}

// identityFromEnv reads the identity of the agent's own pod.
func identityFromEnv() (podIdentity, error) {
	values := make(map[string]string, 4)
	for _, name := range []string{envPodName, envPodUID, envPodNamespace, envNodeName} {
		value, err := requiredEnv(name)
		if err != nil {
			return podIdentity{}, err
		}
		values[name] = value
	}
	return podIdentity{
		name:      values[envPodName],
		uid:       types.UID(values[envPodUID]),
		namespace: values[envPodNamespace],
		node:      values[envNodeName],
	}, nil
}

// setupAgent adds the rounds of the agent to the local manager.
func setupAgent(mcMgr mcmanager.Manager, _ bootstrap.SetupOptions) error {
	identity, err := identityFromEnv()
	if err != nil {
		return err
	}
	mgr := mcMgr.GetLocalManager()
	return mgr.Add(&agent{
		client: mgr.GetClient(),
		pod:    identity,
		dial:   (&net.Dialer{}).DialContext,
		now:    time.Now,
		log:    mgr.GetLogger().WithName(agentName),
	})
}

// agent checks the connections from its own pod to the agents on the other nodes.
type agent struct {
	// client lists the agent pods from the cache of the manager, which keeps the last
	// list while the API server does not answer.
	client client.Client
	pod    podIdentity
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	now    func() time.Time
	log    logr.Logger

	windows map[pairKey]*window
	// reported is the list of the last report the API server took, and written the start
	// of the round that wrote it. written is zero while a write is due.
	reported []string
	written  time.Time
}

var (
	_ manager.Runnable               = (*agent)(nil)
	_ manager.LeaderElectionRunnable = (*agent)(nil)
)

// NeedLeaderElection returns false: every agent checks the connections of its own pod.
func (a *agent) NeedLeaderElection() bool { return false }

// Start runs a round every roundInterval until ctx ends. No error of a round ends it.
func (a *agent) Start(ctx context.Context) error {
	ticker := time.NewTicker(roundInterval)
	defer ticker.Stop()
	for {
		if err := a.round(ctx); err != nil && ctx.Err() == nil {
			a.log.Error(err, "the round is incomplete")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// round dials every target once and writes the report when it is due.
func (a *agent) round(ctx context.Context) error {
	now := a.now()
	targets, err := a.targets(ctx)
	if err != nil {
		return err
	}
	a.probe(ctx, targets)
	if ctx.Err() != nil {
		// The manager stops. The dials it cut short say nothing about a target.
		return ctx.Err()
	}

	broken := a.broken(targets)
	// The ticker is a few microseconds early or late. Half a round of tolerance keeps the
	// write in every third round.
	due := now.Sub(a.written) > reportInterval-roundInterval/2
	if !due && slices.Equal(broken, a.reported) {
		return nil
	}
	writeCtx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	if err := writeReport(writeCtx, a.client, a.pod, report{Time: now.UTC().Truncate(time.Second), Broken: broken}); err != nil {
		// The API server may have taken the write and lost the answer, so the next round
		// writes whatever it finds.
		a.written = time.Time{}
		return fmt.Errorf("writing the report: %w", err)
	}
	a.reported, a.written = broken, now
	return nil
}

// targets returns the agent pods on the other nodes that are Ready and have an IP.
func (a *agent) targets(ctx context.Context) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := a.client.List(ctx, &pods, client.InNamespace(a.pod.namespace),
		client.MatchingLabels{labelName: agentName}); err != nil {
		return nil, fmt.Errorf("listing the agent pods: %w", err)
	}
	return slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.Spec.NodeName == a.pod.node || pod.Status.PodIP == "" || readyCondition(&pod) == nil
	}), nil
}

// readyCondition returns the Ready condition of pod, or nil while the pod is not Ready.
func readyCondition(pod *corev1.Pod) *corev1.PodCondition {
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return cond
		}
	}
	return nil
}

func keyOf(pod *corev1.Pod) pairKey {
	return pairKey{uid: pod.UID, ip: pod.Status.PodIP}
}

// probe dials the targets in parallel, records the results, and forgets every pair whose
// target is not among them.
func (a *agent) probe(ctx context.Context, targets []corev1.Pod) {
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i := range targets {
		wg.Go(func() {
			defer utilruntime.HandleCrashWithContext(ctx)
			errs[i] = a.connect(ctx, targets[i].Status.PodIP)
		})
	}
	wg.Wait()

	windows := make(map[pairKey]*window, len(targets))
	for i := range targets {
		key := keyOf(&targets[i])
		w := a.windows[key]
		if w == nil {
			w = &window{}
		}
		windows[key] = w
		switch {
		case reached(errs[i]):
			w.add(false)
		case unreached(errs[i]):
			w.add(true)
		default:
			a.log.Error(errs[i], "the attempt says nothing about the path", "pod", targets[i].Name)
		}
	}
	a.windows = windows
}

// connect opens a TCP connection to the health endpoint of an agent and closes it.
func (a *agent) connect(ctx context.Context, ip string) error {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := a.dial(ctx, "tcp", net.JoinHostPort(ip, agentPort))
	if err != nil {
		return err
	}
	// The connection is up, which is all the attempt asks.
	_ = conn.Close()
	return nil
}

// reached reports whether the result of a dial proves that the target answers. A refused
// connection is an answer too.
func reached(err error) bool {
	return err == nil || errors.Is(err, syscall.ECONNREFUSED)
}

// unreached reports whether the result of a dial proves that the path fails. Any other
// error, EMFILE for example, comes from the agent's own node.
func unreached(err error) bool {
	for _, target := range []error{
		context.DeadlineExceeded, os.ErrDeadlineExceeded, syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// broken returns the sorted names of the targets whose pair is broken. The list is never
// nil, so the report holds [] for a healthy node.
func (a *agent) broken(targets []corev1.Pod) []string {
	names := []string{}
	for i := range targets {
		if a.windows[keyOf(&targets[i])].broken() {
			names = append(names, targets[i].Name)
		}
	}
	slices.Sort(names)
	return names
}
