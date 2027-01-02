---
title: Node Reachability
quadrant: infrastructure
---

# Node Reachability

`node-reachability` is an opt-in addon of the infrastructure stack. It finds a
node that lost part of its pod-to-pod connections and moves the control plane
off it.

Kubernetes does not see such a node. The kubelet reports over a connection of its
own, and it sends every readiness probe from the node the pod runs on. With one
of two uplinks broken, a router that hashes packets over both still delivers half
of the connections, so the node stays `Ready` while requests to its pods and
writes to its Galera member time out.

Two workloads do the work, both from the image of the c5c3-operator:

| Workload | Kind | Task |
| --- | --- | --- |
| `node-reachability-agent-a`, `-b`, `-c` | DaemonSets | Three agents on every node dial the agents on the other nodes and report the ones they cannot reach |
| `node-reachability-controller` | Deployment, two replicas with leader election | Judges the nodes from the reports, cordons an unreachable one, evicts its pods and takes the node back after the repair |

Everything the addon creates inside a namespace is in `node-reachability-system`.

## Install the addon

On a cluster from `hack/deploy-infra.sh`, set the switch:

```bash
WITH_NODE_REACHABILITY=true make deploy-infra
```

The script applies `${OVERLAY_ROOT}/node-reachability` after Step 5 and waits for
the three DaemonSets and the Deployment. On a cluster with fewer than three nodes
it warns that no node will be judged. `INFRA_ONLY=true` and `EXTERNAL_CLUSTER=true`
work as well; an external overlay needs a `node-reachability/` directory, and
`deploy/overlays/metal-stack/` has one.

On any other cluster, apply the base from a kustomization of your own that pins the
image:

```yaml
resources:
  - https://github.com/C5C3/c5c3//deploy/bases/node-reachability?ref=<commit>
images:
  - name: ghcr.io/c5c3/c5c3-operator
    newTag: <version>
```

Without the pin the pods run the tag `latest`. The base needs Kubernetes 1.30 or
newer and no CRD. `deploy/bases/node-reachability/monitoring/` holds the Service and
the ServiceMonitor of the metrics in a kustomization of its own, because the
ServiceMonitor needs the CRDs of the Prometheus Operator.

## What the agents check

Every 10 seconds an agent opens a TCP connection to each agent on another node
whose pod is `Ready`, with a timeout of 2 seconds. The target is port 8081, the
port of the agent's health endpoint.

- An accepted or refused connection counts as reached, because an answer came back.
- A timeout, `EHOSTUNREACH` and `ENETUNREACH` count as failed.
- Any other error says nothing about the path, and the attempt does not count.

An agent calls the pair to a target broken while at least 9 of its last 30 attempts
failed. A pair that loses every packet is broken after 80 to 90 seconds. After a
repair it takes 22 good attempts, 220 seconds, until the pair counts as whole.

Three agents on each of two nodes make nine address pairs between them. A router
that picks the uplink from the two addresses alone treats all connections of a pair
alike, so a single agent per node would often see none of the loss.

An agent writes its report when the list of broken targets changes, and at least
every 30 seconds. The report is a ConfigMap with the name of the agent's pod and the
label `app.kubernetes.io/name: node-reachability-report`:

```bash
kubectl get configmaps -n node-reachability-system \
  -l app.kubernetes.io/name=node-reachability-report \
  -o custom-columns='AGENT:.metadata.name,REPORT:.data.report\.json'
```

The report goes when the pod goes. While the API server does not answer, an agent
keeps dialing its last list of targets and writes again once it can.

A dead node is left to Kubernetes, which marks it `Unknown` within a minute. Its
agents stop being `Ready`, and the others stop dialing them.

## Verdict

The controller judges every `Ready` node every 10 seconds. It counts a node as
reporting while two of its agents have been `Ready` for two minutes and their reports
have changed within the last 60 seconds. The peers of a node are the other reporting
nodes.

| Verdict | When | Effect |
| --- | --- | --- |
| Unreachable | The node has at least two peers, more than half of them report a broken pair to it, and these pairs end at two or more of its agents | The condition turns `True`, and the node is avoided |
| Reachable | The node has at least two peers, two of its agents have been `Ready` for two minutes, and no peer reports a broken pair to it, apart from peers that are unreachable themselves | The condition turns `False`, and an avoided node starts its wait for the return |
| Undecided | Every other case | None |

When node A breaks in a cluster of three, B and C both report pairs to A. A reports
pairs to B and to C, but is one of two peers for each of them, so the verdict names A.
B and C are reachable, because nobody but A reports pairs to them. A repaired node
therefore returns even while another one is broken, and the controller then avoids the
other one. The agents of a single node never get another node avoided, whatever they
report.

## What happens to an unreachable node

The controller sets a condition on the Node, which names up to five of the peers:

```text
$ kubectl get node <node> -o jsonpath='{.status.conditions[?(@.type=="openstack.c5c3.io/PeersUnreachable")].message}'
2 of 2 peers cannot reach this node: worker-b, worker-c
```

The reason is `MajorityOfPeers` while the condition is `True` and `PeersReachable`
while it is `False`. A node that was never unreachable does not have the condition,
and a healthy cluster sees no write to any Node.

If it is the only unreachable node and no other node is avoided, one patch then
avoids it:

| Field | Value | Effect |
| --- | --- | --- |
| `spec.unschedulable` | `true` | The scheduler places no new pod there |
| Label `openstack.c5c3.io/peers-unreachable` | `cordoned`, or `already-cordoned` when the node was unschedulable before | Marks the avoided node, and tells the controller whether to lift the cordon later |
| Label `node.kubernetes.io/exclude-from-external-load-balancers` | `peers-unreachable`; an existing label stays as it is | MetalLB 0.14.3 and newer, and cloud load balancers, send no external traffic to the node |

While the node is unreachable, the controller puts a cordon or an exclusion label
back that somebody removed.

With two or more unreachable nodes the fault is probably between them, a broken
switch for example. The controller then sets the conditions, records the event
`SeveralNodesUnreachable`, avoids no further node and evicts nothing. A node that is
already avoided stays avoided.

### Eviction

In every round that finds the avoided node unreachable, the controller evicts the
pods of ReplicaSets and StatefulSets on it, in all namespaces. These pods stay:

- pods of DaemonSets and Jobs, and pods without a controller;
- finished pods, and pods that are being deleted;
- pods that tolerate `node.kubernetes.io/unschedulable:NoSchedule`, because their
  replacement could start on the same node;
- pods with a node selector on `kubernetes.io/hostname` or a required node affinity that
  names one node, because their replacement could only wait for this node. Rook pins the
  OSDs of a host with the node selector.

The evictions go through the Eviction API, so PodDisruptionBudgets hold. A budget
that refuses one delays that pod, and the next round asks again. For a StatefulSet the
controller also wants every other replica `Ready` and none of them being deleted,
whatever the budget says, and evicts one pod of a set per round. Galera, RabbitMQ, the
OVN databases and OpenBao with three members keep their quorum this way. A set with one
replica keeps its pod on the node. So does a set that is being scaled down, until its
surplus pods are gone.

A pod gets its own grace period, at most 120 seconds.

The replacement of an API pod starts on another node. A database member with a local
volume stays `Pending` until the node returns, as it does after the loss of a node.

### Return

The node comes back once the condition has been `False` for `--return-after`, five
minutes by default. One patch lifts the cordon, unless the label says
`already-cordoned`, and removes the two labels. A link that fails again in that time
starts the wait over, and a change of the leader does not. Evicted API pods stay where
they are.

An undecided verdict changes nothing. A node whose agents cannot run stays avoided
until somebody takes it back.

To change the wait, patch the arguments of the Deployment in your kustomization:

```yaml
patches:
  - target:
      kind: Deployment
      name: node-reachability-controller
    patch: |
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: --return-after=30m
```

## Act by hand

### Keep a node out after the repair

`kubectl cordon` changes nothing on a cordoned node, so the controller would still
lift the cordon. Tell it that the cordon is yours:

```bash
kubectl label node <node> openstack.c5c3.io/peers-unreachable=already-cordoned --overwrite
```

The controller then removes its two labels after the wait and leaves the cordon in
place until you run `kubectl uncordon <node>`.

### Take a node back early

Stop the controller first, or it avoids the node again in its next round:

```bash
kubectl scale deployment/node-reachability-controller -n node-reachability-system --replicas=0
kubectl uncordon <node>
kubectl label node <node> openstack.c5c3.io/peers-unreachable-
kubectl label node <node> node.kubernetes.io/exclude-from-external-load-balancers-
```

Leave out the last command if the label has another value than `peers-unreachable`.
It was there before. After `--replicas=2` the controller judges the node anew and
avoids it if its peers still cannot reach it.

### Delete the addon while a node is avoided

Nothing else returns the node, so run the last three commands above after the
deletion. The condition stays on the Node as well and has no further effect. To
remove it:

```bash
kubectl patch node <node> --subresource=status --type strategic \
  -p '{"status":{"conditions":[{"type":"openstack.c5c3.io/PeersUnreachable","$patch":"delete"}]}}'
```

`EXTERNAL_CLUSTER=true make teardown-infra` clears every node like this when it
removes the stack.

## Rights

The CobaltCore OpenStack operators hold no write on Nodes, and that stays so. Both
commands run under ServiceAccounts of their own. Kubernetes cannot narrow the verb
`patch` on `nodes` to single fields, so two ValidatingAdmissionPolicies do it. Both
deny the request when they cannot be evaluated.

| ServiceAccount | May | Policy |
| --- | --- | --- |
| `node-reachability-agent` | Read the pods and write ConfigMaps of its own namespace | `node-reachability-agent-own-report`: only the ConfigMap with the name of the pod the token is bound to |
| `node-reachability-controller` | Read and patch Nodes, list pods, create evictions and read StatefulSets in the whole cluster; write Events | `node-reachability-controller-node-writes`: of a Node only the cordon, the two labels and the condition `PeersUnreachable` |

An eviction is a right over every pod a budget does not protect. The policy does not
narrow it, because the addon moves the pods of all namespaces.

## Metrics

The leader serves these on port 8080 under `/metrics`:

| Metric | Type | Meaning |
| --- | --- | --- |
| `c5c3_node_reachability_reporting_peers{node}` | Gauge | Peers of the node, for every `Ready` node |
| `c5c3_node_reachability_unreachable_peers{node}` | Gauge | Peers that report a broken pair to the node, for every `Ready` node |
| `c5c3_node_reachability_node_avoided{node}` | Gauge | 1 for the avoided node, 0 for every other |
| `c5c3_node_reachability_evictions_total{result}` | Counter | Evictions by result: `evicted`, `blocked` (a budget refused it) or `error` |

## Events

All events are on the Node. `kubectl describe node <node>` shows them.

| Reason | Type | When |
| --- | --- | --- |
| `PeersUnreachable` | Warning | The condition turned `True` |
| `NodeAvoided` | Warning | The node was cordoned and labelled |
| `SeveralNodesUnreachable` | Warning | The condition turned `True` while another node was unreachable, so nothing more is avoided |
| `NodeReturned` | Normal | The cordon and the labels were removed |

## Alert expressions

The stack ships no PrometheusRule for the addon. These expressions are a start:

| Alert on | Expression |
| --- | --- |
| A node is avoided and needs a repair | `c5c3_node_reachability_node_avoided == 1` |
| Several nodes are unreachable, and the addon holds still | `count(c5c3_node_reachability_unreachable_peers * 2 > c5c3_node_reachability_reporting_peers) > 1` |
| A node gets no verdict, for 15 minutes | `c5c3_node_reachability_reporting_peers < 2` |
| No controller judges, for 15 minutes | `absent(c5c3_node_reachability_node_avoided)` |
| A budget keeps a pod on the avoided node, for 15 minutes | `increase(c5c3_node_reachability_evictions_total{result="blocked"}[5m]) > 0` |

## Cost

- Connections: 0.9 × (nodes − 1) per second and node. That is 1.8 on three nodes and
  44 on fifty.
- API server: three ConfigMap writes per node every 30 seconds.
- Pods: three per node, with requests of 10m CPU and 64Mi memory each, and the two
  replicas of the controller.

## Limits

- A cluster with fewer than three nodes gets no verdict. Two nodes cannot tell which
  side is broken.
- With more uplinks, a single broken one takes fewer connections, and the agents find
  it less often. For a router that hashes over addresses, the calculated chance to
  find one broken uplink in a cluster of three nodes is 99.6 % with two uplinks, 94 %
  with three, 82 % with four and 42 % with eight. A router that hashes over ports as
  well spreads the loss over all pairs, and half of these faults are found within 140
  seconds with two uplinks, 190 with three and 250 with four.
- An overlay network sends all pods of two nodes through one pair of node addresses.
  With a hash over addresses the agents then see the fault only if it hits that pair.
- Loss below 9 of 30 attempts, packets lost for their size, and faults of the host
  network alone stay unnoticed.
- A NetworkPolicy that blocks port 8081 between the agents makes every node
  unreachable, so no node is avoided.
- As with `kubectl drain`, a Deployment without a budget can lose all its pods on the
  node at once, and an evicted pod loses its `emptyDir`.
- When the evicted Galera member was the primary, writes fail until mariadb-operator
  has named a new one.
- An evicted member of the shared OpenBao starts sealed and needs its key shares; see
  [Recover from a target node restart](../../guides/deploy-to-a-target-cluster.md#recover-from-a-target-node-restart).
- The addon judges the cluster it runs on. A
  [target cluster](../target-clusters.md) that runs placed services needs an
  installation of its own.
- The addon repairs no link, moves no guest off a compute node and fails no OVN
  gateway over. One node at a time is avoided.

## Tests

`tests/e2e-chaos/api-uplink-loss/` breaks half of a kind worker's connections under
three-replica APIs and follows the addon to the return of the node; see
[api-uplink-loss](../testing/chaos-e2e-tests.md#api-uplink-loss).
`operators/c5c3/internal/nodereachability/integration_test.go` runs both commands
against an API server with the shipped RBAC and policies.
