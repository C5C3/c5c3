---
title: Brownfield Kolla E2E Tests
quadrant: operator
---

# Brownfield Kolla E2E Tests

The suite `tests/e2e-brownfield-kolla/` runs the whole Keystone migration of
[#1943](https://github.com/C5C3/c5c3/issues/1943) against a Keystone that
Kolla-Ansible deployed. It seeds identity data, runs the preflight, prepares the
deployment and starts a continuous load against the address clients use. It
adopts that Keystone with an External-mode `ControlPlane`, registers a service,
takes both away again and compares the rows. Then it adopts a second time and
goes through all phases: the attach, the switch to Managed, the traffic, the key
rotation, the catalog, the database and the cache. At the end the Kolla-Ansible
Keystone, MariaDB and Memcached are gone or stopped while the load still runs.

No login and no token check may fail from start to end. Writes may fail for at
most 300 seconds, during the database move. Tempest then runs against the same
address. [Migrate a Kolla-Ansible Keystone](../../guides/keystone/migrate-kolla-ansible-keystone.md)
is the guide for the same steps and imports the suite's manifests and controller
scripts.

Every night the suite runs against one Kolla-Ansible controller. On request it
runs against three with a Galera cluster, which
[The three-controller rehearsal](#the-three-controller-rehearsal) describes.

The External-mode suite of
[ControlPlane E2E Test Suites](./controlplane-e2e-tests.md) adopts a Keystone
fixture built from CobaltCore OpenStack's own image. This suite adopts one that
CobaltCore OpenStack did not build: Kolla-Ansible registers two endpoint
interfaces instead of three, authenticates its admin in the `Default` domain,
and puts HAProxy and a VIP in front of Keystone.

## Test bed

Kolla-Ansible 2026.1 deploys Keystone, MariaDB behind ProxySQL, Memcached and
HAProxy into a target container next to the kind cluster on a `self-hosted`
runner.

The target is `brownfield-kolla-host`, a privileged container with systemd as
PID 1 and a Docker daemon of its own, at 198.18.0.10 on the Docker network
`brownfield-kolla` (198.18.0.0/24), which the kind node joins. The VIP is
198.18.0.250, in the half of the subnet Docker never hands out. The container's
`/var/lib/docker` is the volume `brownfield-kolla-docker`, so Kolla's images and
volumes live on it and go with it. The deploy script makes every mount in the container shared, since
`kolla_toolbox` binds `/run` with shared propagation and systemd does not make
`/` shared inside a container. Nothing of the deployment touches the runner's
packages, sysctls, network links or `/etc`, and no step needs sudo.

With `KOLLA_CONTROLLERS=3` there are two more such containers,
`brownfield-kolla-host-2` at 198.18.0.11 and `brownfield-kolla-host-3` at
198.18.0.12, each with a volume of its own. The first one is also the deployment
host and reaches the other two over SSH. Its image then has `openssh-server` too,
and the script creates the key in the first container, which its private half
never leaves. `/etc/kolla/multinode` is the inventory: it names the three
controllers and takes every other group from Kolla-Ansible's own `multinode`.

`globals.yml` enables Keystone, turns off RabbitMQ and Fluentd, and sets
`prechecks_enable_host_ntp_checks: "no"`, since the container runs no time
daemon.

## Pinned inputs

Every input of a deployment is pinned but Kolla's images:

| Input | Pin | Moved by |
| --- | --- | --- |
| Kolla-Ansible | the commit `KOLLA_ANSIBLE_REF` of `hack/ci-kolla-deploy.sh` | Renovate, a digest of `stable/2026.1` |
| Base image of `brownfield-kolla-host` | `BASE_IMAGE` of `hack/ci-kolla-deploy.sh`, `ubuntu:24.04` at a digest | Renovate, a digest of the tag `24.04` alone |
| Ubuntu packages of `brownfield-kolla-host`, Docker among them, and `openssh-server` with three controllers | `APT_SNAPSHOT` of `hack/ci-kolla-deploy.sh`, a snapshot of the archive on `snapshot.ubuntu.com`, passed to `apt-get --snapshot`. It must not be older than the base image's packages, whose exact dependencies an older snapshot cannot satisfy. The base image has no CA bundle, so a throwaway build stage takes one from the current archive to reach the snapshot over HTTPS, and the snapshot's `ca-certificates` replaces it | hand, with a new base image |
| Python packages of the venv | `hack/ci-kolla-constraints.txt`, one `name==version` per package, passed to `pip install --constraint` | hand, with a new Kolla-Ansible commit |
| Ansible collections | `hack/ci-kolla-collections.yml`, one commit per collection in its Git repository, installed with `ansible-galaxy collection install` in place of `kolla-ansible install-deps`, whose version ranges float. No collection comes from `galaxy.ansible.com`. The clones from `github.com` carry the workflow token, and a failed install is tried up to three times | Renovate for the commit of `openstack.kolla`, a digest of `stable/2026.1`; hand for the others, with a new Kolla-Ansible commit |
| Kolla's images | none: `quay.io/openstack.kolla` rebuilds its `2026.1` tags daily and serves no manifest a tag moved away from, and Kolla-Ansible cannot pull by digest. `images.tsv` records the digest of each image a run pulled | nobody |

### Moving the pins

Three entries of `customManagers` in `renovate.json` follow `KOLLA_ANSIBLE_REF`,
the commit of `openstack.kolla` and `BASE_IMAGE`. A package rule groups their
digest updates as `brownfield-kolla`, scheduled before 6am on Monday and never
automerged. A second rule turns off every other update of `ubuntu` in
`hack/ci-kolla-deploy.sh`, since Kolla's 2026.1 images are built on Ubuntu
24.04. No rule follows `APT_SNAPSHOT`, the constraints or the other
collections: they are the resolved set of one Kolla-Ansible commit and one base
image.

A pull request of the group changes a `hack/ci-kolla-*` file, so it runs the
job `e2e-brownfield-kolla`. The job does not gate the pull request, so a
reviewer reads its result and its record before the merge, and the pull request
also carries the pins that move by hand:

- A new `KOLLA_ANSIBLE_REF`: install `kolla-ansible` at the new commit without
  constraints into a venv in the target's image, with the system site packages,
  and write the `name==version` of every package pip installed into
  `hack/ci-kolla-constraints.txt`. Run `kolla-ansible install-deps` once in that
  venv, which needs `galaxy.ansible.com`, and read the version of each collection
  from `ansible-galaxy collection list`. Pin the collection in
  `hack/ci-kolla-collections.yml` at the commit of that version's release tag and
  name the tag in the comment behind it. Keep
  `community.library_inventory_filtering_v1`, which `community.docker` pulls in.
  `git ls-remote <repository> refs/tags/<tag> 'refs/tags/<tag>^{}'` prints the
  commit, on the line that ends in `^{}` if there is one. The tags of
  `ansible.netcommon` and `ansible.utils` start with a `v`.
- A new `BASE_IMAGE`: move `APT_SNAPSHOT` to a snapshot that is not older than
  the packages of the new image, such as the day of the pull request. An older
  snapshot fails the target's image build with `held broken packages`.

## The suite

`hack/ci-kolla-deploy.sh` deploys the target and `hack/ci-kolla-probe.sh reach`
checks that kind and each target reach each other. Then the suite runs with

```bash
chainsaw test --config tests/e2e/chainsaw-config.yaml tests/e2e-brownfield-kolla/
```

The Test `brownfield-kolla` runs in the namespace `brownfield-kolla`, which
Chainsaw creates and deletes. Its scripts read `KOLLA_WORK` (default
`${RUNNER_TEMP:-/tmp}/brownfield-kolla`), the directory that holds
`target.env` with the number of controllers, and `KOLLA_OUT`, which must be an absolute path because Chainsaw
runs a script in the suite directory. No script prints a password, a secret or
a token.

The steps `seed` to `readopt` are phase 1 with its way back, and `attach` to
`remove` the later phases. The number is the order in which they run. The table
describes one controller, and
[Differences to one controller](#differences-to-one-controller) lists what changes
with three:

| # | Step | What it does | Waits |
| --- | --- | --- | --- |
| 1 | `seed` | Reads `KOLLA_VIP` and `KOLLA_ADMIN_PASSWORD` from `target.env` as data and fails when the file is missing, holds no password, or names a VIP other than 198.18.0.250. Generates three values with `openssl rand -hex 16` and creates the Secrets `kolla-seed` and `kolla-admin-password` from mode-600 files. Runs the Job `kolla-seed` (`00-seed-job.yaml`), then the Job `kolla-inventory` (`06-inventory-job.yaml`) into `inventory-before.txt` | each Job, 300 s |
| 2 | `prepare` | Runs `hack/ci-kolla-migrate.sh preflight` and `prepare`, everything that restarts a container of Kolla-Ansible. Lists the EC2 credential into `ec2-before.txt` and creates the Secrets `kolla-keystone-db` and `kolla-move-admin` | the Job, 300 s |
| 3 | `load-start` | Creates the ConfigMap `brownfield-load` from `load.py` and starts the pod `brownfield-load` (`01-load-pod.yaml`) with `--write-stream`. Fails with the pod log when the pod ends first | `READY` of the four streams, 120 s |
| 4 | `adopt` | Applies the `ControlPlane` `controlplane-kolla` (`02-controlplane-kolla.yaml`). Asserts `InfrastructureReady`, `DBCredentialsReady`, `AdminPasswordReady` and `KeystoneReady` with reason `ExternallyManaged`; no MariaDB, Memcached, Keystone, Horizon or Deployment in the namespace; `KORCReady` with reason `ApplicationCredentialMinted` and `CatalogReady` with reason `CatalogImported`. Then five catalog imports, four of them resolved with an id: the identity Service, the Region `RegionOne` and the `public` and `internal` Endpoints. The `admin` Endpoint import stays unresolved, since Kolla-Ansible registers no `admin` endpoint. The Job `kolla-openstack-verify` (`03-openstack-verify-job.yaml`) lists the catalog with `k-orc-clouds-yaml` and must print the identity service | `Ready=True`, 900 s; the imports, 120 s; the Job, 300 s |
| 5 | `register` | Applies the `KeystoneService` `nova` (`04-keystoneservice-nova.yaml`): a `compute` row with two endpoints and the account `nova` with the role `service`. The Job `nova-verify` (`05-nova-verify-job.yaml`) authenticates with the Secret `nova-credentials` and must show the `compute` service | `Ready=True`, 600 s; the Secret's password, 120 s; the Job, 300 s |
| 6 | `exit` | Deletes the `KeystoneService`, then the `ControlPlane`. The registration's rows leave Keystone through the admin credential, so the `KeystoneService` goes while the `ControlPlane` still holds it. Writes `inventory-exit.txt` and fails when it differs from `inventory-before.txt` | each object gone, 300 s; the Job, 300 s |
| 7 | `readopt` | Repeats `adopt` with the same assertions | as `adopt` |
| 8 | `attach` | Runs `hack/ci-kolla-migrate.sh export-keys` and creates the Secret `kolla-fernet-keys`, which must hold three keys. Applies `07-controlplane-kolla-attach.yaml` with the database at 198.18.0.10:3306 and the cache at 198.18.0.10:11211 | `AdoptionReady=True/AttachValidated`, 600 s |
| 9 | `takeover` | Merges the preflight's `controlplane-fragment.yaml` into `08-controlplane-kolla-managed.yaml` with `kubectl patch --local` and applies the result. Asserts `BootstrapReady` with reason `BootstrapSkipped` and the key rotation `Paused` on the Keystone child. Issues a token at the Kolla-Ansible Keystone and validates it at the child's Service, and the reverse | `Ready=True` at the new generation, 900 s; `AdoptionReady` with reason `KeyRotationPaused` and `CatalogReady` with reason `CatalogImported`, 300 s each; the five imports with their former ids, 60 s |
| 10 | `traffic` | Creates the Service `keystone-nodeport` (`10-keystone-nodeport.yaml`) and runs `hack/ci-kolla-migrate.sh traffic`. Then it runs `traffic-back`, the way back of the guide, and `traffic` again, all under the load | a ready endpoint, 120 s; the script's own waits |
| 11 | `release` | Patches the ControlPlane with `11-release.yaml` while the Kolla-Ansible Keystone still runs, so the operator's stop check has to name 198.18.0.10:5000 first. Then runs `hack/ci-kolla-migrate.sh stop-keystone`. At the end `admin` gets a token at the VIP with the password Kolla-Ansible set | the message `still accepts connections`, 300 s; `198.18.0.10:5000: accepts connections` in the log of the Job `controlplane-kolla-keystone-stop-check`, 120 s; `status.adoption.existingKeystoneStoppedAt`, 300 s; the two rotation CronJobs, 120 s; `AdoptionReady=True/KeyRotationReleased`, 600 s; `status.adoption.adminPasswordInOpenBao`, 300 s |
| 12 | `catalog` | Patches with `12-catalog.yaml`. The managed identity service and its two endpoints must carry the ids of `inventory-before.txt`, and `status.catalog.imports` must be empty | `CatalogReady=True/CatalogRegistered`, 600 s; `AdoptionReady` at the new generation, 300 s |
| 13 | `database-move` | Patches with `13-database-move.yaml` (`Replication`, `cutover: Hold`, one replica, 512 MiB), onboards the database tenant in OpenBao, then patches with `14-database-cutover.yaml`. Compares both databases with `CHECKSUM TABLE` into `dbcompare.tsv` and fails on a table whose checksums differ | `InfrastructureReady`, 600 s; the MariaDB, 120 s; `ReadyForCutover`, 900 s; `Completed`, 1200 s |
| 14 | `cache-move` | Patches with `15-cache-move.yaml`. The ControlPlane creates `kolla-memcached` with TLS, so `status.cacheTLS` must report `Enforced` and no `kolla-memcached-bridge` may exist | `AdoptionReady` at the last generation, 300 s; `Ready=True` at the new one, 900 s; the child on `kolla-memcached`, 300 s; `CacheTLSReady`, 120 s; `status.cacheTLS.enabled` of the child, 120 s |
| 15 | `remove` | Runs `hack/ci-kolla-migrate.sh remove`, then requires an `ok` record of each stream that is newer than the removal | 60 s of load |
| 16 | `load-verify` | Creates `/tmp/load.stop` in the load pod, writes the pod log to `load.log` and runs `load.py evaluate` with `--write-window-max 300`. Fails when the evaluation fails, or when an acknowledged write is no row of `application_credential` in the managed MariaDB. The second check runs also after a failed evaluation | `DONE`, 60 s |
| 17 | `verify` | Fails when a row of `inventory-before.txt` is missing in `inventory-migrated.txt`, or when `ec2-after.txt` lacks the EC2 credential. Runs `hack/ci-kolla-migrate.sh persist`, then Tempest's `tempest.api.identity` against `http://198.18.0.250:5000/v3` through `hack/ci-run-tempest.sh`. Ends with a search of `KOLLA_OUT` for the passwords, the secrets and the Fernet keys of the run | each Job, 300 s |
| 18 | `teardown` | Deletes the `ControlPlane`, then the Service `keystone-nodeport`, through which K-ORC still reaches Keystone when it revokes its credential | 600 s; 120 s |

Chainsaw stops a script after 30 minutes. The waits of one script add up to
1740 s at most, so a wait that expires reports its own `ERROR:` line. The step
`database-move` has three scripts for that reason. The second one acts only with
three controllers.

The `catch` of the Test writes the pod log to `load.log` when a step fails, so a
red run keeps the load's records. Before `load-start` there is no log, and the
`catch` only prints a warning. The steps of the migration append their seconds to
`migration.tsv`. The scripts source their
helpers from `lib.sh` in the suite directory.

### Inventory

The Job `kolla-inventory` logs in as Kolla-Ansible's `admin` with its password
and lists every service, endpoint, region, user, project, domain and role of
the Keystone, and the application credentials of `admin`, one row per line with
the ids the client prints. The suite runs it three times and writes the rows,
sorted, into `KOLLA_OUT`:

| File | Written by | Must |
| --- | --- | --- |
| `inventory-before.txt` | `seed` | hold at least one row |
| `inventory-exit.txt` | `exit` | equal `inventory-before.txt` |
| `inventory-migrated.txt` | `verify` | hold every row of `inventory-before.txt` |

Equal files after `exit` show that the registration took its rows back out, that
the deletion of the `ControlPlane` left the identity rows it imported in place,
that the application credential it minted for `admin` is gone, and that `admin`
still gets a token with its password. On a difference the step prints the rows
that differ, `<` for before and `>` for after.

The migration adds rows, such as the application credential of `admin`, and
`verify` lists them in `inventory-added.txt`. A row that is missing fails the step.

The Job `kolla-ec2-read` (`09-ec2-read-job.yaml`) lists the EC2 credentials of
`brownfield-user` with a hash of each secret, into `ec2-before.txt` before the
migration and `ec2-after.txt` after it. Equal rows show that the managed Keystone
decrypts what the Kolla-Ansible Keystone encrypted.

### Database comparison

After the cutover, `database-move` reads `CHECKSUM TABLE` of every table of
`keystone` in the Kolla-Ansible MariaDB, whose account can no longer write, and in
the managed MariaDB. It writes one row `<table><TAB><source><TAB><target>` per
table to `dbcompare.tsv`. The tables `application_credential` and
`application_credential_role` are left out, because the load's writes go on in
the managed MariaDB alone; `load-verify` checks those by the acknowledged names.

### Seeded data

The Job `kolla-seed` runs on `ghcr.io/c5c3/tempest:2026.1` against
`http://198.18.0.250:5000/v3`. Every password and the application credential's
secret reach it through `secretKeyRef`. It creates the kinds #1946 lists for its
fixture, and `verify` reads them back after the migration:

| Kind | Created as | Object |
| --- | --- | --- |
| Domain | `admin` | `brownfield` |
| Project | `admin` | `brownfield-app` in `brownfield` |
| Users | `admin` | `brownfield-user` and `brownfield-trustee` in `brownfield` |
| Group | `admin` | `brownfield-group` in `brownfield`, with `brownfield-user` as member |
| Role assignments | `admin` | `member` for `brownfield-user` and `reader` for `brownfield-group` on `brownfield-app` |
| EC2 credential | `brownfield-user` | one, on `brownfield-app` |
| Application credential | `brownfield-user` | `brownfield-load`, with the secret of `kolla-seed` |
| Trust | `brownfield-user` | to `brownfield-trustee`, role `member` on `brownfield-app` |

The trust names its users, project and role by id, which the Job reads as
`admin` first: a `member` may not look them up by name. The Job ends by reading
each kind back and exits 1, naming the kind, when one is missing.

### The load

`load.py run` runs in the pod `brownfield-load` on the Tempest image, with the
standard library only. It runs three streams, one thread each, one request per
second with a 15 s timeout, until `/tmp/load.stop` exists, and a fourth with
`--write-stream`, which the suite sets:

| Stream | Request | Ok when |
| --- | --- | --- |
| `password` | `POST /auth/tokens` with the password of `brownfield-user`, scoped to `brownfield-app` (op `login`) | 201 with `X-Subject-Token` |
| `appcred` | `POST /auth/tokens` with the application credential `brownfield-load` by name, with the user and its domain (op `login`) | 201 with `X-Subject-Token` |
| `validate` | `GET /auth/tokens` with one token as `X-Auth-Token` and `X-Subject-Token` (op `validate`) | 200 |
| `write`, only with `--write-stream` | `POST /users/{user_id}/application_credentials` with the name `load-write-<epoch the run started>-<n>` (op `create`) | 201 |

Before its first validation the `validate` stream issues that one token with the
password (op `issue`) and validates it for the rest of the run, so it checks a
token issued before the adoption. Kolla-Ansible's token lifetime of 86400 s
outlasts the job. The password and the secret come from `LOAD_PASSWORD` and
`LOAD_APP_CREDENTIAL_SECRET`; without either, `run` exits 2 before any request.

The `write` stream measures how long Keystone refuses writes during the database
move. The database move of the External Keystone suite (Block 12 in
[ControlPlane E2E Tests](./controlplane-e2e-tests.md)) runs it as well. Before its
first create, and again after a create answered 401, the stream
issues a token with the password (op `issue`) and takes the user id from the
token's body. `n` counts every attempt, so each create asks for a new name. The
ok record of a create carries that name in `msg`; the secret of the new
credential in the answer is never read.

Each request writes one JSON line, the record format of the chaos workload
(`tests/e2e-chaos/lib/workload.py`):

```json
{"t": 1765432100.123, "s": "appcred", "op": "login", "ok": true, "code": 201, "ms": 48, "msg": ""}
```

`msg` holds at most 200 characters, and the program replaces the password, the
secret and every token it got with `***` in it. A stream prints
`READY <stream>` after its first ok `login`, `validate` or `create` record, and
`run` prints `DONE` once the stop file exists and every stream has ended. A
request that fails is a record and never ends the run: an HTTP error records
its status as `code`, and a connection error, a timeout or a broken answer
records `code: null` with the exception's text. An exception of any other class
ends the run with its traceback and exit 1.

`load.py evaluate --log <file> [--summary <file>]` prints
`stream <s>: <ok> ok, <failed> failed` per stream and writes the same counts as
`<stream><TAB><ok><TAB><failed>` rows to the summary. It exits 0 when each stream
has at least one ok record, no record has `ok: false`, and the log holds `DONE`.
Otherwise it exits 1 with one `FAIL:` line per violation
(`stream <s>: <n> failed record(s)`, `stream <s>: no record`,
`the load printed no DONE`), followed by the first ten failed records as
`offending:` lines. It exits 2 when it cannot read the log, when the log is
empty, or when a line that starts with `{` is no load record. The start step
waits for `READY`, so no request has a warm-up exemption.

A log with a `write` record, or the option `--write-window-max <seconds>`, adds
the line and the summary row of the `write` stream and the line
`write refusal window: <s> s (<n> failed)`. The window runs from the start of
the first failed `write` record to the end of the last, and is 0 without one.
Without the option, a failed `write` record fails the run like any other. With
it, the log must hold a `write` record and the window must not exceed the bound;
failed `write` records inside it pass and are no `offending:` lines. A bound
below 0 exits 2, and so does a `write` record without a number in `t` and `ms`
or a string in `msg`. `--acknowledged <file>` writes the name of every ok
create, one per line, even when the evaluation fails. This suite passes
`--write-window-max 300`, writes the names to `acknowledged.txt` and appends the
measured window to `migration.tsv` as the row `write-window`.

Three options judge a load that ran through a planned interruption. The suite
passes them when `KOLLA_OUT` holds an `interruptions.tsv`:

| Option | Effect |
| --- | --- |
| `--interruptions <file>` | Reads one interruption per line, `<name><TAB><start><TAB><end>` in Unix seconds. A failed record belongs to an interruption when the time from its start to its end touches the interval. It is then no violation by itself and stays out of the write refusal window |
| `--outage-max <seconds>` | Bounds the longest outage of each stream in each interruption. An outage is a run of failed records of one stream with no ok record between them, from the start of the first to the end of the last. A longer one prints `FAIL: interruption <name>: stream <s>: outage of <x> s exceeds <max> s` |
| `--outage-summary <file>` | Writes `<interruption><TAB><stream><TAB><failed><TAB><longest outage>`, one row for each of the four streams. The suite writes `outages.tsv` |

With them, `evaluate` also prints
`interruption <name>: stream <s>: <n> failed, longest outage <x> s`. It exits 2
when only one of the first two options is there, when `--outage-summary` comes
without them, and when it cannot read the interruptions. Every other failed
record counts as without the options.

`tests/unit/ci/brownfield_kolla_load.bats` runs both commands against a stub
Keystone on 127.0.0.1, and `tests/unit/ci/brownfield_kolla_suite.bats` checks
the suite's manifests.

## The job

The job `e2e-brownfield-kolla` of `ci.yaml` runs the suite every night, on a
pull request that changes a file of the class `tests_brownfield_kolla`, and
under `ci:full`; [e2e-brownfield-kolla](../ci-cd/ci-workflow.md#e2e-brownfield-kolla)
lists its steps. It creates the kind cluster, audits the runner, deploys K-ORC,
the ControlPlane operators and Kolla-Ansible, probes reachability and runs the
suite. Whatever the suite returns, the job then sweeps the test bed, audits the
runner again and writes the record. The job may take 120 minutes. With one
controller it continues on an error, so a red run does not fail the pull request,
and a reviewer reads its result before the merge. A dispatched rehearsal deploys
three controllers and fails its run when it is red.

The job uploads two artifacts, each kept for 14 days:

| Artifact | Content |
| --- | --- |
| `e2e-brownfield-kolla-record` | The directory `KOLLA_OUT`: `record.md` and the files it reads, `migration.tsv` and `dbcompare.tsv` among them, with three controllers also `interruptions.tsv` and `outages.tsv`; `load.log` with every record of the load; `acknowledged.txt`; the four `inventory-*.txt` files; `ec2-before.txt` and `ec2-after.txt`; `preflight/` with the bundle and the report of the preflight; `tempest/` with Tempest's results |
| `e2e-brownfield-kolla-junit-report` | Chainsaw's JUnit report from `_output/reports/` |

`record.md` also goes into the step summary of the job. `target.env`, the
database credentials and the Fernet keys stay in `KOLLA_WORK` under
`RUNNER_TEMP` and never reach an artifact. The preflight redacts what it
collects. `verify` deletes the rendered `tempest.conf`, which holds the admin
password, and the upload leaves the file out in case the runner killed the step.

### A red night

On a scheduled run, the job `report-nightly-brownfield-kolla` reads the job from
the run's job listing and files a red one on the issue
`Nightly brownfield Kolla leg is red`, with `record.md` as the body and a link
to the run ([report-nightly-brownfield-kolla](../ci-cd/ci-workflow.md#report-nightly-brownfield-kolla)).
A skipped job files nothing there: it skips only when the image build failed,
and the chaos report files that night. Read a red night in this order:

1. The failed step of the job. A failed `Deploy Kolla-Ansible` shows the phase
   that failed in the Timings section of the record, and a failed
   `Probe reachability` the direction that failed in its Reachability section.
   A failed `Secure disk space` prints the free disk it found in the job log.
2. A failed `Run the suite`: the JUnit report names the step of the suite, and
   the last row of the Migration section is the last step of the migration that
   completed, or `write-window` once `load-verify` judged the load. The step's
   log ends with an `ERROR:` line that names the wait or the comparison
   that failed. A wait on a condition of the `ControlPlane` prints all conditions
   before it.
   - `prepare`: `preflight/report/report.json` holds each finding of the
     preflight. A `stop` ends the step with exit 1.
   - `database-move`: the line `status.adoption.databaseMove:` in the job log
     shows how far the move came, with the time of the freeze and of the switch.
     A comparison that failed prints the tables whose checksums differ.
   - `load-verify`: the Load section counts the failed records per stream, and
     `load.log` holds every record. The `t` field of a record is a Unix time,
     which places the failure against the steps of the job log. This prints the
     `FAIL:` lines and the first ten failed records again:

     ```bash
     python3 tests/e2e-brownfield-kolla/load.py evaluate --log load.log \
       --write-window-max 300
     ```

   - `exit` and `verify`: the step prints the rows that differ, and the
     `inventory-*.txt` files hold all of them. `tempest/` has the results of
     Tempest.
3. A failed `Audit the runner`: the Residue section lists what the sweep left.
   The next kind cluster on that runner sweeps it again.
4. A change in Kolla's images: `images.tsv` lists the digest of each image the
   night pulled. A digest that differs from the last green night's record
   points at a new upstream build of a floating tag.

## The three-controller rehearsal

The rehearsal runs the same suite against three controllers, with MariaDB as a
Galera cluster of three nodes, and a VIP that moves between them. Nothing starts
it by itself: no schedule, label or changed path. Start it before you merge a
change to the database move or to the scripts of the guide:

```bash
gh workflow run ci.yaml --ref <branch> -f distribution=kolla-rehearsal
```

The dispatch builds the images of the branch and runs the job
`e2e-brownfield-kolla` alone. A red job turns the run red. The job needs 35 GiB of
free disk instead of 20, since each controller stores Kolla's images in its own
volume.

On a Docker host with the devstack of the guide, `make kolla-rehearsal` runs the
deployment, the probe and the suite against the operators of that cluster. It
stops before the deployment when no cluster answers or when the CRD
`controlplanes.c5c3.io` is missing. It writes `record.md` after a red suite too,
and its error names the exit code of the suite. The test bed stays afterwards, and
`hack/ci-kolla-sweep.sh` removes it.

### Differences to one controller

| Part | With three controllers |
| --- | --- |
| Manifests | `07`, `08`, `11` and `13` come from `tests/e2e-brownfield-kolla/three-controllers/`. The database is the listener at 198.18.0.250:3307, the cache and the stop check name all three controllers, and `source.nodes` lists each MariaDB node. The managed MariaDB gets three replicas |
| `prepare` | Starts the load before the `reconfigure` and installs the listener `kolla/mariadb-move.cfg`. `load-start` then finds the four `READY` lines |
| `attach` | Exports the Fernet keys of every controller, once more when they differ, and fails when the second copies differ too |
| `takeover` | Checks the tokens between the managed Keystone and each controller, in both directions |
| `traffic` | Moves the traffic on every controller. The new sessions are the sum over all three |
| `release` | Waits until the log of the stop check names every controller |
| `database-move` | Runs its second script, the failure of a MariaDB node below |
| `load-verify` | Passes `interruptions.tsv` to `load.py evaluate` with `--outage-max 30` |

### The two interruptions

`hack/ci-kolla-migrate.sh` writes both into `interruptions.tsv`. Each one starts
right before the command that causes it and ends once five token requests at the
VIP in a row succeeded, one second apart:

- `rolling-restart` is the `reconfigure` of `prepare`, which restarts HAProxy,
  ProxySQL and MariaDB on every controller.
- `writer-failover` kills MariaDB on the controller the listener leads to, while
  the managed MariaDB replicates from it. HAProxy then sends the connections of
  Keystone and of the replication to the next node.

In these two a stream may fail for 30 seconds in a row at most. Everywhere else no
login and no token check may fail, as with one controller. A longer outage is a
finding about the migration, so take it to the author of the change with its
record and leave the bound as it is.

The second script of `database-move` reads the name of the first application
credential that the load created after the failover. It waits up to 180 s until
the managed MariaDB holds that row, which shows that the replication follows the
new node. Then it starts the MariaDB it killed and waits up to 300 s until the
node is `Synced`. The listener must still lead to the other node. Up to 600 s
later, a channel check from after the failover must have succeeded, and
`DatabaseMoveReady` must report `ReadyForCutover` before the cutover starts.

### The record of a rehearsal

The artifact `e2e-brownfield-kolla-record` has the same layout as that of a night.
These entries exist only with three controllers, or read differently:

| Section of `record.md` | Entry |
| --- | --- |
| Interruptions | The failed requests and the longest outage of each stream in each of the two interruptions |
| Migration | `listener-failover`, the seconds from the kill until another node answered at the listener, and `replication-gap`, the seconds from the kill until the managed MariaDB held a write from after it |
| Reachability | Twelve rows instead of six |
| Images and volumes, Memory | One row per volume and container of each controller, as `<target>/<name>`. The images are those of the first controller |

## Scripts

The five scripts `hack/ci-kolla-*.sh` source `hack/ci-kolla-common.sh`, which
holds the names of the test bed's Docker objects, the label
`cobaltcore.brownfield-kolla=true` every one of them carries, the defaults of
`KOLLA_WORK` and `KIND_CLUSTER`, the names and addresses of the one or three
targets, the functions that run a command, Docker or `kolla-ansible` in a target,
and the prefix `KOLLA_HOST_ROOT` the tests put in
front of every host path. The scripts write into `KOLLA_OUT`. They exit 0 when
done, 1 on a failure and 2 on a usage error. Each failure prints an `::error::`
annotation, or `ERROR:` in the script the suite calls; the record script never
exits 1.
Their tests live under `tests/unit/hack/ci_kolla_*.bats` and fake Docker and
kubectl; in the tests of the deploy and the sweep, a call to sudo, `ip`, `sysctl`
or `apt-get` fails the test.

### hack/ci-kolla-deploy.sh

`hack/ci-kolla-deploy.sh` takes no argument. It builds and starts the targets,
installs Kolla-Ansible and its collections into a venv inside the first one from
the pins above, and runs `kolla-ansible prechecks --use-test-images`, `pull`, `deploy` and
`post-deploy` with the venv's `bin` first on `PATH`. It never runs
`bootstrap-servers`, which would reconfigure Docker and edit `/etc/hosts`.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_CONTROLLERS` | `1` | Controllers to deploy, `1` or `3`. Any other value exits 2 before the first Docker call |
| `KOLLA_OUT` | `_output/brownfield-kolla` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Working directory (mode 700), never uploaded. Holds `target.env` (mode 600) with the VIP, the admin password and the number of controllers for the other scripts and the suite |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster whose node joins `brownfield-kolla` |
| `GITHUB_TOKEN` | empty | Authenticates the clones of the collections from `github.com`. Empty leaves them anonymous, which GitHub does not reliably serve to the git of the target |

Exit 0 means deployed. A failed phase records `failed` in `timings.tsv`, and the
script exits 1. The admin password is masked in the log, never on a command line
and never in `KOLLA_OUT`.

### hack/ci-kolla-sweep.sh

`hack/ci-kolla-sweep.sh [--audit]` removes what the test bed left on the runner and
reads no state from the job that left it. It runs in this order and skips a step
with nothing to remove:

1. Containers attached to a network labelled `cobaltcore.brownfield-kolla=true`
   without the label (the kind node) are disconnected, then the labelled
   containers, volumes and networks are removed, then the image
   `cobaltcore/brownfield-kolla-host:local`. Kolla's containers, volumes and images
   live in the target's Docker, on the labelled volume, and go with it.
2. `/tmp/brownfield-kolla` and `KOLLA_WORK`.

Docker is the runner user's own daemon, so the sweep needs no sudo. It does not
call `kolla-ansible destroy`: removing the target takes everything Kolla-Ansible
made with it. With `--audit` it changes nothing and prints
`residue: <kind> <name>` per leftover, then `audit: no residue` or
`audit: <n> residue`, and exits 1 on a residue.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Working directory of the deploy script, removed in step 2 |
| `KOLLA_OUT` | (empty) | When set, appends `sweep` to `timings.tsv` and `after-sweep` to `disk.tsv` |
| `KOLLA_AUDIT_FILE` | (empty) | File the audit also writes its output to |

Exit 1 also covers a `docker` that cannot list what is there, since an empty list
would read as a runner with nothing left. Exit 2 covers a missing `docker`.

Every e2e job runs the sweep once before it creates its kind cluster, through
`hack/ci-create-kind-cluster.sh`, with `KOLLA_OUT` and `KOLLA_AUDIT_FILE`
unset. A run of `e2e-brownfield-kolla` that the runner lost leaves its target
behind, and the next e2e job on that runner removes it (see
[create-kind-cluster](../ci-cd/ci-workflow.md#composite-action-create-kind-cluster)).

### hack/ci-kolla-probe.sh

`hack/ci-kolla-probe.sh reach` reads `KOLLA_WORK/target.env` as data. Each check
runs one embedded Python program in the pod `kolla-probe` or in `kolla_toolbox`,
which takes the admin password from its environment. The pods, the Secret and
the NodePort Service `kolla-http` live in the namespace `kolla-probe`. Any other
probe name exits 2.

`reach` writes six rows to `reach.tsv`. From the pod: Keystone's `/v3` on the VIP
(`keystone-version`), a password login of `admin` (`keystone-token`), the server
greeting of ProxySQL on the VIP (`proxysql`) and of MariaDB on the API address
(`mariadb`), and Memcached's `version` (`memcached`). From `kolla_toolbox`: the
NodePort Service at the kind node's address on `brownfield-kolla` (`nodeport`).
The target reaches kind through a NodePort only, so no row reads a ClusterIP. The
probe fails on any row that is not `ok`.

With three controllers it writes twelve rows: `mariadb` and `memcached` for the
address of each controller, and `nodeport` from each target. The direction column
of those three rows holds the name of the target.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/brownfield-kolla` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Directory that holds `target.env` |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster |
| `WAIT_TIMEOUT` | `180s` | Wait for the probe pods |

### hack/ci-kolla-migrate.sh

`hack/ci-kolla-migrate.sh <subcommand>` runs the Kolla-Ansible side of the
migration in the target. The suite calls it and makes no Docker call of its own.
The commands an operator runs on a controller are the files of
`tests/e2e-brownfield-kolla/kolla/`, which the
[guide](../../guides/keystone/migrate-kolla-ansible-keystone.md) shows. The script
copies them to `/opt/brownfield-kolla/kolla` in the target and runs them there.

| Subcommand | Called by | What it does |
| --- | --- | --- |
| `preflight` | `prepare` | Runs `kolla/preflight.sh` in the target, copies the bundle to `KOLLA_OUT/preflight/bundle` and runs `keystone-preflight.py report --release 2026.1` into `KOLLA_OUT/preflight/report`. Returns the exit code of `report` |
| `prepare` | `prepare` | Installs `kolla/galera.cnf`, sets `haproxy_socket_level_admin`, runs `kolla/haproxy-override.sh` and `kolla-ansible reconfigure --tags mariadb,loadbalancer`. Fails when the rendered `keystone.cfg` differs from the override, when HAProxy's socket does not answer or when an option of MariaDB is not `ON`. Creates the account `c5c3_move` with `kolla/move-account.sh` and writes the credentials of both database accounts to `KOLLA_WORK`. Rotates the Fernet keys once when there are fewer than three |
| `export-keys` | `attach` | Runs `kolla/export-keys.sh`, which stops the rotation first, and brings the keys to `KOLLA_WORK/fernet-keys` |
| `traffic` | `traffic` | Waits 60 s at most until the target reaches the NodePort, runs `kolla/traffic-move.sh`, then watches HAProxy for 30 s: `cobaltcore` must take new sessions and no other server may |
| `traffic-back` | `traffic` | Runs `kolla/traffic-move.sh back`, then watches HAProxy for 30 s: the Kolla-Ansible servers must take new sessions and `cobaltcore` may not |
| `stop-keystone` | `release` | Runs `kolla/stop-keystone.sh` |
| `remove` | `remove` | Runs `kolla/remove-keystone.sh` and `kolla/stop-backing-services.sh`, then checks the containers and volumes that are left |
| `fail-writer` | `database-move` | Kills MariaDB on the controller the listener leads to and waits up to 60 s until another node of the cluster answers there. Writes the seconds to `migration.tsv` as `listener-failover`. Exits 2 with one controller |
| `restore-writer` | `database-move` | Starts that MariaDB again and waits up to 300 s until it is `Synced`. Fails when the listener leads back to it. Exits 2 with one controller |
| `persist` | `verify` | Runs `kolla/haproxy-persist.sh`, takes `haproxy_socket_level_admin` out of `globals.yml` and runs `kolla-ansible reconfigure --tags loadbalancer`. Requests a token at the VIP for up to 120 s, since the run restarts HAProxy, and fails when the target still has a container whose name starts with `keystone` |

A deployment that never rotated its Fernet keys has two of them, and one that
rotated has three, the most the import takes. `prepare` rotates the fresh
deployment once, so every night imports the full set.

With three controllers, each subcommand runs the operator's commands on every one
of them. `prepare` also requires the same keys in the container `keystone` of each
controller after the rotation, and a listener that leads to a node of the Galera
cluster. `export-keys` exports a second time when the three copies differ, and
fails when those differ too. `stop-keystone` and `remove` refuse to start while a
controller still runs `keystone_fernet`, and `remove` also when the keys on a
controller are no longer the exported ones. `persist` takes `mariadb-move.cfg`
away again. `prepare` and `fail-writer` append their interruption to
`interruptions.tsv`.

It exits 0 when done, 1 when an action failed, and 2 on a usage or input error.
Each failure is one line `ERROR: <message>` on stderr. It prints no password and
no key: passwords reach the target through the environment, and every file with a
secret has mode 600 in a directory of mode 700. It reads `KOLLA_VIP`,
`KOLLA_ADMIN_PASSWORD` and `KOLLA_CONTROLLERS` from `KOLLA_WORK/target.env` as
data.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/brownfield-kolla` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Working directory that holds `target.env`; takes the credentials and the keys |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster whose node serves the NodePort |

### hack/ci-kolla-record.sh

`hack/ci-kolla-record.sh` takes no argument and writes `KOLLA_OUT/record.md` from
the files below, with the headings Environment, Timings, Disk, Images and
volumes, Memory, Reachability, Load, Interruptions, Migration, Database comparison
and Residue. Load renders `load.tsv` as a table `Stream | ok | failed`,
Interruptions renders `outages.tsv`, Migration `migration.tsv` as `Step | Seconds`, Database comparison `dbcompare.tsv` as
`Table | Source | Target`, and Residue renders `audit-final.txt`. A missing
file renders as `not measured`, and the script exits 0 with whatever it finds, so
a red run still uploads a record. Its one variable is `KOLLA_OUT`, with the same
default as above.

| File | Written by | Content |
| --- | --- | --- |
| `env.txt` | deploy | `key=value` facts: runner, OS, kernel, Kolla-Ansible commit, base image, archive snapshot, Docker and Python versions of the target; a fact whose command fails reads `unknown` |
| `timings.tsv` | deploy, sweep, the job | `<phase><TAB><seconds>`, or `failed`, per phase, a `sweep` row per sweep, and the `suite` row of the job's suite step |
| `disk.tsv` | deploy, sweep | `<point><TAB><used KiB><TAB><free KiB>` at `start`, `after-pull`, `after-deploy` and `after-sweep` |
| `images.tsv`, `volumes.tsv` | deploy | Kolla's images with digest and size, and its volumes with size |
| `memory.tsv`, `containers.txt` | deploy | `docker stats` per Kolla container, and their names |
| `audit-final.txt` | sweep `--audit` | the audit after the last sweep |
| `reach.tsv` | probe `reach` | `<direction><TAB><target><TAB><address><TAB><ok or fail><TAB><detail>`, six rows, or twelve with three controllers |
| `load.tsv` | `load.py evaluate` of the suite | `<stream><TAB><ok><TAB><failed>` per stream of the load |
| `interruptions.tsv` | migrate `prepare` and `fail-writer`, with three controllers | `<name><TAB><start><TAB><end>` in Unix seconds, for `load.py evaluate`. The deploy script removes the file of an earlier run |
| `outages.tsv` | `load.py evaluate` of the suite, with three controllers | `<interruption><TAB><stream><TAB><failed><TAB><longest outage>` |
| `migration.tsv` | the suite, migrate `fail-writer` | `<step><TAB><seconds>` per step of the migration, and the row `write-window` with the seconds in which Keystone refused writes. With three controllers also `listener-failover` and `replication-gap` |
| `dbcompare.tsv` | the step `database-move` | `<table><TAB><source><TAB><target>`, the checksums of each compared table |

The record counts the last row of each name in `timings.tsv`, `disk.tsv` and
`migration.tsv`, so a repeated phase shows once.

## What stays on a runner

The sweep leaves two things behind:

- The BuildKit cache of the target's image build, which holds the base image's
  layers. The runner's own disk guard clears it once the Docker disk is 80% full
  after a job (see `hack/ci-ensure-disk-space.sh`).
- A loaded `ip_vs` module. Kolla-Ansible's `modprobe ip_vs` in the privileged
  target loads it into the runner's kernel, and nothing records whether it was
  loaded before, so the sweep does not unload it. The audit prints it as a
  `note:` line, which does not fail it.
