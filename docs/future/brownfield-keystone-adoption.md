---
title: Brownfield Keystone Adoption
quadrant: operator
---

# Brownfield Keystone Adoption

> **Status: phases 1 to 4 are implemented.** The service-less, External-mode
> ControlPlane described below exists. Use the
> [Adopt an External Keystone](../guides/keystone/adopt-external-keystone.md) guide to run
> it, and the [ControlPlane CRD](../reference/c5c3/controlplane-crd.md#externalkeystonespec)
> and [reconciler](../reference/c5c3/controlplane-reconciler.md) references for
> the authoritative behavior. Phases 2 and 3 run through
> [`services.keystone.adoption`](../reference/c5c3/controlplane-crd.md#keystoneadoptionspec)
> on the same ControlPlane, which projects
> [`spec.adoption`](../reference/keystone/keystone-crd.md#adoptionspec) onto its
> Keystone resource. Phase 4 runs through
> [`services.keystone.adoption.databaseMove`](../reference/c5c3/controlplane-crd.md#the-database-move)
> and a gated change of `spec.infrastructure.cache`. The guide
> [Migrate a Kolla-Ansible Keystone](../guides/keystone/migrate-kolla-ansible-keystone.md)
> walks through all four phases, and the suite of
> [Brownfield Kolla E2E Tests](../reference/testing/brownfield-kolla-e2e-tests.md)
> runs them every night. The order and the decisions under
> [Decisions](#decisions) were settled on 2026-12-10, and
> [#1943](https://github.com/C5C3/c5c3/issues/1943) tracks the work.

## Motivation

In **Managed** mode a `ControlPlane` CR always ends in a running,
operator-deployed Keystone: the reconciler chain provisions infrastructure,
projects a Keystone CR, runs the bootstrap job, and only then wires up K-ORC
credentials and the catalog. For an existing (brownfield) OpenStack installation
that alone would be a big-bang proposition — the operator could not add value
before it owned the whole stack.

Phase 1 inverts the adoption order. A **service-less ControlPlane** deploys
*nothing* — no Keystone, no MariaDB, no cache — and takes over only the
**identity-plane management** that K-ORC provides against the existing,
externally running Keystone API:

- minting and rotating the admin **application credential**,
- managing **service accounts** (service users, projects, role assignments)
  and their password rotation, declared per service with a `KeystoneService` CR
  registered against the plane,
- stewarding **catalog services and endpoints**,
- storing all of it per-CR in OpenBao with the existing ExternalSecrets /
  PushSecret round-trip.

Explicitly *out of scope* for this first step is anything that requires
database access — in particular the admin password, which the managed flow
seeds via `keystone-manage bootstrap`. On a brownfield the admin password is
supplied by the platform owner and rotated out-of-band.

Later phases on the **same CR** take over the Keystone deployment first and
move its database and cache after it. The sections on phases 2 to 4 describe
them.

## Baseline: what phase 1 built on

The building blocks were further along than one might expect — brownfield was
already a first-class concept, just not yet for the service layer.

**Already in place before phase 1:**

- **Brownfield infrastructure modes.** `spec.infrastructure.database` accepts
  either a `clusterRef` (managed MariaDB) or a `host` (existing external
  database); `spec.infrastructure.cache` mirrors this with `clusterRef` vs
  `servers`. The XOR is enforced by CEL rules, and the `DBCredentials` and
  `AdminPassword` sub-reconcilers already short-circuit in brownfield mode
  with the condition reason `BrownfieldUserSuppliedCredential` — the user
  supplies the Secrets, the operator projects nothing.
- **Adoption semantics for unowned infrastructure.** The infrastructure
  sub-reconciler detects a pre-existing MariaDB or Memcached CR it does not
  control and adopts it as-is instead of re-projecting defaults.
- **K-ORC imports for pre-existing identity resources.** The admin user and
  the domain are created as *unmanaged* K-ORC resources — imports of objects that
  already exist in Keystone. This was exactly the mechanism a brownfield needs; in
  Managed mode it merely happens to import objects the operator's own bootstrap
  job created moments earlier. Phase 1 points the same mechanism at objects the
  operator never created.
- **Credential lifecycle machinery.** The admin application credential is
  minted by a managed K-ORC `ApplicationCredential`, backed up to OpenBao via
  PushSecret, re-materialized via ExternalSecret, and re-minted
  (delete + recreate) whenever the admin-password hash changes or a
  `CredentialRotation` CR nudges it. None of this logic cares *where* the
  Keystone API lives — only the endpoint URL does.

**Gaps that blocked a service-less mode** (all in `operators/c5c3`) — **all five
are closed by phase 1**:

1. **No way to say "manage identity, deploy nothing".** `services.keystone` is
   already an *optional pointer* (`*ServiceKeystoneSpec`); when it is nil the
   ControlPlane manages no identity plane and reports `KeystoneNotManaged`. But
   nil is deliberately **not** "external": absence carries no endpoint
   configuration, and an omitted field reads like an authoring mistake rather
   than intent. That is exactly why phase 1 added a `mode` discriminator
   (`Managed` | `External`) with an `external` block, rather than overloading
   absence. **Closed:** `mode: External` projects no Keystone child and reports
   `KeystoneReady=True/ExternallyManaged`.
2. **The auth URL was hardwired to the in-cluster Service.** Both clouds.yaml
   builders used `http://{name}-keystone.{namespace}.svc:5000/v3` with
   `endpoint_type: internal`; nothing could point K-ORC at an external Keystone.
   **Closed:** `external.authURL` plus a configurable `external.endpointType`
   (default `public`) and an optional `external.caBundleSecretRef`, projected
   into both credentials Secrets.
3. **`spec.infrastructure` was required.** **Closed:** it is now optional, and
   the validating webhook *forbids* it in External mode — a service-less
   ControlPlane needs neither database nor cache.
4. **The catalog sub-reconciler only created.** Pointed at an existing
   installation it would have duplicated catalog entries, since Keystone does not
   enforce unique service names. **Closed:** External mode is **import-first** —
   the existing identity service and its endpoints are imported as unmanaged
   K-ORC resources, and managed entries are created only on explicit opt-in. An
   ambiguous catalog fails loudly rather than guessing.
5. **The bootstrap seed assumed the managed flow.** **Closed:** External mode
   **never seeds** the OpenBao bootstrap path — the admin password is read only
   from the referenced Secret. Only the application-credential and service-account
   paths exist.

## Phase model

Each phase is a spec transition on the same `ControlPlane` CR. The attach of
phase 2 can be removed while the mode is External; every step from the switch
to Managed on is one-way, except that a database move returns to the source
until its switch. The sketch proposes that an operator can stop at any phase
and remain in a supported steady state; all four phases are implemented, each
transition behind its own admission gate.

![Four phases of brownfield Keystone adoption, all implemented: identity-only management, infrastructure attach, the Keystone takeover, and the database and cache move.](../diagrams/brownfield-keystone-adoption-phases.svg)

For instructions on implementing phase 1, see the
[Adopt an External Keystone guide](../guides/keystone/adopt-external-keystone.md).

| Phase | Name | Status | Operator manages | Existing installation keeps |
|-------|------|--------|------------------|------------------------------|
| 1 | Identity-only (service-less) | **Implemented** | App credentials, service accounts, catalog entries, secret rotation via K-ORC + OpenBao | Keystone API, database, admin password, all data |
| 2 | Infrastructure attach | **Implemented** | Phase 1 and the coordinates of the existing database and cache (brownfield `host`/`servers` mode). Nothing is deployed | Keystone API, database, cache, admin password, key rotation |
| 3 | Service takeover | **Implemented** | Phase 2 and the Keystone deployment on the existing database and cache with the existing Fernet keys, then key rotation and the admin password | Database, cache |
| 4 | Database and cache move | **Implemented** | Everything. After this phase the ControlPlane does not differ from a greenfield one | Nothing |

Messaging (RabbitMQ) is modeled in the ControlPlane CRD, at
[`spec.infrastructure.messaging`](../reference/c5c3/controlplane-crd.md#messagingspec)
(issue #895). The block is opt-in, and Keystone consumes no bus, so a
Phase 1 ControlPlane declares none: External mode forbids `spec.infrastructure`
without an adoption, and the phase 2 attach forbids `messaging` in it. The
brownfield `secretRef` is the attach path of a bus once the ControlPlane runs
in Managed mode. It names a Secret holding the transport URL of the broker the
existing installation already runs, and the operator provisions nothing
against it. Managed replacement, with the queue migration that implies, stays
future work on the same shape as the database.

### Decisions

[#1943](https://github.com/C5C3/c5c3/issues/1943) records five decisions for
phases 2 to 4, made on 2026-12-10:

- **Order.** The Keystone service is taken over before the database moves. The
  managed Keystone and the existing Keystone serve the same database with the
  same Fernet keys side by side, so the traffic moves from one to the other
  without a gap.
- **Same resource.** The takeover is a gated transition from `External` to
  `Managed` on the same ControlPlane. A second ControlPlane would force the
  deletion of the service registrations, and their teardown deletes the service
  users in Keystone.
- **Endpoint URLs.** The catalog URLs stay as they are, and the VIP or DNS name
  moves to the managed Keystone. A change of the catalog URLs can follow later.
- **Database cutover.** The database moves by replication into the managed
  MariaDB with a short write freeze. Dump and restore with a maintenance window
  is the simpler first step on the way there.
- **Release.** The takeover is allowed only when the existing installation and
  the ControlPlane are on the same OpenStack release. Release upgrades run
  afterwards through the existing upgrade flow.

## Phase 1: the service-less ControlPlane

**Implemented.** This section summarizes what shipped and how each of the
sketch's open questions was resolved. For the authoritative material see the
[Adopt an External Keystone](../guides/keystone/adopt-external-keystone.md) guide, the
[ControlPlane CRD reference](../reference/c5c3/controlplane-crd.md#externalkeystonespec),
and the [reconciler reference](../reference/c5c3/controlplane-reconciler.md).

### What shipped

A `mode` discriminator on the Keystone service entry, with an `external` block:

```yaml
spec:
  services:
    keystone:
      mode: External                 # default Managed
      external:
        authURL: https://keystone.example.com/v3
        endpointType: public         # default; the catalog interface K-ORC authenticates against
        caBundleSecretRef:           # optional, for private CAs
          name: brownfield-keystone-ca
        catalog:
          identityServiceName: keystone   # only needed to disambiguate duplicates
  korc:
    adminCredential:
      passwordSecretRef:
        name: brownfield-admin-password   # user-supplied, from the existing installation
```

`spec.infrastructure` became optional and is **forbidden** in External mode
without an adoption, as is `services.horizon`. Phase 1 starts adoption with a
new CR. Admission admits `External → Managed` only as the gated takeover of
phase 3.
`Managed → External` is not a supported mode transition: External means the
identity endpoint lives outside the ControlPlane's managed Keystone child.
There is a separate handoff case where an operator stops managing its Keystone
but leaves it running. Today, unsetting `spec.services.keystone` preserves the
previously projected child unless `c5c3.io/allow-keystone-deletion: "true"`
opts into deleting it (see the [ControlPlane CRD](../reference/c5c3/controlplane-crd.md)).
Whether a future `Orphan` mode should formalize that handoff, including what
happens when the ControlPlane is deleted, remains an open design question.

The baseline analysis held up: the two heaviest sub-reconcilers (KORC,
AdminCredential) needed almost no change, because their logic is
endpoint-agnostic. The bulk of the work was API surface, the import-first catalog,
and the failure-classification vocabulary.

Sub-reconcilers that would deploy something short-circuit with
`Status=True, Reason=ExternallyManaged` (Infrastructure, DBCredentials,
AdminPassword, Keystone), so the condition schema is identical across modes. The
conditions that carry signal are `KORCReady`, `AdminCredentialReady`, and
`CatalogReady`. `ServiceAccountsReady` folds the registrations the plane projects
for its own built-in services, of which an External-mode plane has none, so it
reads `True/NoServiceRegistrationsProjected` throughout; a registration's own
readiness lives on its `KeystoneService` CR.

Beyond the original sketch, phase 1 also delivered **declarative service
accounts**: managed K-ORC users and projects with operator-generated,
OpenBao-backed, rotatable passwords, collision-gated against pre-existing users
and adoptable on explicit consent. This is the operational win the sketch
predicted, and it landed in phase 1 rather than later. They are declared with a
`KeystoneService` CR — the inline `korc.serviceAccounts` surface phase 1 shipped
them on has since been retired.

### How the open questions resolved

- **Reachability and trust.** The CA bundle travels from a Secret into K-ORC as
  the inline `cacert` key beside `clouds.yaml` — which gophercloud reads natively,
  so no mount and no upstream change were needed. Egress remains the operator's
  responsibility: nothing restricts it by default, and a restrictive-egress cluster
  must allow K-ORC to reach the endpoint. A *rotated* bundle only takes effect
  after K-ORC's provider cache expires — a documented constraint, not a bug.
- **`endpoint_type` semantics.** Configurable per External spec, defaulting to
  `public`. The hazard the sketch worried about — a catalog whose entries point at
  interfaces unreachable from the cluster — is handled by failing **loudly**:
  a mismatch surfaces as `CatalogEndpointMismatch`, and a silently-empty import is
  caught by a stall detector that reports `ImportStalled` naming `endpoint_type`
  and `region`. Nothing waits forever.
- **Readiness semantics.** As the sketch proposed: K-ORC-proxied, with no
  OpenStack client in the operator. The failure classes (`AuthenticationFailed`,
  `EndpointUnreachable`, `TLSVerificationFailed`, `CatalogEndpointMismatch`,
  `CredentialDrift`, `ImportStalled`) are recovered from K-ORC's message, since
  K-ORC collapses every hard API failure into one transient condition.
- **Admin password rotation stays out.** Confirmed: it rotates out-of-band at the
  installation, and updating the referenced Secret drives the hash-driven
  application-credential re-mint. Freshness is **not** validated; a stale Secret
  surfaces as drift (`AuthenticationFailed`), which the operator reports and never
  remediates.
- **Release skew.** `openStackRelease` stays required but is **advisory** in
  External mode — no images are deployed. With an adoption it must equal
  `adoption.installedRelease`, and the attach check holds the existing schema
  to the head of that release.
- **OpenBao path layout.** External mode **never seeds**. The bootstrap path does
  not exist for it; only the per-CR application-credential and service-account
  paths do, created on first push.

## Phase 2: infrastructure attach

Phase 2 adds `services.keystone.adoption` to the External-mode ControlPlane
and fills `spec.infrastructure` with the coordinates of the existing database
and cache, in the brownfield modes: `database.host` and `cache.servers`, with
no `clusterRef`, no database `tls` and no `messaging`. External mode admits
`spec.infrastructure` only together with an adoption. The operator deploys
nothing. Two Jobs in the Keystone image of `spec.openStackRelease` validate the
attach while the existing installation runs unchanged:
`keystone-manage db_sync --check` against the database, with the user-supplied
database Secret, and a memcached `version` request to every cache server.
`AdoptionReady` turns `True/AttachValidated` once both pass, and a change of
the database spec, the database Secret, the cache servers or the image runs
them again (see
[reconcileAdoption](../reference/c5c3/controlplane-reconciler.md#reconcileadoption)).

The attach comes before the takeover, because the takeover gate checks the
release and the schema of the existing database through these coordinates.

## Phase 3: Keystone service takeover

Phase 3 flips `mode: External` to `Managed` on the same ControlPlane through a
gated transition: the validating webhook admits it only while `AdoptionReady`
is `True/AttachValidated` for the generation of the old object, and only when
the update changes nothing but the mode and the `external` block. The managed
Keystone starts on the existing database and cache with the existing Fernet
keys and runs beside the existing Keystone.

- **3a, side by side.** The managed Keystone starts with its key rotation
  paused and without credential keys of its own, and it changes nothing in the
  catalog or on the admin user. The existing load balancer or VIP takes the
  managed Keystone as a backend, the old backends drain, and the existing
  Keystone stops. The existing Keystone can take the traffic back until the
  managed Keystone holds a credential key the existing one lacks. With an
  empty import that happens when 3b generates the credential keys, otherwise
  at the first run of the credential rotation CronJob in 3b.
- **3b, rotation and admin password.** With an empty import, the credential
  keys are generated first. The rotation CronJob needs a populated key Secret:
  `credential_rotate.sh` copies `$SRC_DIR/*` and fails on an empty one, and
  `applyRotationOutput` rejects a staged set of fewer than three keys. Fernet
  and credential key rotation is then released on the managed side. The
  user-supplied admin password moves into OpenBao, where rotation can be
  enabled afterwards.

**The Keystone resource half.** A Keystone resource adopts the existing
installation through [`spec.adoption`](../reference/keystone/keystone-crd.md#adoptionspec)
([#1948](https://github.com/C5C3/c5c3/issues/1948)). `installedRelease` declares
the release of the existing Keystone, `fernetKeysSecretRef` names the import of
its Fernet keys, and the optional `credentialKeysSecretRef` the import of its
credential keys. `keyRotation` starts at `Paused` and goes to `Released` once,
and the block cannot be added or removed after creation. While `Paused`, the
operator copies every change of an import Secret into the key Secrets, encrypts
credentials with the null key when no credential import is declared, runs
`keystone-manage db_sync --check` against the existing schema before the first
`db_sync`, and runs no bootstrap Job. `Released` creates the rotation CronJobs
and generates credential keys when there are none. This answers the key, null
key, rotator, bootstrap and schema hazards below for a Keystone resource. Once
`Released`, an admin password Job applies the password of the admin Secret
without touching the catalog, which is how a rotated password reaches the
adopted database.

**The ControlPlane half.** `services.keystone.adoption`
([#1949](https://github.com/C5C3/c5c3/issues/1949)) projects that block and
drives the takeover in five spec changes, each behind its own gate (see
[KeystoneAdoptionSpec](../reference/c5c3/controlplane-crd.md#keystoneadoptionspec)):

- the attach of phase 2;
- the switch to Managed, 3a, after which K-ORC authenticates against the
  adopted Keystone at `adoption.endpointType` and the catalog stays imported;
- the stop of the existing Keystone outside the ControlPlane, with its
  addresses listed in `adoption.existingBackends`;
- `keyRotation: Released`, 3b, which waits for a stop check that finds every
  `adoption.existingBackends` entry silent, then releases the Keystone
  resource and moves the admin password into OpenBao at
  `bootstrap/{namespace}/{name}-keystone/admin`;
- `catalogManagement: Managed`, which snapshots the imported identity catalog
  into `status.catalog.adopted` and replaces the imports with managed K-ORC CRs
  that keep the rows, their ids and their URLs, and detach on delete.

The External Keystone suite proves the Keystone resource half against the
Kolla-shaped fixture in Block 10 and the ControlPlane half in Block 11 (see
[ControlPlane E2E Tests](../reference/testing/controlplane-e2e-tests.md#external-keystone)).

The known hazards come from a managed flow that assumes a fresh database and a
single Keystone:

- **Fernet keys are an input.** The keys of the existing installation must be in
  place before the first managed pod starts, or tokens one side issues fail on
  the other. Today the operator generates keys when the key Secret is absent
  and uses a Secret that already exists as it finds it (see
  [`reconcileFernetKeys`](../reference/keystone/keystone-reconciler.md#reconcilefernetkeys)
  and
  [`reconcileCredentialKeys`](../reference/keystone/keystone-reconciler.md#reconcilecredentialkeys)).
  Adoption needs a declared, validated import of the existing keys. The import
  covers the credential key repository too, which can be empty.
- **Credential keys and the null key.** A Keystone without a credential key
  repository encrypts credentials with the null key, and a Kolla-Ansible
  deployment configures none. Keystone appends the null key when it decrypts,
  so the managed Keystone reads those credentials. It encrypts a new credential
  under the first key it loads. Under credential keys the operator generated,
  the first credential the managed Keystone writes, such as an EC2 credential,
  is one the existing Keystone cannot read, and the way back ends there. In 3a
  the managed Keystone therefore encrypts only under keys the existing Keystone
  holds: the null key, or the imported keys of an installation that has a
  repository.
  `keystone-manage credential_migrate` re-encrypts every credential under the
  managed primary key, and after it the existing Keystone reads no credential.
  The credential rotation CronJob runs `credential_migrate`
  (`operators/keystone/internal/controller/scripts/credential_rotate.sh`), so
  for an installation with a credential key repository its first run on the
  managed side is where the way back to the existing Keystone ends.
- **One rotator.** While both Keystones run, exactly one side may rotate Fernet
  keys. The managed Keystone therefore starts with rotation paused and takes it
  over in 3b. The existing installation rotates on its own schedule
  (Kolla-Ansible by cron in its `keystone_fernet` container), so a key set
  imported once goes stale: after the second rotation on the existing side,
  tokens one side issues fail on the other. Adoption repeats the import after
  every rotation on the existing side until 3b, or stops that rotation at the
  import.
- **The bootstrap has side effects.** On an initialized database
  `keystone-manage bootstrap` does not fail. It updates the `internal` endpoint
  of the identity service to the in-cluster Service URL and the `public`
  endpoint to `spec.bootstrap.publicEndpoint`, or to the Service URL when that
  field is empty. It creates an `admin` endpoint when the catalog has none, and
  a Kolla-Ansible deployment registers none. It sets the admin password to the
  value of the admin Secret. Adoption needs a bootstrap that leaves the catalog
  and the admin user alone.
- **The catalog follows the mode.** In Managed mode
  [`reconcileCatalog`](../reference/c5c3/controlplane-reconciler.md#reconcilecatalog)
  owns the identity row: a managed `Service` named `keystone`, a `public`
  `Endpoint` at the in-cluster Keystone URL or the gateway's public endpoint,
  and a managed `Region` whose empty description clears one set by hand.
  Against the catalog of the existing installation, the flip can add a second
  identity service or endpoint, or change the existing rows. After the flip,
  adoption keeps the imports of External mode or adopts the existing rows
  without changing their URLs and descriptions.
- **Release and schema.** `openStackRelease` must equal the release of the
  existing installation. The first reconcile of a Keystone resource runs a full
  `keystone-manage db_sync` (see
  [`reconcileDatabase`](../reference/keystone/keystone-reconciler.md#reconciledatabase)),
  which on an older schema would run the contract migrations under the running
  existing Keystone. Adoption takes the installed release as an input and
  checks the schema before the first database job.
- **Endpoint URLs.** The catalog URLs stay and the VIP or DNS name moves, as
  the endpoint decision under [Decisions](#decisions) records.

## Phase 4: database and cache move

**Implemented.** The database moves through
[`services.keystone.adoption.databaseMove`](../reference/c5c3/controlplane-crd.md#the-database-move),
which
[reconcileDatabaseMove](../reference/c5c3/controlplane-reconciler.md#reconciledatabasemove)
runs and reports on `DatabaseMoveReady`, and the cache through one gated
change of `spec.infrastructure.cache`.

- **4a, database.** One update replaces `spec.infrastructure.database.host`
  with `clusterRef` and declares the move. Its `source` keeps the old
  coordinates and names an account of the source MariaDB that may freeze it.
  The webhook admits the declare only after the release of phase 3, when the
  managed Keystone is the only writer. While the prefix provisions the managed
  MariaDB, the Keystone child stays on the source. Both methods ship.
  `Replication` seeds the managed MariaDB with a dump, replicates the
  `keystone` database through a named GTID channel and freezes the source only
  for the catch-up. `DumpRestore` freezes the source for the whole copy. A
  person starts the cutover with `cutover: Proceed`. By default a
  Kolla-Ansible deployment runs one MariaDB cluster for the databases of all
  its services, so the freeze takes the write access of Keystone's account on
  the `keystone` database alone, where the server-wide `read_only` setting
  would stop every other service as well, and it ends the account's sessions
  from before the revoke. Token issue and validation continue through the
  freeze as long as the installation does not write to the database on login.
  After the catch-up the channel is stopped and removed by its connection name
  (`STOP SLAVE '<conn>'; RESET SLAVE '<conn>' ALL`) on a direct connection to
  the managed MariaDB pod that runs it, since through MaxScale or a cluster
  Service the statements can reach another node, and `SHOW ALL SLAVES STATUS`
  must return no rows on every pod. Only then does the reconciler record
  `switchedAt`, the second point where going back ends, and move the Keystone
  child to the managed database. The Keystone resource admits that change of
  its database mode only for an adopted Keystone and runs its schema check
  again on the new route. Before the switch, a return of
  `spec.infrastructure.database` to the source undoes the move.
- **4b, cache.** The cache holds no state that has to outlast the move, so
  `cache.servers` changes to `cache.clusterRef` in one update, which the
  webhook admits once the database move completed. Afterwards the existing
  Keystone and its `keystone` database can be removed; until then the source
  keeps the frozen grant. A MariaDB cluster or memcached that other services
  of the installation still use stays.

Block 12 of the
[`external-keystone` suite](../reference/testing/controlplane-e2e-tests.md#external-keystone)
moves a Kolla-shaped fixture under load, by `Replication` on every run and by
`DumpRestore` on the night.

After phase 4 the ControlPlane does not differ from a greenfield one: it runs
managed infrastructure and a managed Keystone, with scheduled key and password
rotation and the full credential lifecycle.

## Risks

The phase-1 risks are **addressed by the implemented posture**; they are kept
here because phases 2–4 inherit them.

- **Catalog duplication.** Keystone happily stores duplicate service entries;
  a bug in import-vs-create logic would pollute the production catalog.
  *Addressed:* External mode is import-first and never creates unless explicitly
  told to; an ambiguous catalog fails loudly instead of guessing.
- **Re-mint revokes.** The application-credential re-mint is delete + recreate;
  the old credential is revoked at the Keystone level the moment the K-ORC
  finalizer runs. *Addressed:* the consumer contract — always read the credential
  from the materialized Secret or its OpenBao path, never from a copy — is stated
  in the [adoption guide](../guides/keystone/adopt-external-keystone.md).
- **Spec/reality drift.** A service-less ControlPlane describes an installation it
  does not control; the external Keystone can change under it (endpoints edited by
  hand, admin password rotated without updating the Secret). *Addressed:* drift is
  surfaced as dedicated conditions (`AuthenticationFailed`, `CredentialDrift`,
  `ImportStalled`) and never fought — the operator does not write to the external
  installation.
- **Scope creep in phase 1.** The temptation was to "just add" a health probe, a
  schema check, a password rotator. *Held:* phase 1 stayed K-ORC-only and touches
  nothing stateful; readiness is K-ORC-proxied and the operator carries no
  OpenStack client.

## Next steps

The order of phases 2 to 4 and the decisions under [Decisions](#decisions)
are settled, and [#1943](https://github.com/C5C3/c5c3/issues/1943) tracks the
implementation. Phases 2 and 3 exist as `services.keystone.adoption` on the
ControlPlane and `spec.adoption` on the Keystone resource, and phase 4 as the
`databaseMove` block of that adoption and a gated change of the cache. For a
Kolla-Ansible deployment the path is complete:
[Migrate a Kolla-Ansible Keystone](../guides/keystone/migrate-kolla-ansible-keystone.md)
describes every step with its way back, up to the move of the VIP or DNS name,
which no suite covers.
