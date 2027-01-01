#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
"""Generator for the c5c3 ControlPlane invalid-CR Chainsaw fixtures.

Single source of truth for the minimal ControlPlane scaffold used by every
``invalid-cr`` rejection (and acceptance-base) test, mirroring
``tests/e2e/keystone/invalid-cr/_generate.py`` and the leaner
``tests/e2e/horizon/invalid-cr/_generate.py``. Each fixture mutates exactly one
aspect of the canonical scaffold so the surrounding CR passes every rule OTHER
than the one under test, making the admission error attributable to that field.

The fixtures deliberately carry NO metadata.namespace: Chainsaw runs each Test in
its own ephemeral namespace, which isolates the one-ControlPlane-per-namespace
webhook from the parallel c5c3 suites pinned to the shared ``openstack``
namespace, and makes the two accepted transition bases (which persist) coexist
without colliding.

Usage:

    # Regenerate all fixtures from this single source of truth.
    python3 _generate.py

    # CI-friendly drift check: exit non-zero if any on-disk fixture diverges
    # from the regenerated content (or an orphan fixture file exists).
    python3 _generate.py --check
"""

from __future__ import annotations

import re
import sys
from dataclasses import dataclass
from pathlib import Path

# Matches every numbered fixture in this directory. The prefix is two digits up
# to 99 and three from 100 on, where the nova block continues. Used by the
# orphan-detection sweep in main() so a fixture removed from FIXTURES but left
# on disk is reported as drift (both directions are guarded).
_FIXTURE_FILENAME_PATTERN = re.compile(r"^[0-9]{2,3}-.+\.yaml$")

LICENSE_HEADER = """\
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""

# Canonical ControlPlane scaffold. Any future required field on ControlPlaneSpec
# must be added below AND verified against every fixture. Placeholders:
#   {name}                metadata.name
#   {release}             spec.openStackRelease
#   {region}              the spec.region line (indent 2) or ""
#   {region_description}  the spec.regionDescription line (indent 2) or ""
#   {global_extra_config} the spec.globalExtraConfig block (indent 2) or ""
#   {error_tracking}      the spec.errorTracking block (indent 2) or ""
#   {infrastructure}      the whole spec.infrastructure block (indent 2) or ""
#   {keystone}            the spec.services.keystone body (indent 6) or "" for nil
#   {horizon}             the spec.services.horizon entry (indent 4) or ""
#   {glance}              the spec.services.glance entry (indent 4) or ""
#   {placement}           the spec.services.placement entry (indent 4) or ""
#   {barbican}            the spec.services.barbican entry (indent 4) or ""
#   {neutron}             the spec.services.neutron entry (indent 4) or ""
#   {cinder}              the spec.services.cinder entry (indent 4) or ""
#   {nova}                the spec.services.nova entry (indent 4) or ""
#   {sizing}              the whole spec.sizing block (indent 2) or ""
#   {certificate_authority}
#                         the whole spec.certificateAuthority block (indent 2) or ""
#   {namespace_assignments}
#                         the whole spec.namespaceAssignments block (indent 2) or ""
#   {service_registrations}
#                         the spec.korc.serviceRegistrations block (indent 4) or ""
#   {korc_password_secret}
#                         spec.korc.adminCredential.passwordSecretRef.name
#
# korc.adminCredential.applicationCredential is intentionally omitted: the
# defaulting webhook materializes it (rotation.mode etc.) before the CRD's
# required-field check runs, exactly as the minimal managed fixtures rely on.
VALID_RELEASE = "2026.1"


def successor_release(rel: str) -> str:
    """Return the release a sequential upgrade from ``rel`` moves to.

    YYYY.1 moves to YYYY.2 and YYYY.2 to the next year's .1, the same rule as
    release.IsSequentialUpgrade.
    """
    year, minor = (int(part) for part in rel.split("."))
    return f"{year}.2" if minor == 1 else f"{year + 1}.1"


# The release the downgrade wave's base runs at: VALID_RELEASE's sequential
# successor, so the update back to VALID_RELEASE is a one-release downgrade that
# stays at the release floor and draws the downgrade error alone. A target below
# VALID_RELEASE would add the floor error.
DOWNGRADE_BASE_RELEASE = successor_release(VALID_RELEASE)

SCAFFOLD = """\
apiVersion: c5c3.io/v1alpha1
kind: ControlPlane
metadata:
  name: {name}
spec:
  openStackRelease: "{release}"
{image_pull_policy}{region}{region_description}{global_extra_config}{error_tracking}{infrastructure}  services:
    keystone:
{keystone}{horizon}{glance}{placement}{barbican}{neutron}{cinder}{nova}{sizing}{certificate_authority}{api_tls}{namespace_assignments}  korc:
    adminCredential:
      cloudCredentialsRef:
        cloudName: admin
      passwordSecretRef:
        name: {korc_password_secret}
        key: password
{service_registrations}"""

# A valid External keystone service body (indent 6): the issue's sketch shape.
VALID_EXTERNAL_KEYSTONE = (
    "      mode: External\n"
    "      external:\n"
    "        authURL: https://keystone.example.com/v3\n"
)

# A valid brownfield infrastructure block (indent 2, trailing newline). Used by
# the Managed-mode fixtures and the transition bases so infrastructure is present
# where the mode requires it.
MANAGED_INFRA = (
    "  infrastructure:\n"
    "    database:\n"
    "      host: db.example.com\n"
    "      database: openstack\n"
    "      secretRef:\n"
    "        name: db-creds\n"
    "    cache:\n"
    "      backend: dogpile.cache.pymemcache\n"
    "      servers:\n"
    "      - mc:11211\n"
)

# A valid spec.errorTracking block (indent 2, trailing newline), with the one
# required field. The errorTracking fixtures append the field they mutate.
VALID_ERROR_TRACKING = "  errorTracking:\n    dsnSecretRef:\n      name: sentry-dsn\n"

# The two halves of the merged-list fixtures: a spec.errorTracking block and a
# services.<service>.errorTracking override (indent 6) with 40 different
# ignoreLoggers entries each. Each list is within its own bound of 64, and the
# merged list of 80 is not.
ERROR_TRACKING_40_SHARED_LOGGERS = (
    VALID_ERROR_TRACKING
    + "    ignoreLoggers:\n"
    + "".join(f"    - shared{i}\n" for i in range(40))
)
ERROR_TRACKING_40_SERVICE_LOGGERS = (
    "      errorTracking:\n"
    "        ignoreLoggers:\n"
    + "".join(f"        - service{i}\n" for i in range(40))
)

# MANAGED_INFRA plus a brownfield messaging block (indent 2, trailing newline).
# The transition-wave-G base declares the bus brownfield so the persisting base
# provisions nothing while still carrying a declared block to freeze.
MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING = MANAGED_INFRA + (
    "    messaging:\n"
    "      secretRef:\n"
    "        name: bus-url\n"
)

# MANAGED_INFRA plus a brownfield messaging block with tls (indent 2, trailing
# newline), the brownfield bus services.nova.remoteCompute is admitted beside.
MANAGED_INFRA_WITH_BROWNFIELD_TLS_MESSAGING = MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING + (
    "      tls:\n"
    "        caBundleSecretRef:\n"
    "          name: bus-ca\n"
)

# MANAGED_INFRA plus a managed bus nothing publishes (indent 2, trailing newline).
MANAGED_INFRA_WITH_MANAGED_MESSAGING = MANAGED_INFRA + (
    "    messaging:\n"
    "      clusterRef:\n"
    "        name: rabbitmq\n"
)


# A valid glance service body (indent 4): one S3 backend promoted to the default
# store. The three glance-block fixtures below mutate exactly one aspect of it,
# and the External-mode forbid fixture reuses it whole.
VALID_GLANCE = (
    "    glance:\n"
    "      backends:\n"
    "      - name: primary\n"
    "        type: S3\n"
    "        isDefault: true\n"
    "        s3:\n"
    "          endpoint: https://s3.example.com\n"
    "          bucket: images\n"
    "          credentialsSecretRef:\n"
    "            name: glance-s3-creds\n"
)


# A valid barbican service body (indent 4): the minimal shape, a dedicated
# secret store. secretStore is the one REQUIRED field of the block, and the
# dedicated mode carries no fields of its own. The barbican fixtures that mutate
# the store spell their block out instead of appending to this one.
VALID_BARBICAN = (
    "    barbican:\n"
    "      secretStore:\n"
    "        dedicated: {}\n"
)


# A valid neutron service body (indent 4): the minimal shape, a reference to the
# OVNCentral the projected child programs. ovn.centralRef.name is the one
# REQUIRED field of the block, because the ML2/OVN mechanism driver has no
# logical network model to write to without a central; everything else the child
# needs (its database, its cache, its bus, its Keystone endpoint) is derived from
# the ControlPlane. The neutron fixture that mutates the reference spells its
# block out instead of appending to this one.
VALID_NEUTRON = (
    "    neutron:\n"
    "      ovn:\n"
    "        centralRef:\n"
    "          name: ovn\n"
)


# A valid cinder service body (indent 4): one NFS volume backend, the smallest
# valid block, because backends is REQUIRED with at least one entry. Everything
# else the child needs (its database, its cache, its bus, its Keystone endpoint)
# is derived from the ControlPlane. The cinder fixtures below mutate exactly one
# aspect of it.
VALID_CINDER = (
    "    cinder:\n"
    "      backends:\n"
    "      - name: nfs1\n"
    "        type: NFS\n"
    "        nfs:\n"
    "          server: nfs-server.openstack.svc.cluster.local\n"
    "          path: /volumes\n"
)


# The Ceph monitor and networks every RBD fixture names: the in-cluster Rook
# monitor Service, the pod network and the service network.
CEPH_MONITOR = "rook-ceph-mon-a.rook-ceph.svc.cluster.local"
CEPH_NETWORKS = ("10.244.0.0/16", "10.96.0.0/12")


def cinder_rbd_block(
    *,
    pool: str = "volumes",
    user: str = "cinder",
    monitors: tuple[str, ...] = (CEPH_MONITOR,),
    networks: tuple[str, ...] = CEPH_NETWORKS,
    key: str = "ceph-client-cinder",
) -> str:
    """Render a Cinder entry's rbd block at indent 8, with a trailing newline.

    The defaults are the valid volume-backend values; the RBD fixtures override
    exactly one of them. An empty networks tuple renders ``networks: []``.
    """
    lines = [
        "        rbd:\n",
        f"          pool: {pool}\n",
        f"          user: {user}\n",
        "          monitors:\n",
    ]
    lines += [f"          - {monitor}\n" for monitor in monitors]
    if networks:
        lines.append("          networks:\n")
        lines += [f"          - {network}\n" for network in networks]
    else:
        lines.append("          networks: []\n")
    lines += ["          keySecretRef:\n", f"            name: {key}\n"]
    return "".join(lines)


# The head of a cinder block whose one volume entry is rbd1 (indent 4); the RBD
# fixtures append the rbd block they mutate.
CINDER_RBD1_HEAD = "    cinder:\n      backends:\n      - name: rbd1\n        type: RBD\n"

# The valid RBD volume entry rbd1 (a backends list item at indent 6).
VALID_CINDER_RBD_ENTRY = "      - name: rbd1\n        type: RBD\n" + cinder_rbd_block()

# The valid rbd block of an RBD backup entry (indent 8).
VALID_CINDER_BACKUP_RBD_BLOCK = cinder_rbd_block(
    pool="backups", user="cinder-backup", key="ceph-client-cinder-backup"
)


def cinder_backup_head(name: str, type_: str) -> str:
    """Render the head of a services.cinder.backupBackend block at indent 6.

    The driver block follows at indent 8, appended by the caller.
    """
    return f"      backupBackend:\n        name: {name}\n        type: {type_}\n"


# The valid NFS backup entry nfsbk, the backup target the transition wave
# starts from.
VALID_CINDER_BACKUP_NFS = cinder_backup_head("nfsbk", "NFS") + (
    "        nfs:\n"
    "          server: nfs-server.openstack.svc.cluster.local\n"
    "          path: /backups\n"
)


# A valid nova service body (indent 4): the empty block. Every ServiceNovaSpec
# field is optional, because everything the compute child needs (its database,
# its cache, its bus, its Keystone endpoint) is derived from the ControlPlane,
# so the smallest valid block is the empty mapping. What services.nova does
# require sits outside the block: services.placement, services.neutron,
# services.glance and spec.infrastructure.messaging. The nova fixtures below
# mutate exactly one aspect of that base.
VALID_NOVA = "    nova: {}\n"


# The remote-compute fixtures (114 to 118, 239 and 240) publish every service the
# remote-compute rules name through a publicEndpoint and no gateway, so the
# host-match rule behind 105-nova-public-endpoint-host-mismatch.yaml cannot fire,
# and each fixture breaks exactly one rule.
REMOTE_COMPUTE_KEYSTONE = (
    "      mode: Managed\n"
    "      publicEndpoint: https://keystone.example.com/v3\n"
)
REMOTE_COMPUTE_GLANCE = VALID_GLANCE + "      publicEndpoint: https://glance.example.com\n"
REMOTE_COMPUTE_PLACEMENT = (
    "    placement:\n"
    "      publicEndpoint: https://placement.example.com\n"
)
REMOTE_COMPUTE_NEUTRON = VALID_NEUTRON + "      publicEndpoint: https://neutron.example.com\n"
REMOTE_COMPUTE_NOVA = (
    "    nova:\n"
    "      remoteCompute:\n"
    "        transportURLSecretRef:\n"
    "          name: nova-remote-transport\n"
)
# The block a managed bus takes: it opts in and names no Secret.
REMOTE_COMPUTE_NOVA_EMPTY = "    nova:\n      remoteCompute: {}\n"


# A valid, MANAGED dedicated backing-services block for the Keystone service
# (indent 6, to be appended to a Managed keystone body). Every dedicated fixture
# below mutates exactly one aspect of it.
VALID_DEDICATED_KEYSTONE = (
    "      dedicatedBackingServices:\n"
    "        database:\n"
    "          clusterRef:\n"
    "            name: cp-dedicated-db\n"
    "          database: keystone\n"
    "          secretRef:\n"
    "            name: keystone-db\n"
    "        cache:\n"
    "          clusterRef:\n"
    "            name: cp-dedicated-cache\n"
    "          backend: dogpile.cache.pymemcache\n"
)


# A valid adoption block (indent 6, to be appended to a keystone body): the
# existing Keystone runs the scaffold release and its Fernet keys sit in the
# import Secret kolla-fernet-keys. Every adoption fixture below mutates exactly
# one aspect of it or of the keystone body around it.
VALID_ADOPTION = (
    "      adoption:\n"
    f'        installedRelease: "{VALID_RELEASE}"\n'
    "        fernetKeysSecretRef:\n"
    "          name: kolla-fernet-keys\n"
)

# The External keystone body with the adoption attached (indent 6). It is
# admitted together with MANAGED_INFRA, whose brownfield database host and cache
# servers name the existing Keystone's backing services.
ADOPTING_EXTERNAL_KEYSTONE = VALID_EXTERNAL_KEYSTONE + VALID_ADOPTION

# The Managed keystone body with the adoption attached (indent 6). A create in
# this shape draws the webhook's External-first rule, so the dedicated backing
# services and key-rotation fixtures use it to let one CEL rule answer at the
# schema layer.
ADOPTING_MANAGED_KEYSTONE = "      mode: Managed\n" + VALID_ADOPTION

# The keystone body of every flip update in the adoption-flip wave (indent 6).
# external is nulled because Chainsaw applies an UPDATE as a JSON merge patch
# (see 18-transition-to-managed.yaml), and the adoption block repeats the base's.
ADOPTION_FLIP_KEYSTONE = "      mode: Managed\n      external: null\n" + VALID_ADOPTION


# A database move block (indent 8, inside the adoption block) whose source
# repeats MANAGED_INFRA's database coordinates. The database-move fixtures
# below mutate exactly one aspect of it or of the body around it.
VALID_DATABASE_MOVE = (
    "        databaseMove:\n"
    "          method: Replication\n"
    "          source:\n"
    "            host: db.example.com\n"
    "            secretRef:\n"
    "              name: db-creds\n"
    "            adminSecretRef:\n"
    "              name: db-admin\n"
)

# VALID_DATABASE_MOVE whose source.tls repeats DATABASE_TLS.
DATABASE_MOVE_FROM_TLS = (
    VALID_DATABASE_MOVE
    + "            tls:\n"
    + "              mode: verify-full\n"
    + "              caBundleSecretRef:\n"
    + "                name: db-ca\n"
)

# An enabled tls block of a host database (indent 6).
DATABASE_TLS = (
    "      tls:\n"
    "        mode: verify-full\n"
    "        caBundleSecretRef:\n"
    "          name: db-ca\n"
)

# The released key rotation a database move requires (indent 8).
RELEASED_KEY_ROTATION = (
    "        keyRotation: Released\n"
    "        existingBackends:\n"
    "        - keystone.kolla:5000\n"
)

# The managed database a move declares, with MANAGED_INFRA's cache (indent 2,
# trailing newline). The update form nulls the brownfield host, because
# Chainsaw applies an UPDATE as a JSON merge patch.
DATABASE_MOVE_INFRA = (
    "  infrastructure:\n"
    "    database:\n"
    "      clusterRef:\n"
    "        name: takeover-mariadb\n"
    "      database: openstack\n"
    "      secretRef:\n"
    "        name: db-creds\n"
    "      replicas: 1\n"
    "      storageSize: 512Mi\n"
    "    cache:\n"
    "      backend: dogpile.cache.pymemcache\n"
    "      servers:\n"
    "      - mc:11211\n"
)
DATABASE_MOVE_INFRA_UPDATE = DATABASE_MOVE_INFRA.replace(
    "        name: takeover-mariadb\n", "        name: takeover-mariadb\n      host: null\n"
)


@dataclass(frozen=True)
class Fixture:
    """One generated fixture (a rejection case or a transition base)."""

    filename: str
    comment: str
    name: str
    # The spec.openStackRelease value.
    release: str = VALID_RELEASE
    keystone: str = VALID_EXTERNAL_KEYSTONE
    infrastructure: str = ""
    horizon: str = ""
    glance: str = ""
    placement: str = ""
    barbican: str = ""
    neutron: str = ""
    cinder: str = ""
    nova: str = ""
    # The spec.sizing block (indent 2, trailing newline) or "".
    sizing: str = ""
    # The spec.certificateAuthority block (indent 2, trailing newline) or "".
    certificate_authority: str = ""
    # The spec.apiTLS block (indent 2, trailing newline) or "".
    api_tls: str = ""
    # The spec.imagePullPolicy line (indent 2, trailing newline) or "".
    image_pull_policy: str = ""
    # The spec.region line (indent 2, trailing newline) or "".
    region: str = ""
    # The spec.regionDescription line (indent 2, trailing newline) or "".
    region_description: str = ""
    # The spec.globalExtraConfig block (indent 2, trailing newline) or "".
    global_extra_config: str = ""
    # The spec.errorTracking block (indent 2, trailing newline) or "".
    error_tracking: str = ""
    # The spec.korc.serviceRegistrations block (indent 4, trailing newline) or "".
    service_registrations: str = ""
    # The spec.namespaceAssignments block (indent 2, trailing newline) or "".
    namespace_assignments: str = ""
    # The spec.korc.adminCredential.passwordSecretRef.name value.
    korc_password_secret: str = "external-admin"

    def render(self) -> str:
        body = SCAFFOLD.format(
            name=self.name,
            release=self.release,
            image_pull_policy=self.image_pull_policy,
            region=self.region,
            region_description=self.region_description,
            global_extra_config=self.global_extra_config,
            error_tracking=self.error_tracking,
            infrastructure=self.infrastructure,
            keystone=self.keystone,
            horizon=self.horizon,
            glance=self.glance,
            placement=self.placement,
            barbican=self.barbican,
            neutron=self.neutron,
            cinder=self.cinder,
            nova=self.nova,
            sizing=self.sizing,
            certificate_authority=self.certificate_authority,
            api_tls=self.api_tls,
            namespace_assignments=self.namespace_assignments,
            service_registrations=self.service_registrations,
            korc_password_secret=self.korc_password_secret,
        )
        comment_lines = "".join(f"# {line}\n" for line in self.comment.splitlines())
        return LICENSE_HEADER + comment_lines + body


FIXTURES: tuple[Fixture, ...] = (
    # --- create-rejection matrix (Test: c5c3-invalid-cr) ---
    Fixture(
        filename="19-federation-proxy-image-in-external.yaml",
        comment=(
            "services.keystone.federationProxyImage in External mode violates the CEL rule:\n"
            "no Keystone workload is deployed, so there is no sidecar to image."
        ),
        name="cp-external-proxy-image",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
            "      federationProxyImage:\n"
            "        repository: ghcr.io/c5c3/keystone-federation-proxy\n"
            "        tag: dev\n"
        ),
    ),
    Fixture(
        filename="20-horizon-public-endpoint-not-a-url.yaml",
        comment=(
            "services.horizon.publicEndpoint with a non-http(s) scheme violates the CRD\n"
            "pattern. Keystone matches the derived WebSSO origin verbatim, so an\n"
            "unusable endpoint could never match any dashboard."
        ),
        name="cp-horizon-bad-endpoint",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      publicEndpoint: ftp://horizon.example.com\n"
        ),
    ),
    Fixture(
        filename="21-horizon-gateway-hostname-wildcard.yaml",
        comment=(
            "services.horizon.gateway.hostname must be a concrete DNS name. Gateway API\n"
            "permits a wildcard here, but the reconciler derives the WebSSO origin from it\n"
            "and Keystone compares that origin verbatim, so a wildcard would match no\n"
            "dashboard and silently break every federated login."
        ),
        name="cp-horizon-wildcard-gateway",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      gateway:\n"
            "        hostname: '*.example.com'\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
        ),
    ),
    Fixture(
        filename="22-horizon-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.horizon.publicEndpoint must name the same host as\n"
            "services.horizon.gateway.hostname. Django derives the WebSSO origin it sends\n"
            "from the request Host header — i.e. from the gateway hostname — and Keystone\n"
            "compares it verbatim, so a divergent host is rejected only AFTER the user has\n"
            "already entered their corporate credentials at the identity provider."
        ),
        name="cp-horizon-endpoint-host-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      gateway:\n"
            "        hostname: horizon.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
            "      publicEndpoint: https://dashboard.example.com\n"
        ),
    ),
    Fixture(
        filename="23-horizon-public-endpoint-with-query.yaml",
        comment=(
            "services.horizon.publicEndpoint must be a bare origin. The ^https?:// CRD\n"
            "pattern anchors only the prefix, so a query string is schema-legal — and the\n"
            "derived origin https://horizon.example.com?utm=1/auth/websso/ is accepted by\n"
            "Keystone's own trusted_dashboard validation and then matches nothing, failing\n"
            "every federated login after the user has authenticated at the identity\n"
            "provider. Only the webhook rejects it."
        ),
        name="cp-horizon-endpoint-with-query",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      publicEndpoint: https://horizon.example.com?utm=1\n"
        ),
    ),
    Fixture(
        filename="00-external-in-managed-explicit.yaml",
        comment="services.keystone.external set with explicit mode: Managed violates the CEL rule.",
        name="cp-external-in-managed",
        keystone=(
            "      mode: Managed\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="01-external-in-managed-unset.yaml",
        comment=(
            "services.keystone.external set with mode unset (defaults Managed)\n"
            "violates the CEL rule after the mode default is applied."
        ),
        name="cp-external-unset-mode",
        keystone=(
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="02-external-mode-without-external.yaml",
        comment="mode: External without the external block violates the CEL rule.",
        name="cp-external-no-block",
        keystone="      mode: External\n",
    ),
    Fixture(
        filename="03-external-with-infrastructure.yaml",
        comment=(
            "spec.infrastructure set in External mode without services.keystone.adoption is\n"
            "forbidden by the webhook (cross-field): only an adoption names the database and\n"
            "cache of an existing Keystone there."
        ),
        name="cp-external-with-infra",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="04-external-with-horizon.yaml",
        comment="services.horizon set in External mode is forbidden by the webhook (P2, cross-field).",
        name="cp-external-with-horizon",
        horizon="    horizon: {}\n",
    ),
    Fixture(
        filename="30-region-description-in-external.yaml",
        comment=(
            "spec.regionDescription set in External mode is forbidden by the webhook\n"
            "(cross-field): no Region CR is adopted against a pre-existing installation,\n"
            "so the description would be silently inert rather than applied."
        ),
        name="cp-external-region-description",
        region_description='  regionDescription: "Frankfurt DC2"\n',
    ),
    Fixture(
        filename="05-external-replicas.yaml",
        comment=(
            "spec.sizing.keystone.api.replicas is forbidden in External mode (webhook): no\n"
            "Keystone workload is deployed, so there is nothing to size."
        ),
        name="cp-external-replicas",
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        replicas: 3\n"
        ),
    ),
    Fixture(
        filename="06-external-image.yaml",
        comment="services.keystone.image is forbidden in External mode (CEL).",
        name="cp-external-image",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      image:\n"
            + "        repository: ghcr.io/c5c3/keystone\n"
            + '        tag: "2026.1"\n'
        ),
    ),
    Fixture(
        filename="07-external-policy-overrides.yaml",
        comment="services.keystone.policyOverrides is forbidden in External mode (CEL).",
        name="cp-external-policy",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      policyOverrides:\n"
            + "        rules:\n"
            + '          "identity:get_user": "role:admin"\n'
        ),
    ),
    Fixture(
        filename="08-external-rotation-interval.yaml",
        comment="services.keystone.rotationInterval is forbidden in External mode (CEL).",
        name="cp-external-rotation",
        keystone=VALID_EXTERNAL_KEYSTONE + "      rotationInterval: 24h\n",
    ),
    Fixture(
        filename="09-external-gateway.yaml",
        comment="services.keystone.gateway is forbidden in External mode (CEL).",
        name="cp-external-gateway",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      gateway:\n"
            + "        parentRef:\n"
            + "          name: openstack-gw\n"
            + "        hostname: keystone.example.com\n"
        ),
    ),
    Fixture(
        filename="10-external-public-endpoint.yaml",
        comment="services.keystone.publicEndpoint is forbidden in External mode (CEL, P2).",
        name="cp-external-public",
        keystone=VALID_EXTERNAL_KEYSTONE + "      publicEndpoint: https://keystone.example.com/v3\n",
    ),
    Fixture(
        filename="11-external-authurl-missing.yaml",
        comment="external without authURL violates the CRD required-field check.",
        name="cp-external-no-authurl",
        keystone=(
            "      mode: External\n"
            "      external: {}\n"
        ),
    ),
    Fixture(
        filename="12-external-authurl-not-url.yaml",
        comment="external.authURL without an http(s) scheme violates the CRD pattern.",
        name="cp-external-bad-authurl",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: keystone.example.com\n"
        ),
    ),
    Fixture(
        filename="13-external-endpoint-type-invalid.yaml",
        comment="external.endpointType outside the enum violates the CRD enum.",
        name="cp-external-bad-endpoint",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
            "        endpointType: gopher\n"
        ),
    ),
    Fixture(
        filename="14-external-cabundle-empty-name.yaml",
        comment="external.caBundleSecretRef.name empty violates the SecretRefSpec MinLength marker.",
        name="cp-external-empty-ca",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
            "        caBundleSecretRef:\n"
            '          name: ""\n'
        ),
    ),
    # Catalog stewardship (still the create-rejection matrix). The numbering picks
    # up at 19 because 15-18 were already taken by the transition waves below.
    Fixture(
        filename="29-external-catalog-identity-service-name-invalid.yaml",
        comment=(
            "external.catalog.identityServiceName carrying a comma is rejected (CRD\n"
            "pattern): it is cast to K-ORC's OpenStackName on the Service import\n"
            "filter, whose own pattern is ^[^,]+$."
        ),
        name="cp-external-catalog-bad-identity-name",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "        catalog:\n"
            + "          identityServiceName: keystone,v3\n"
        ),
    ),
    # Per-service dedicated backing services (still the create-rejection matrix).
    Fixture(
        filename="35-dedicated-in-external.yaml",
        comment=(
            "services.keystone.dedicatedBackingServices in External mode violates the CEL\n"
            "rule: an External ControlPlane provisions no backing services at all, so there\n"
            "is nothing to make dedicated."
        ),
        name="cp-dedicated-external",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      dedicatedBackingServices:\n"
            + "        cache:\n"
            + "          clusterRef:\n"
            + "            name: cp-dedicated-cache\n"
            + "          backend: dogpile.cache.pymemcache\n"
        ),
    ),
    Fixture(
        filename="36-dedicated-empty-block.yaml",
        comment=(
            "An empty dedicatedBackingServices block violates the CEL rule: it requests no\n"
            "backing-service class at all. Omit the block entirely to share the\n"
            "ControlPlane-wide instances (the default)."
        ),
        name="cp-dedicated-empty",
        keystone=(
            "      mode: Managed\n"
            "      dedicatedBackingServices: {}\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="37-dedicated-database-dynamic-credentials.yaml",
        comment=(
            "credentialsMode Dynamic on a DEDICATED database is rejected by the webhook: the\n"
            "OpenBao database engine carries one connection and one role per namespace,\n"
            "bootstrapped against the SHARED cluster, so no engine role can issue credentials\n"
            "for a dedicated instance — an admitted CR would wedge on an ExternalSecret that\n"
            "can never sync. The CRD CEL rule does not catch it (clusterRef IS set, so the\n"
            "Dynamic-requires-managed-mode rule passes)."
        ),
        name="cp-dedicated-dynamic",
        keystone=(
            "      mode: Managed\n"
            "      dedicatedBackingServices:\n"
            "        database:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-db\n"
            "          credentialsMode: Dynamic\n"
            "          database: keystone\n"
            "          secretRef:\n"
            "            name: keystone-db\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="38-dedicated-database-replicas-two.yaml",
        comment=(
            "A two-replica DEDICATED database is rejected by the webhook, exactly as a\n"
            "two-replica shared one is: the managed-MariaDB projection turns any replicas>1\n"
            "into a Galera cluster, and a two-node Galera cluster cannot hold a majority. The\n"
            "CRD marker only enforces Minimum=1, so the webhook is the enforcement point."
        ),
        name="cp-dedicated-replicas-two",
        keystone=(
            "      mode: Managed\n"
            "      dedicatedBackingServices:\n"
            "        database:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-db\n"
            "          database: keystone\n"
            "          secretRef:\n"
            "            name: keystone-db\n"
            "          replicas: 2\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="39-dedicated-clusterref-collision.yaml",
        comment=(
            "Two services' dedicated caches naming the same managed clusterRef are rejected\n"
            "by the webhook: both would resolve to a single Memcached child CR that the two\n"
            "projections then fight over, silently voiding the very isolation the opt-in\n"
            "exists for."
        ),
        name="cp-dedicated-collision",
        keystone="      mode: Managed\n" + VALID_DEDICATED_KEYSTONE,
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      dedicatedBackingServices:\n"
            "        cache:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-cache\n"
            "          backend: dogpile.cache.pymemcache\n"
        ),
    ),
    # --- per-service Glance (issue #672, still the create-rejection matrix) ---
    Fixture(
        filename="47-external-with-glance.yaml",
        comment=(
            "services.glance set in External mode is forbidden by the webhook (cross-field,\n"
            "mirrors services.horizon): Glance needs its own External-mode design. The glance\n"
            "block itself is valid, so the ONLY violation is the cross-field forbid."
        ),
        name="cp-external-with-glance",
        glance=VALID_GLANCE,
    ),
    Fixture(
        filename="48-glance-backends-empty.yaml",
        comment=(
            "services.glance.backends with no entry violates the CRD MinItems floor: an empty\n"
            "list projects no GlanceBackend, so Glance has no image store at all."
        ),
        name="cp-glance-backends-empty",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            "    glance:\n"
            "      backends: []\n"
        ),
    ),
    Fixture(
        filename="49-glance-two-defaults.yaml",
        comment=(
            "Two backends both setting isDefault violate the single-default CEL rule: the\n"
            "Glance default_backend would be ambiguous. The webhook mirrors the rule."
        ),
        name="cp-glance-two-defaults",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            "    glance:\n"
            "      backends:\n"
            "      - name: primary\n"
            "        type: S3\n"
            "        isDefault: true\n"
            "        s3:\n"
            "          endpoint: https://s3.example.com\n"
            "          bucket: images\n"
            "          credentialsSecretRef:\n"
            "            name: glance-s3-creds\n"
            "      - name: secondary\n"
            "        type: S3\n"
            "        isDefault: true\n"
            "        s3:\n"
            "          endpoint: https://s3-2.example.com\n"
            "          bucket: images2\n"
            "          credentialsSecretRef:\n"
            "            name: glance-s3-creds-2\n"
        ),
    ),
    Fixture(
        filename="50-glance-s3-block-missing.yaml",
        comment=(
            "A backend of type S3 without the s3 block violates the type/s3 union CEL rule:\n"
            "the driver parameters live in that block. The webhook mirrors the rule."
        ),
        name="cp-glance-s3-missing",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            "    glance:\n"
            "      backends:\n"
            "      - name: primary\n"
            "        type: S3\n"
            "        isDefault: true\n"
        ),
    ),
    Fixture(
        filename="51-glance-public-endpoint-not-a-url.yaml",
        comment=(
            "services.glance.publicEndpoint with a non-http(s) scheme violates the CRD\n"
            "pattern. The value is advertised verbatim as the public image catalog\n"
            "Endpoint, so an unusable scheme could never serve external clients."
        ),
        name="cp-glance-bad-endpoint",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=VALID_GLANCE + "      publicEndpoint: ftp://glance.example.com\n",
    ),
    Fixture(
        filename="52-glance-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.glance.publicEndpoint must name the same host as\n"
            "services.glance.gateway.hostname. The Gateway listener is what routes that\n"
            "hostname to the Glance API, so a divergent host advertises a catalog endpoint\n"
            "that never reaches it — and the value is projected into no child CR, so this\n"
            "webhook is the only gate on the URL every image client resolves."
        ),
        name="cp-glance-endpoint-host-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      gateway:\n"
            + "        hostname: glance.example.com\n"
            + "        parentRef:\n"
            + "          name: openstack-gw\n"
            + "      publicEndpoint: https://images.example.com\n"
        ),
    ),
    Fixture(
        filename="53-glance-public-endpoint-with-query.yaml",
        comment=(
            "services.glance.publicEndpoint must be a bare origin. The ^https?:// pattern\n"
            "anchors only the prefix, so a query string is schema-legal — and since the\n"
            "Glance API is served at the root, clients append the API path to the catalog\n"
            "endpoint and 404 on every image call."
        ),
        name="cp-glance-endpoint-with-query",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=VALID_GLANCE + "      publicEndpoint: https://glance.example.com?utm=1\n",
    ),
    # --- per-service databaseCredentialsMode override (issue #683, still the
    #     create-rejection matrix) ---
    Fixture(
        filename="54-keystone-credentials-mode-override-in-external.yaml",
        comment=(
            "services.keystone.databaseCredentialsMode in External mode violates the CEL\n"
            "rule: no managed database is provisioned, so there is no credentials mode to\n"
            "override. A Static value is otherwise valid, so the ONLY violation is the\n"
            "External-mode forbid."
        ),
        name="cp-external-credentials-mode",
        keystone=VALID_EXTERNAL_KEYSTONE + "      databaseCredentialsMode: Static\n",
    ),
    Fixture(
        filename="55-keystone-override-dynamic-on-dedicated.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on the Keystone service is rejected by the\n"
            "webhook when Keystone declares a DEDICATED database: the override retargets the\n"
            "shared database this service does not use, and a dedicated database is\n"
            "Static-only. The CRD Enum admits the value (Static|Dynamic) and no CEL rule\n"
            "spans the dedicated block, so the webhook is the enforcement point."
        ),
        name="cp-override-dynamic-dedicated-ks",
        keystone=(
            "      mode: Managed\n"
            "      databaseCredentialsMode: Dynamic\n"
            "      dedicatedBackingServices:\n"
            "        database:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-db\n"
            "          database: keystone\n"
            "          secretRef:\n"
            "            name: keystone-db\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="56-glance-override-dynamic-on-dedicated.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on the Glance service is rejected by the webhook\n"
            "when Glance declares a DEDICATED database, mirroring the Keystone case: the\n"
            "override retargets the shared database this service does not use, and a\n"
            "dedicated database is Static-only. The defaulting webhook injects the glance\n"
            "service account, so the only violation is the credentials-mode override."
        ),
        name="cp-override-dynamic-dedicated-gl",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            "    glance:\n"
            "      databaseCredentialsMode: Dynamic\n"
            "      backends:\n"
            "      - name: primary\n"
            "        type: S3\n"
            "        isDefault: true\n"
            "        s3:\n"
            "          endpoint: https://s3.example.com\n"
            "          bucket: images\n"
            "          credentialsSecretRef:\n"
            "            name: glance-s3-creds\n"
            "      dedicatedBackingServices:\n"
            "        database:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-db\n"
            "          database: glance\n"
            "          secretRef:\n"
            "            name: glance-db\n"
        ),
    ),
    Fixture(
        filename="57-override-dynamic-on-brownfield.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on a service using the SHARED database is\n"
            "rejected by the webhook when that shared database is brownfield (host set, no\n"
            "clusterRef), mirroring the commonv1 Dynamic-requires-clusterRef contract one\n"
            "level up: the dynamic engine issues per-tenant DB users only against a cluster\n"
            "the operator provisions. The CRD Enum admits the value and the keystone CEL rule\n"
            "forbids the field only in External mode, so the webhook is the enforcement point."
        ),
        name="cp-override-dynamic-brownfield",
        keystone=(
            "      mode: Managed\n"
            "      databaseCredentialsMode: Dynamic\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- transition wave C: shared -> dedicated (Test: c5c3-invalid-cr-shared-to-dedicated) ---
    Fixture(
        filename="40-transition-base-shared.yaml",
        comment=(
            "Accepted base for the shared->dedicated transition test: a Managed ControlPlane\n"
            "whose Keystone service shares the ControlPlane-wide backing services (the\n"
            "default — no dedicatedBackingServices block)."
        ),
        name="cp-transition-c",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="41-transition-to-dedicated.yaml",
        comment=(
            "UPDATE of the accepted shared base onto dedicated backing services is rejected:\n"
            "the flip would re-point the consuming child's (immutable) database fields at a\n"
            "different instance while the previously-provisioned one keeps running with the\n"
            "data still on it. The freeze is webhook-only — no CEL transition rule — so a\n"
            "later transition feature can relax it to a gated migration."
        ),
        name="cp-transition-c",
        keystone="      mode: Managed\n" + VALID_DEDICATED_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    # --- per-service namespaces (issue #646) ---
    Fixture(
        filename="42-namespace-in-external-mode.yaml",
        comment=(
            "services.keystone.namespace in External mode violates the CEL rule: without\n"
            "services.keystone.adoption no Keystone workload runs there or ever will."
        ),
        name="cp-external-namespace",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
            "      namespace:\n"
            "        name: identity\n"
        ),
    ),
    Fixture(
        filename="43-namespace-lifecycle-conflict.yaml",
        comment=(
            "Two services co-located in ONE namespace must agree on its lifecycle. They share\n"
            "that namespace's backing services and its tenant store, so they cannot disagree\n"
            "on whether the operator owns it: the Managed declaration would have the teardown\n"
            "delete the namespace the External one declared untouchable."
        ),
        name="cp-ns-lifecycle-conflict",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: shared-services\n"
            "        lifecycle: Managed\n"
        ),
        horizon=(
            "    horizon:\n"
            "      namespace:\n"
            "        name: shared-services\n"
            "        lifecycle: External\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- transition wave D: namespace assignment freeze (Test: c5c3-invalid-cr-namespace-freeze) ---
    Fixture(
        filename="44-transition-base-namespaced.yaml",
        comment=(
            "Accepted base for the namespace-assignment freeze test: a Managed ControlPlane\n"
            "whose Keystone service is placed in a pre-existing namespace it does not own.\n"
            "The External lifecycle is deliberate — the operator never creates that\n"
            "namespace, so the CR parks on NamespacesReady=False/NamespaceNotFound and\n"
            "provisions nothing, leaving no side effects for the rejection step to clean up."
        ),
        name="cp-transition-d",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: invalid-cr-preexisting\n"
            "        lifecycle: External\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="45-transition-remove-namespace.yaml",
        comment=(
            "UPDATE dropping the namespace assignment from the accepted base is rejected: the\n"
            "assignment is create-only. Moving a live service across namespaces would leave\n"
            "its backing services, its secret store, and every OpenBao path scoped to the old\n"
            "namespace behind with no migration path. namespace is explicitly nulled, not\n"
            "merely omitted: Chainsaw applies an UPDATE as an RFC 7386 JSON merge patch, so\n"
            "an omitted block would simply be retained and the update would be admitted."
        ),
        name="cp-transition-d",
        keystone=(
            "      mode: Managed\n"
            "      namespace: null\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- transition wave A: Managed -> External (Test: c5c3-invalid-cr-managed-to-external) ---
    Fixture(
        filename="15-transition-base-managed.yaml",
        comment=(
            "Accepted base for the Managed->External transition test: a brownfield,\n"
            "keystone-unset (staged-adoption) ControlPlane — not External, so\n"
            "infrastructure is required and present."
        ),
        name="cp-transition-a",
        keystone="",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="16-transition-to-external.yaml",
        comment=(
            "UPDATE of the accepted base to a valid External shape is rejected outright:\n"
            "adopting an existing installation must be a fresh External-mode ControlPlane."
        ),
        name="cp-transition-a",
    ),
    # --- transition wave B: External -> Managed (Test: c5c3-invalid-cr-external-to-managed) ---
    Fixture(
        filename="17-transition-base-external.yaml",
        comment=(
            "Accepted base for the External->Managed transition test: the issue's minimal\n"
            "External sketch CR (mode + external.authURL + passwordSecretRef, no\n"
            "infrastructure). Doubles as the sketch-CR acceptance proof."
        ),
        name="cp-transition-b",
    ),
    Fixture(
        filename="18-transition-to-managed.yaml",
        comment=(
            "UPDATE of the accepted External base to a Managed shape without\n"
            "services.keystone.adoption is rejected: the switch requires the adoption block\n"
            "and a validated attach. external is explicitly nulled, not merely omitted:\n"
            "Chainsaw applies an UPDATE as an RFC 7386 JSON merge patch, so an omitted\n"
            "external would be RETAINED from the External base and trip the intra-struct\n"
            "CEL rule (external forbidden in Managed mode) at CRD validation, before the\n"
            "validating webhook's transition gate ever runs. Nulling external removes the\n"
            "block, yielding the clean Managed shape whose only remaining violation is the\n"
            "External->Managed transition the webhook rejects as requiring\n"
            "services.keystone.adoption and a validated attach."
        ),
        name="cp-transition-b",
        keystone=(
            "      mode: Managed\n"
            "      external: null\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- freeform extraConfig admission (issue #704, create-rejection matrix) ---
    Fixture(
        filename="58-global-extraconfig-unknown-option.yaml",
        comment=(
            "spec.globalExtraConfig sets an unknown option (providr, a typo of the\n"
            "keystone [token] provider option) in a known section: rejected by the webhook\n"
            "because it is absent from the keystone 2026.1 option catalog. The finding is\n"
            "attributed back to the global block that carried it, so the message names\n"
            "spec.globalExtraConfig[token][providr]."
        ),
        name="cp-global-extraconfig-unknown",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        global_extra_config=(
            "  globalExtraConfig:\n"
            "    token:\n"
            "      providr: fernet\n"
        ),
    ),
    Fixture(
        filename="59-glance-extraconfig-unknown-option.yaml",
        comment=(
            "services.glance.extraConfig sets an unknown option (default_backend_typo) in\n"
            "the known [glance_store] section: rejected by the webhook because it is absent\n"
            "from the glance 2026.1 option catalog. The rest of the glance block is valid, so\n"
            "the ONLY violation is the per-service catalog check."
        ),
        name="cp-glance-extraconfig-unknown",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      extraConfig:\n"
            + "        glance_store:\n"
            + "          default_backend_typo: rbd\n"
        ),
    ),
    Fixture(
        filename="60-keystone-extraconfig-in-external.yaml",
        comment=(
            "services.keystone.extraConfig in External mode violates the CEL rule: no\n"
            "Keystone workload is deployed, so there is no child config the merged block\n"
            "would project. The value is otherwise a shape-valid INI block, so the ONLY\n"
            "violation is the External-mode forbid."
        ),
        name="cp-external-extraconfig",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      extraConfig:\n"
            + "        DEFAULT:\n"
            + '          debug: "true"\n'
        ),
    ),
    Fixture(
        filename="61-horizon-extraconfig-secret-key.yaml",
        comment=(
            "SECRET_KEY in services.horizon.extraConfig is forbidden by the webhook\n"
            "(Family A, unconditional): it is managed via services.horizon.secretKeyRef, and\n"
            "an override in extraConfig would collide with the operator-projected Django\n"
            "session key."
        ),
        name="cp-horizon-extraconfig-secret-key",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      extraConfig:\n"
            "        SECRET_KEY: hunter2\n"
        ),
    ),
    Fixture(
        filename="62-glance-importfiltering-allow-and-deny-hosts.yaml",
        comment=(
            "services.glance.importFiltering sets allowedHosts AND disallowedHosts, which\n"
            "violates the CEL mutual-exclusivity rule: glance evaluates the deny-list only\n"
            "while the allow-list is empty, so the deny-list would be silently dropped. The\n"
            "rest of the glance block is valid, so the ONLY violation is the host pair."
        ),
        name="cp-glance-importfiltering-hosts",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      importFiltering:\n"
            + "        allowedHosts:\n"
            + "        - mirror.example.com\n"
            + "        disallowedHosts:\n"
            + "        - 169.254.169.254\n"
        ),
    ),
    Fixture(
        filename="63-glance-staging-sizelimit-zero.yaml",
        comment=(
            "services.glance.staging.sizeLimit of 0 is rejected by the validating webhook,\n"
            "which reuses the glance module's exported validator: a resource.Quantity\n"
            "renders as x-kubernetes-int-or-string in the CRD schema, which carries no\n"
            "Minimum marker, so admission is the sole gate against an unusable\n"
            "scratch-volume bound — a 1Mi floor, since the schema pattern also admits\n"
            "the sub-byte milli suffix (`100m` for `100Mi`). The rest of the glance\n"
            "block is valid, so the ONLY violation is the size limit."
        ),
        name="cp-glance-staging-sizelimit",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      staging:\n"
            + "        sizeLimit: 0\n"
        ),
    ),
    Fixture(
        filename="64-glance-imagecache-sizelimit-zero.yaml",
        comment=(
            "services.glance.imageCache.sizeLimit of 0 is rejected by the validating\n"
            "webhook, which reuses the glance module's exported validator: a\n"
            "resource.Quantity renders as x-kubernetes-int-or-string in the CRD schema,\n"
            "which carries no Minimum marker, so admission is the sole gate against an\n"
            "unusable cache bound — a 1Mi floor, since the schema pattern also admits\n"
            "the sub-byte milli suffix (`100m` for `100Mi`). The rest of the glance\n"
            "block is valid, so the ONLY violation is the size limit."
        ),
        name="cp-glance-imagecache-sizelimit",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      imageCache:\n"
            + "        sizeLimit: 0\n"
        ),
    ),
    Fixture(
        filename="65-glance-importplugins-inject-key-colon.yaml",
        comment=(
            "services.glance.importPlugins.injectMetadata.properties carries a property\n"
            "name with a colon, rejected by the validating webhook through the glance\n"
            "module's exported ValidateImportPlugins. A map key has no CRD schema\n"
            "counterpart, so admission is the sole gate on this one: the rendered\n"
            "[inject_metadata_properties] inject value is an oslo Dict whose parser\n"
            "splits each pair on the first colon, so the name would be truncated there\n"
            "and its remainder injected as part of the value. The rest of the glance\n"
            "block is valid, so the ONLY violation is the property name."
        ),
        name="cp-glance-importplugins-inject-colon",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      importPlugins:\n"
            + "        injectMetadata:\n"
            + "          properties:\n"
            + '            "hw:disk_bus": virtio\n'
        ),
    ),
    # --- per-service Placement (still the create-rejection matrix) ---
    Fixture(
        filename="66-external-with-placement.yaml",
        comment=(
            "services.placement set in External mode is forbidden by the webhook (cross-field,\n"
            "mirrors services.glance): Placement needs its own External-mode design. Every\n"
            "ServicePlacementSpec field is optional, so the empty block is valid and the ONLY\n"
            "violation is the cross-field forbid."
        ),
        name="cp-external-with-placement",
        placement="    placement: {}\n",
    ),
    Fixture(
        filename="67-placement-public-endpoint-not-a-url.yaml",
        comment=(
            "services.placement.publicEndpoint with a non-http(s) scheme violates the CRD\n"
            "pattern. The value is advertised verbatim as the public placement catalog\n"
            "Endpoint, so an unusable scheme could never serve the compute services that\n"
            "place their allocations through it."
        ),
        name="cp-placement-bad-endpoint",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        placement=(
            "    placement:\n"
            "      publicEndpoint: ftp://placement.example.com\n"
        ),
    ),
    Fixture(
        filename="68-placement-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.placement.publicEndpoint must name the same host as\n"
            "services.placement.gateway.hostname. The Gateway listener is what routes that\n"
            "hostname to the Placement API, so a divergent host advertises a catalog endpoint\n"
            "that never reaches it. The value is projected into no child CR, so this webhook\n"
            "is the only gate on the URL every compute service resolves to place its\n"
            "allocations."
        ),
        name="cp-placement-endpoint-host-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        placement=(
            "    placement:\n"
            "      gateway:\n"
            "        hostname: placement.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
            "      publicEndpoint: https://allocations.example.com\n"
        ),
    ),
    Fixture(
        filename="69-placement-override-dynamic-on-dedicated.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on the Placement service is rejected by the\n"
            "webhook when Placement declares a DEDICATED database, mirroring the Keystone and\n"
            "Glance cases: the override retargets the shared database this service does not\n"
            "use, and a dedicated database is Static-only. The defaulting webhook injects the\n"
            "placement service account, so the only violation is the credentials-mode override."
        ),
        name="cp-override-dynamic-dedicated-pl",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        placement=(
            "    placement:\n"
            "      databaseCredentialsMode: Dynamic\n"
            "      dedicatedBackingServices:\n"
            "        database:\n"
            "          clusterRef:\n"
            "            name: cp-dedicated-db\n"
            "          database: placement\n"
            "          secretRef:\n"
            "            name: placement-db\n"
        ),
    ),
    # --- per-service Barbican (still the create-rejection matrix). Every
    #     ControlPlane name below stays at or under 34 characters: the projected
    #     Barbican child is "{cp}-barbican", and the Barbican CRD caps its own
    #     metadata.name at 43. ---
    Fixture(
        filename="70-external-with-barbican.yaml",
        comment=(
            "services.barbican set in External mode is forbidden by the webhook (cross-field,\n"
            "mirrors services.glance and services.placement): Barbican needs its own\n"
            "External-mode design. The barbican block is the minimal valid one (a dedicated\n"
            "secret store), so the ONLY violation is the cross-field forbid."
        ),
        name="cp-external-with-barbican",
        barbican=VALID_BARBICAN,
    ),
    Fixture(
        filename="71-barbican-secret-store-both-modes.yaml",
        comment=(
            "services.barbican.secretStore setting BOTH dedicated and external violates the\n"
            "type-level CEL union rule: the two modes address different servers with\n"
            "different credentials, so a block naming both leaves the projection no way to\n"
            "tell which server barbican writes its secret material to. The external block is\n"
            "itself valid, so the ONLY violation is the union."
        ),
        name="cp-barbican-store-both",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            "    barbican:\n"
            "      secretStore:\n"
            "        dedicated: {}\n"
            "        external:\n"
            "          url: https://openbao.example.com:8200\n"
            "          credentialsSecretRef:\n"
            "            name: barbican-approle\n"
        ),
    ),
    Fixture(
        filename="72-barbican-secret-store-no-mode.yaml",
        comment=(
            "services.barbican.secretStore naming NEITHER mode violates the same CEL union\n"
            "rule from the other side. A Barbican with no store attached parks on\n"
            "SecretStoresReady=False/NoDefaultSecretStore for as long as it exists, so the\n"
            "block would only ever project a child that can never reach Ready. The webhook\n"
            "mirrors the rule for an API server old enough to skip x-kubernetes-validations."
        ),
        name="cp-barbican-store-neither",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            "    barbican:\n"
            "      secretStore: {}\n"
        ),
    ),
    Fixture(
        filename="73-barbican-external-store-plaintext-url.yaml",
        comment=(
            "services.barbican.secretStore.external.url without an https scheme violates the\n"
            "CRD pattern (^https://), which is stricter than the ^https?:// the endpoint\n"
            "fields carry: the operator's AppRole login and every secret barbican stores\n"
            "travel this URL, so a plaintext scheme would put the role ID, the secret ID, and\n"
            "the keys and certificates the service exists to protect on the wire in the\n"
            "clear. The webhook mirrors the pattern."
        ),
        name="cp-barbican-store-plaintext-url",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            "    barbican:\n"
            "      secretStore:\n"
            "        external:\n"
            "          url: http://openbao.example.com:8200\n"
            "          credentialsSecretRef:\n"
            "            name: barbican-approle\n"
        ),
    ),
    Fixture(
        filename="74-barbican-external-store-empty-credentials-name.yaml",
        comment=(
            "services.barbican.secretStore.external.credentialsSecretRef.name empty violates\n"
            "the SecretNameRefSpec MinLength marker, mirroring the keystone caBundleSecretRef\n"
            "fixture: the external store authenticates with the AppRole credentials that\n"
            "Secret holds, so an unnamed reference resolves to nothing. Schema validation runs\n"
            "before the validating webhook, so the marker is what rejects this CR and the\n"
            "chainsaw step anchors on its message; the webhook mirrors the rule for callers\n"
            "that bypass the schema."
        ),
        name="cp-barbican-store-empty-creds",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            "    barbican:\n"
            "      secretStore:\n"
            "        external:\n"
            "          url: https://openbao.example.com:8200\n"
            "          credentialsSecretRef:\n"
            '            name: ""\n'
        ),
    ),
    Fixture(
        filename="75-barbican-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.barbican.publicEndpoint must name the same host as\n"
            "services.barbican.gateway.hostname. The Gateway listener is what routes that\n"
            "hostname to the Barbican API, so a divergent host advertises a catalog endpoint\n"
            "that never reaches it. The value is projected into no child CR, so this webhook\n"
            "is the only gate on the URL every client resolves to store and read its secret\n"
            "material. The endpoint keeps the https scheme the gateway rule also demands, so\n"
            "the ONLY violation is the host."
        ),
        name="cp-barbican-endpoint-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            VALID_BARBICAN
            + "      gateway:\n"
            + "        hostname: barbican.example.com\n"
            + "        parentRef:\n"
            + "          name: openstack-gw\n"
            + "      publicEndpoint: https://secrets.example.com\n"
        ),
    ),
    Fixture(
        filename="76-barbican-override-dynamic-on-dedicated.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on the Barbican service is rejected by the\n"
            "webhook when Barbican declares a DEDICATED database, mirroring the keystone,\n"
            "glance, and placement twins: the override retargets the shared database this\n"
            "service does not use, and a dedicated database is Static-only. The defaulting\n"
            "webhook injects the barbican service account, so the only violation is the\n"
            "credentials-mode override."
        ),
        name="cp-override-dynamic-dedicated-bn",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            VALID_BARBICAN
            + "      databaseCredentialsMode: Dynamic\n"
            + "      dedicatedBackingServices:\n"
            + "        database:\n"
            + "          clusterRef:\n"
            + "            name: cp-dedicated-db\n"
            + "          database: barbican\n"
            + "          secretRef:\n"
            + "            name: barbican-db\n"
        ),
    ),
    # --- per-service Neutron (still the create-rejection matrix). Every
    #     ControlPlane name below stays at or under 32 characters, except the one
    #     fixture that pins the bound: the projected Neutron child is
    #     "{cp}-neutron" and the Neutron CRD caps its own metadata.name at 40.
    #     The numbering runs 96-99 and then fills 24-26, three of the gaps left
    #     below the two-digit ceiling every fixture filename sits under. ---
    Fixture(
        filename="96-external-with-neutron.yaml",
        comment=(
            "services.neutron set in External mode is forbidden by the webhook (cross-field,\n"
            "mirroring its glance, placement and barbican siblings): Neutron needs its own\n"
            "External-mode design. The neutron block is the minimal valid one (a reference to\n"
            "the OVNCentral the child programs), so the ONLY violation is the cross-field\n"
            "forbid, and the chainsaw step anchors on `forbidden when services.keystone.mode\n"
            "is External`."
        ),
        name="cp-external-with-neutron",
        neutron=VALID_NEUTRON,
    ),
    Fixture(
        filename="97-neutron-without-messaging.yaml",
        comment=(
            "spec.infrastructure.messaging is required as soon as services.neutron is set,\n"
            "and the webhook is the only layer that can say so: the Neutron CRD requires\n"
            "spec.messaging and the ControlPlane derives the child's transport URL from the\n"
            "shared bus, so a ControlPlane declaring the network service without a bus would\n"
            "project a child its own admission rejects on every pass. The infrastructure block\n"
            "is the brownfield one every Managed fixture carries, minus the messaging entry, so\n"
            "the missing bus is the only violation and the step anchors on `is required when\n"
            "services.neutron is set`."
        ),
        name="cp-neutron-no-messaging",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        neutron=VALID_NEUTRON,
    ),
    Fixture(
        filename="98-neutron-ovn-centralref-name-empty.yaml",
        comment=(
            "services.neutron.ovn.centralRef.name is empty. The ML2/OVN mechanism driver\n"
            "writes every network, subnet and port into that central's Northbound database, so\n"
            "a reference naming no OVNCentral leaves the child no database to program. The\n"
            "field carries MinLength=1, which rejects the CR at the CRD schema layer before\n"
            "the webhook mirror in validateNeutron runs, so the chainsaw step anchors on the\n"
            "API server's marker message rather than the webhook's."
        ),
        name="cp-neutron-empty-central-name",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            "    neutron:\n"
            "      ovn:\n"
            "        centralRef:\n"
            '          name: ""\n'
        ),
    ),
    Fixture(
        filename="99-neutron-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.neutron.publicEndpoint must name the same host as\n"
            "services.neutron.gateway.hostname (webhook-only). The Gateway listener is what\n"
            "routes that hostname to the Neutron API, so a divergent host advertises a catalog\n"
            "endpoint that never reaches it. The value is projected into no child CR, so this\n"
            "webhook is the only gate on the URL every client resolves to create its networks,\n"
            "subnets and ports. The endpoint keeps the https scheme the gateway rule also\n"
            "demands, so the ONLY violation is the host and the step anchors on `must equal\n"
            "services.neutron.gateway.hostname`."
        ),
        name="cp-neutron-endpoint-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      gateway:\n"
            + "        hostname: neutron.example.com\n"
            + "        parentRef:\n"
            + "          name: openstack-gw\n"
            + "      publicEndpoint: https://other.example.com\n"
        ),
    ),
    Fixture(
        filename="24-neutron-override-dynamic-on-dedicated.yaml",
        comment=(
            "databaseCredentialsMode Dynamic on the Neutron service is rejected by the webhook\n"
            "when Neutron declares a DEDICATED database, mirroring the keystone, glance,\n"
            "placement and barbican twins: the override retargets the shared database this\n"
            "service does not use, and a dedicated database is Static-only. The defaulting\n"
            "webhook materializes that dedicated database's own Static mode, so the only\n"
            "violation is the service-level override and the step anchors on `not supported as\n"
            "an override on a service with a dedicated database`."
        ),
        name="cp-override-dynamic-dedicated-nn",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      databaseCredentialsMode: Dynamic\n"
            + "      dedicatedBackingServices:\n"
            + "        database:\n"
            + "          clusterRef:\n"
            + "            name: cp-dedicated-db\n"
            + "          database: neutron\n"
            + "          secretRef:\n"
            + "            name: neutron-db\n"
        ),
    ),
    Fixture(
        filename="25-placed-neutron-unpublished.yaml",
        comment=(
            "A placed CATALOG service must advertise a publicEndpoint or a gateway\n"
            "(webhook-only), the rule the placed-Glance fixture pins for the image service and\n"
            "this one for the network service: what the ControlPlane registers for an\n"
            "unpublished Neutron is its in-cluster Service DNS name, which resolves nowhere\n"
            "outside the cluster Neutron runs on, so every client that reads the catalog from\n"
            "anywhere else gets an address it cannot connect to. The namespace block is\n"
            "present, so the co-requisite rule of the same validator stays silent and the step\n"
            "anchors on `one of publicEndpoint or gateway is required when targetClusterRef is\n"
            "set`. Keystone stays unplaced in the ControlPlane's own namespace, which the\n"
            "co-location rule does not compare against Neutron's; it is published all the same,\n"
            "because a service placed away from Keystone reaches it over the public URL."
        ),
        name="cp-placed-neutron-unpublished",
        keystone=(
            "      mode: Managed\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      namespace:\n"
            + "        name: network\n"
            + "      targetClusterRef:\n"
            + "        name: edge\n"
        ),
    ),
    Fixture(
        filename="26-neutron-name-too-long.yaml",
        comment=(
            "metadata.name is 33 characters, so the Neutron child this ControlPlane projects\n"
            "would be named \"{cp}-neutron\" at 41 — one over the 40 the Neutron CRD admits,\n"
            "because its ovn-db-sync CronJob appends a 12-character suffix and Kubernetes caps\n"
            "CronJob names at 52. The webhook rejects the ControlPlane up front (a create-only\n"
            "rule, since metadata.name is immutable): admitted, it would fail to apply the\n"
            "child on every pass, with NeutronReady stuck False and no recovery short of\n"
            "recreating the whole control plane. The step anchors on the sentence the\n"
            "webhook renders: `the projected Neutron child CR name would be 41 characters`."
        ),
        name="cp-neutron-name-is-thirty-three-x",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=VALID_NEUTRON,
    ),
    Fixture(
        filename="27-neutron-ovn-central-foreign-namespace.yaml",
        comment=(
            "services.neutron.ovn.centralRef.namespace names a namespace this ControlPlane\n"
            "neither owns nor claims through a services.<service>.namespace assignment\n"
            "(webhook-only). The reference is not read-only: the neutron-operator mirrors the\n"
            "named central's client Secret into the Neutron namespace, so admitting it would\n"
            "hand this plane a full mTLS identity for another plane's Northbound and\n"
            "Southbound databases. The fixture carries no metadata.namespace — Chainsaw runs\n"
            "each Test in an ephemeral one — so any namespace spelled out here is foreign, and\n"
            "the step anchors on `is neither this ControlPlane`."
        ),
        name="cp-neutron-foreign-central-ns",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            "    neutron:\n"
            "      ovn:\n"
            "        centralRef:\n"
            "          name: ovn\n"
            "          namespace: other-tenant\n"
        ),
    ),
    # --- per-service Cinder (still the create-rejection matrix). Every
    #     ControlPlane name below stays well under the 36 characters the
    #     projected "{cp}-cinder" child leaves, except the one fixture that pins
    #     the composed backend bound. The numbering fills 32, 33, 34 and 46, the
    #     four gaps left below the two-digit ceiling every fixture filename sits
    #     under. ---
    Fixture(
        filename="32-cinder-without-messaging.yaml",
        comment=(
            "spec.infrastructure.messaging is required as soon as services.cinder is set, and\n"
            "the webhook is the only layer that can say so: the Cinder CRD requires\n"
            "spec.messaging and the ControlPlane derives the child's transport URL from the\n"
            "shared bus, so a ControlPlane declaring the block-storage service without a bus\n"
            "would project a child its own admission rejects on every pass. The infrastructure\n"
            "block is the brownfield one every Managed fixture carries, minus the messaging\n"
            "entry, so the missing bus is the only violation and the step anchors on `is\n"
            "required when services.cinder is set`."
        ),
        name="cp-cinder-no-messaging",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        cinder=VALID_CINDER,
    ),
    Fixture(
        filename="33-cinder-backends-empty.yaml",
        comment=(
            "services.cinder.backends is empty. A Cinder with no volume backend accepts a\n"
            "volume request and leaves it in error, so the list carries MinItems=1 and the CR\n"
            "is rejected at the CRD schema layer, before the webhook mirror in\n"
            "validateCinderBackends runs. The step therefore anchors on the API server's\n"
            "marker message rather than the webhook's."
        ),
        name="cp-cinder-backends-empty",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            "    cinder:\n"
            "      backends: []\n"
        ),
    ),
    Fixture(
        filename="34-cinder-backend-name-too-long.yaml",
        comment=(
            "metadata.name is 29 characters and the backend name is 12, so the pair puts\n"
            "29 + 7 + 12 = 48 bytes into the <cinder>-<backend>-service-remove Job name, one\n"
            "over the 47 the CinderBackend webhook admits for metadata.name plus\n"
            "spec.cinderRef.name. The ControlPlane webhook rejects the pair up front: admitted,\n"
            "detaching that backend would fail on a Job name the apiserver refuses, and both\n"
            "names are immutable, so there is no recovery short of recreating the plane. The\n"
            "backend is otherwise the minimal valid NFS one, so the step anchors on\n"
            "`service-remove Job name` and `at or below 47`."
        ),
        name="cp-cinder-backend-bound-xxxxx",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            "    cinder:\n"
            "      backends:\n"
            "      - name: share-twelve\n"
            "        type: NFS\n"
            "        nfs:\n"
            "          server: nfs-server.openstack.svc.cluster.local\n"
            "          path: /volumes\n"
        ),
    ),
    Fixture(
        filename="46-cinder-barbican-endpoint-override.yaml",
        comment=(
            "[barbican] barbican_endpoint in services.cinder.extraConfig is forbidden by the\n"
            "ownership family as soon as services.barbican is declared: the ControlPlane\n"
            "projects the Cinder child's key manager from the Barbican child by naming\n"
            "convention, so an override points castellan at a key manager this plane never\n"
            "provisioned, and every encrypted volume is then written with, or read against,\n"
            "the wrong keys. The key is only Reported in the cinder registry, because a Cinder\n"
            "child on its own cannot tell a projected Barbican from a hand-configured one,\n"
            "which is why the fixture carries the barbican block too. The step anchors on\n"
            "`services.cinder.extraConfig[barbican][barbican_endpoint]`."
        ),
        name="cp-cinder-barbican-override",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        barbican=VALID_BARBICAN,
        cinder=(
            VALID_CINDER
            + "      extraConfig:\n"
            + "        barbican:\n"
            + "          barbican_endpoint: http://elsewhere:9311\n"
        ),
    ),
    Fixture(
        filename="28-region-description-too-long.yaml",
        comment=(
            "spec.regionDescription is 256 characters, one over the MaxLength=255 the\n"
            "field carries, which mirrors K-ORC's bound on\n"
            "RegionResourceSpec.Description: a longer value would be refused by the\n"
            "Region CR the ControlPlane adopts, once the ControlPlane itself had already\n"
            "been admitted. The marker is the whole enforcement by decision, with no\n"
            "webhook mirror, so the rejection at admission is the API server's own and\n"
            "the step anchors on the field name plus `Too long`."
        ),
        name="cp-region-description-too-long",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        region_description='  regionDescription: "' + "x" * 256 + '"\n',
    ),
    Fixture(
        filename="31-region-with-comma.yaml",
        comment=(
            "spec.region carrying a comma is rejected (CRD pattern): reconcileCatalog\n"
            "casts it to K-ORC's OpenStackName on the adopted Region CR, whose own\n"
            "pattern is ^[^,]+$. Admitting it here would wedge CatalogReady on a field\n"
            "that is immutable after create."
        ),
        name="cp-region-with-comma",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        region="  region: eu-de-1,dc2\n",
    ),
    # --- transition wave E: barbican secret-store addressing freeze
    #     (Test: c5c3-invalid-cr-barbican-store-freeze) ---
    Fixture(
        filename="77-transition-base-barbican-dedicated.yaml",
        comment=(
            "Accepted base for the barbican secret-store freeze test: a Managed ControlPlane\n"
            "whose Barbican service takes the dedicated secret store the operator provisions."
        ),
        name="cp-transition-e",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=VALID_BARBICAN,
    ),
    Fixture(
        filename="78-transition-barbican-store-to-external.yaml",
        comment=(
            "UPDATE of the accepted dedicated base onto an external store is rejected. The\n"
            "secret material barbican has already written lives on the server the current\n"
            "mode names, and the BarbicanSecretStore CRD freezes the instanceRef/server\n"
            "discriminator for exactly that reason. Without the ControlPlane-side freeze the\n"
            "reconciler would answer the drift by deleting and recreating the store against\n"
            "the new server, stranding that material together with the OpenBao instance, its\n"
            "raft volume, and its seal key. dedicated is explicitly nulled, not merely\n"
            "omitted: Chainsaw applies an UPDATE as an RFC 7386 JSON merge patch, so an\n"
            "omitted dedicated would be RETAINED from the base, and the resulting\n"
            "both-modes shape would trip the CEL union rule (exactly one of dedicated or\n"
            "external) at CRD validation, before the webhook's mode freeze ever runs."
        ),
        name="cp-transition-e",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=(
            "    barbican:\n"
            "      secretStore:\n"
            "        dedicated: null\n"
            "        external:\n"
            "          url: https://openbao.example.com:8200\n"
            "          credentialsSecretRef:\n"
            "            name: barbican-approle\n"
        ),
    ),
    # --- per-service target clusters (issue #840, create-rejection matrix) ---
    Fixture(
        filename="79-target-cluster-in-external-mode.yaml",
        comment=(
            "services.keystone.targetClusterRef in External mode violates the CEL rule: without\n"
            "services.keystone.adoption no Keystone workload runs there or ever will.\n"
            "The rest of the CR is the minimal External sketch, so the ref is the only\n"
            "violation."
        ),
        name="cp-external-target-cluster",
        keystone=(
            "      mode: External\n"
            "      external:\n"
            "        authURL: https://keystone.example.com/v3\n"
            "      targetClusterRef:\n"
            "        name: edge\n"
        ),
    ),
    Fixture(
        filename="80-target-cluster-empty-name.yaml",
        comment=(
            "services.keystone.targetClusterRef.name is empty. The shared\n"
            "TargetClusterRefSpec.Name carries MinLength=1, so a ref naming no cluster is\n"
            "rejected at the CRD schema layer before the webhook mirror in\n"
            "validation.TargetClusterRef runs. Everything else a placed service needs is\n"
            "present (a namespace of its own, a public endpoint), so the empty name is the\n"
            "only violation."
        ),
        name="cp-target-cluster-empty-name",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: identity\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
            "      targetClusterRef:\n"
            '        name: ""\n'
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="81-placed-service-without-namespace.yaml",
        comment=(
            "A placed service must declare a namespace of its own (webhook-only): every\n"
            "namespace maps to exactly one cluster and the ControlPlane's own stays on the\n"
            "local one, so a Keystone placed elsewhere without a namespace block would have\n"
            "its database, its tenant store, and its credential material provisioned in a\n"
            "namespace that lives on another cluster than the ref names. The publicEndpoint\n"
            "is set, so the reachability rule of the same validator stays silent and the\n"
            "missing namespace is the only violation."
        ),
        name="cp-placed-without-namespace",
        keystone=(
            "      mode: Managed\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
            "      targetClusterRef:\n"
            "        name: edge\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="82-placed-glance-unpublished.yaml",
        comment=(
            "A placed CATALOG service must advertise a publicEndpoint or a gateway\n"
            "(webhook-only): what the ControlPlane registers for an unpublished Glance is its\n"
            "in-cluster Service DNS name, which resolves nowhere outside the cluster Glance\n"
            "runs on, so every client that reads the catalog from anywhere else gets an\n"
            "address it cannot connect to. The namespace block is present, so the co-requisite\n"
            "rule of the same validator stays silent and the unreachable catalog entry is the\n"
            "only violation. Keystone stays unplaced in the ControlPlane's own namespace,\n"
            "which the co-location rule does not compare against Glance's; it is published\n"
            "all the same, because a service placed away from Keystone reaches it over the\n"
            "public URL."
        ),
        name="cp-placed-glance-unpublished",
        keystone=(
            "      mode: Managed\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      namespace:\n"
            + "        name: images\n"
            + "      targetClusterRef:\n"
            + "        name: edge\n"
        ),
    ),
    Fixture(
        filename="83-target-cluster-disagreement.yaml",
        comment=(
            "Two services co-located in ONE namespace must name the SAME target cluster. That\n"
            "namespace exists on exactly one cluster, together with the backing services, the\n"
            "tenant store, and the credential material scoped to it, so the services in it\n"
            "cannot disagree on which one it is. Both blocks are otherwise complete (the\n"
            "shared namespace with one lifecycle, a public endpoint each), so the\n"
            "disagreement is the only violation."
        ),
        name="cp-target-cluster-disagreement",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: shared-services\n"
            "        lifecycle: External\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
            "      targetClusterRef:\n"
            "        name: edge\n"
        ),
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      namespace:\n"
            + "        name: shared-services\n"
            + "        lifecycle: External\n"
            + "      publicEndpoint: https://glance.example.com\n"
            + "      targetClusterRef:\n"
            + "        name: core\n"
        ),
    ),
    Fixture(
        filename="86-placed-service-unpublished-keystone.yaml",
        comment=(
            "Keystone must advertise a publicEndpoint or a gateway as soon as ANOTHER\n"
            "service is placed on a target cluster (webhook-only). That service validates\n"
            "its tokens against Keystone and cannot resolve Keystone's in-cluster Service\n"
            "DNS name from another cluster, so the operator would project an EMPTY\n"
            "spec.keystoneEndpoint into the placed child — which the child's own CRD refuses\n"
            "(MinLength=1 plus ^https?://) on every pass, with nothing on the ControlPlane\n"
            "naming the field to fix. The per-service rule above only reaches a service\n"
            "carrying a ref of its OWN, so an unplaced Keystone falls outside it. Glance\n"
            "carries its namespace and its public endpoint, so the unpublished Keystone is\n"
            "the only violation."
        ),
        name="cp-glance-unpublished-keystone",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      namespace:\n"
            + "        name: images\n"
            + "      publicEndpoint: https://glance.example.com\n"
            + "      targetClusterRef:\n"
            + "        name: edge\n"
        ),
    ),
    Fixture(
        filename="87-placed-keystone-plaintext-endpoint.yaml",
        comment=(
            "Keystone's publicEndpoint must use https as soon as a cluster boundary\n"
            "separates Keystone from any service, here by placing Keystone itself\n"
            "(webhook-only). With nothing placed, that URL only feeds the Keystone bootstrap\n"
            "and the catalog's public identity row; across a boundary it becomes the auth_url\n"
            "the operator renders the admin password and every service-account password NEXT\n"
            "TO, and those credentials cross that boundary on every mint, re-mint and\n"
            "delivery. The ^https?:// pattern on the field admits http:// on purpose for the\n"
            "all-local case, so the scheme is checked here instead. Everything else a placed\n"
            "service needs is present, so the plaintext endpoint is the only violation."
        ),
        name="cp-placed-keystone-plaintext",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: identity\n"
            "      publicEndpoint: http://keystone.example.com:5000/v3\n"
            "      targetClusterRef:\n"
            "        name: edge\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- service-registration allowlist (still the create-rejection matrix) ---
    Fixture(
        filename="88-registration-namespace-invalid.yaml",
        comment=(
            "spec.korc.serviceRegistrations.allowedNamespaces[] outside the RFC-1123\n"
            "label shape is rejected (CRD items pattern): each entry names a Kubernetes\n"
            "namespace the registration gate admits KeystoneService CRs from, so a value\n"
            "no namespace can carry would sit in the allowlist admitting nothing."
        ),
        name="cp-registration-bad-namespace",
        service_registrations=(
            "    serviceRegistrations:\n"
            "      allowedNamespaces:\n"
            "      - Tenant_A\n"
        ),
    ),
    Fixture(
        filename="89-registration-namespace-duplicate.yaml",
        comment=(
            "A duplicate spec.korc.serviceRegistrations.allowedNamespaces entry is\n"
            "rejected by the apiserver's listType=set semantics. Consent is a set: a\n"
            "namespace listed twice cannot be admitted twice, and the duplicate would\n"
            "survive the edit that removes the entry an operator meant to revoke."
        ),
        name="cp-registration-duplicate-namespace",
        service_registrations=(
            "    serviceRegistrations:\n"
            "      allowedNamespaces:\n"
            "      - tenant-a\n"
            "      - tenant-a\n"
        ),
    ),
    # --- namespace assignments (still the create-rejection matrix) ---
    Fixture(
        filename="138-namespace-assignment-namespace-invalid.yaml",
        comment=(
            "spec.namespaceAssignments[].namespace outside the RFC-1123 label shape is\n"
            "rejected (CRD pattern): it names the Kubernetes namespace whose orders the\n"
            "entry consents to, so a value no namespace can carry assigns nothing."
        ),
        name="cp-assignment-bad-namespace",
        namespace_assignments=(
            "  namespaceAssignments:\n"
            "  - namespace: Tenant_A\n"
        ),
    ),
    Fixture(
        filename="139-namespace-assignment-duplicate.yaml",
        comment=(
            "Two spec.namespaceAssignments entries for the same namespace on the same\n"
            "cluster are rejected by the validating webhook (no CEL twin: the cluster\n"
            "name carries no maxLength, so the rule's cost cannot be bounded). The\n"
            "consent lookup would only ever see the first of the two."
        ),
        name="cp-assignment-duplicate",
        namespace_assignments=(
            "  namespaceAssignments:\n"
            "  - namespace: tenant-a\n"
            "  - namespace: tenant-a\n"
        ),
    ),
    Fixture(
        filename="140-namespace-assignment-role-duplicate.yaml",
        comment=(
            "A duplicate spec.namespaceAssignments[].allowedRoles entry is rejected by\n"
            "the apiserver's listType=set semantics: the role allowlist is a set."
        ),
        name="cp-assignment-duplicate-role",
        namespace_assignments=(
            "  namespaceAssignments:\n"
            "  - namespace: tenant-a\n"
            "    allowedRoles:\n"
            "    - member\n"
            "    - member\n"
        ),
    ),
    Fixture(
        filename="141-namespace-assignment-role-comma.yaml",
        comment=(
            "A spec.namespaceAssignments[].allowedRoles entry containing a comma is\n"
            "rejected (CRD items pattern, mirroring the KeystoneService account roles):\n"
            "no Keystone role an order can request carries one."
        ),
        name="cp-assignment-role-comma",
        namespace_assignments=(
            "  namespaceAssignments:\n"
            "  - namespace: tenant-a\n"
            "    allowedRoles:\n"
            "    - a,b\n"
        ),
    ),
    # --- transition wave F: target-cluster assignment freeze
    #     (Test: c5c3-invalid-cr-target-cluster-freeze) ---
    Fixture(
        filename="84-transition-base-unplaced.yaml",
        comment=(
            "Accepted base for the target-cluster freeze test: a Managed ControlPlane whose\n"
            "Keystone service carries everything a placement needs (a namespace of its own,\n"
            "a public endpoint) but names no target cluster, so it stays on the local one.\n"
            "The External lifecycle is deliberate, as on the namespace-freeze base: the\n"
            "operator never creates that namespace, so the CR parks on\n"
            "NamespacesReady=False/NamespaceNotFound and provisions nothing, leaving no side\n"
            "effects for the rejection step to clean up. The namespace name differs from the\n"
            "namespace-freeze base's because a namespace belongs to at most one ControlPlane\n"
            "and both bases persist for the length of the run."
        ),
        name="cp-transition-f",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: invalid-cr-preexisting-placed\n"
            "        lifecycle: External\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="85-transition-add-target-cluster.yaml",
        comment=(
            "UPDATE placing the accepted base's Keystone service on a target cluster is\n"
            "rejected: the assignment is create-only. Re-pointing a live service at another\n"
            "cluster strands everything the previous one holds (its workload, its database,\n"
            "its tenant store, and the credential material in it), none of which the\n"
            "reconcile that follows the edit moves or reaps. The freeze is webhook-only, with\n"
            "no CEL transition rule, so moving a service between clusters can be relaxed to a\n"
            "gated migration later. Everything a placed service needs is already on the base,\n"
            "so the added ref is the only change."
        ),
        name="cp-transition-f",
        keystone=(
            "      mode: Managed\n"
            "      namespace:\n"
            "        name: invalid-cr-preexisting-placed\n"
            "        lifecycle: External\n"
            "      publicEndpoint: https://keystone.example.com/v3\n"
            "      targetClusterRef:\n"
            "        name: edge\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- shared message bus (issue #895, create-rejection matrix) ---
    Fixture(
        filename="90-messaging-both-modes.yaml",
        comment=(
            "spec.infrastructure.messaging naming both a clusterRef and a secretRef violates\n"
            "the type-level CEL rule on commonv1.MessagingSpec (exactly one of clusterRef or\n"
            "secretRef must be set). The two refs are the managed and the brownfield mode:\n"
            "one has the ControlPlane provision a RabbitmqCluster, the other reads a\n"
            "transport URL off a Secret, and a CR asking for both leaves the reconciler no\n"
            "way to decide which broker the control plane talks to. The webhook mirror in\n"
            "validation.MessagingXOR is the twin that catches this when the schema is\n"
            "bypassed."
        ),
        name="cp-messaging-both-modes",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    messaging:\n"
            "      clusterRef:\n"
            "        name: openstack-rabbitmq\n"
            "      secretRef:\n"
            "        name: bus-url\n"
        ),
    ),
    Fixture(
        filename="91-messaging-secretref-empty-name.yaml",
        comment=(
            "spec.infrastructure.messaging.secretRef.name is empty. Brownfield messaging\n"
            "reads the whole rabbit:// transport URL out of that Secret, so a ref naming no\n"
            "Secret addresses no broker at all. The shared SecretRefSpec.Name carries\n"
            "MinLength=1, which rejects it at the CRD schema layer; the webhook's\n"
            "field.Required on spec.infrastructure.messaging.secretRef.name is the twin for\n"
            "a bypassed schema. Only the brownfield mode is declared, so the empty name is\n"
            "the only violation."
        ),
        name="cp-messaging-empty-secret-name",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    messaging:\n"
            "      secretRef:\n"
            '        name: ""\n'
        ),
    ),
    # --- TLS of the shared message bus (still the create-rejection matrix) ---
    Fixture(
        filename="235-messaging-tls-mode-invalid.yaml",
        comment=(
            "spec.infrastructure.messaging.tls.mode require. The enum on\n"
            "commonv1.MessagingTLSMode admits disabled and verify-full, the two transports\n"
            "the service operators render, and answers before the validating webhook with\n"
            "\"Unsupported value\"."
        ),
        name="cp-messaging-tls-mode",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    messaging:\n"
            "      clusterRef:\n"
            "        name: openstack-rabbitmq\n"
            "      tls:\n"
            "        mode: require\n"
        ),
    ),
    Fixture(
        filename="236-messaging-tls-secretref-without-cabundle.yaml",
        comment=(
            "spec.infrastructure.messaging.tls beside a secretRef with neither a mode nor a\n"
            "CA bundle. Nothing in the cluster says which CA signed the certificate of a\n"
            "brownfield broker, so the CEL rule on commonv1.MessagingSpec asks for the\n"
            "reference. The webhook's field.Required twin runs after it."
        ),
        name="cp-messaging-tls-no-ca",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    messaging:\n"
            "      secretRef:\n"
            "        name: bus-url\n"
            "      tls: {}\n"
        ),
    ),
    Fixture(
        filename="237-messaging-clear-text-invalid.yaml",
        comment=(
            "spec.infrastructure.messagingClearText Accept. The enum on\n"
            "MessagingClearTextPolicy admits WaitForOrders and Refuse. The field decides when\n"
            "a bus starts to refuse clear text and has no value that keeps clear text: that is\n"
            "tls.mode disabled on the messaging block."
        ),
        name="cp-messaging-clear-text",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    messagingClearText: Accept\n",
    ),
    Fixture(
        filename="238-published-messaging-tls-endpoint-invalid.yaml",
        comment=(
            "spec.infrastructure.publishedMessagingTLSEndpoint without a port violates the\n"
            "Pattern marker: a RabbitMQVhost order on another cluster is delivered the host and\n"
            "the port from it. Schema-only, no webhook twin."
        ),
        name="cp-published-messaging-tls-endpoint",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    publishedMessagingTLSEndpoint: broker.example.com\n",
    ),
    # --- transition wave G: shared message-bus freeze
    #     (Test: c5c3-invalid-cr-messaging-freeze) ---
    Fixture(
        filename="93-transition-base-messaging.yaml",
        comment=(
            "Accepted base for the messaging freeze test: a Managed ControlPlane that\n"
            "declares the shared message bus in brownfield mode. Brownfield throughout\n"
            "(database, cache and messaging all address endpoints outside the cluster), so\n"
            "the base provisions nothing and leaves no side effects for the rejection steps\n"
            "to clean up, while still carrying a declared messaging block for them to\n"
            "freeze."
        ),
        name="cp-transition-g",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
    ),
    Fixture(
        filename="94-transition-messaging-mode-flip.yaml",
        comment=(
            "UPDATE flipping the accepted brownfield base onto a managed clusterRef is\n"
            "rejected: the messaging mode is immutable, like the cache one. The two modes\n"
            "address different brokers, so the flip would re-point every consumer at a\n"
            "RabbitmqCluster the ControlPlane provisions fresh and empty while the queues\n"
            "the control plane has been using stay on the brownfield broker. secretRef is\n"
            "explicitly nulled for the reason the barbican store flip states: Chainsaw\n"
            "applies an UPDATE as an RFC 7386 JSON merge patch, so an omitted secretRef\n"
            "would be RETAINED from the base and the resulting both-modes shape would trip\n"
            "the CEL XOR rule at CRD validation, before the webhook's mode freeze ever\n"
            "runs."
        ),
        name="cp-transition-g",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    messaging:\n"
            "      clusterRef:\n"
            "        name: openstack-rabbitmq\n"
            "      secretRef: null\n"
        ),
    ),
    Fixture(
        filename="95-transition-remove-messaging.yaml",
        comment=(
            "UPDATE dropping the BROWNFIELD messaging block from the accepted base is\n"
            "rejected: the block is a one-way add in BOTH modes. Brownfield provisions\n"
            "nothing - managedInfraInstances returns early on a nil clusterRef - so the\n"
            "removal strands no state on its own, but admitting it would launder the mode\n"
            "freeze the previous step pins into a two-step flip: null the block here, then\n"
            "re-add it with a clusterRef as an ordinary opt-in, and every consumer is\n"
            "re-pointed at a fresh, empty RabbitmqCluster while the queues stay on the\n"
            "brownfield broker - without a single admission error. Nothing in spec or\n"
            "status remembers the mode a previous revision declared, so the one-step\n"
            "rejection only holds while this one does too. The MANAGED removal is the same\n"
            "rule seen from the other side, pinned against a live owned broker by the\n"
            "messaging e2e suite and by TestValidateUpdate_MessagingFreeze. messaging is\n"
            "explicitly nulled, not merely omitted: Chainsaw applies an UPDATE as an RFC\n"
            "7386 JSON merge patch, so an omitted block would simply be retained and the\n"
            "step would assert nothing."
        ),
        name="cp-transition-g",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    messaging: null\n",
    ),
    # --- per-service Nova (still the create-rejection matrix). Every
    #     ControlPlane name below stays at or under 32 characters, the budget the
    #     projected "{cp}-neutron" child leaves, except the one fixture that pins
    #     the Nova bound. The numbering continues at 100: the two-digit range the
    #     filenames above sit in is full. ---
    Fixture(
        filename="100-nova-without-placement.yaml",
        comment=(
            "services.placement is required as soon as services.nova is set (webhook-only):\n"
            "Nova claims every instance's resources in Placement before it boots. The\n"
            "projected Nova child addresses its sibling by the naming convention the\n"
            "ControlPlane projects it under, so a compute service declared without a\n"
            "placement reaches an endpoint no child serves and fails every boot with nothing\n"
            "on the plane naming the cause. Every other block is the valid one, so the\n"
            "missing placement is the only violation and the step anchors on `is required\n"
            "when services.nova is set`."
        ),
        name="cp-nova-no-placement",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        neutron=VALID_NEUTRON,
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="101-nova-without-neutron.yaml",
        comment=(
            "services.neutron is required as soon as services.nova is set (webhook-only):\n"
            "Nova creates and binds a port for every instance, so a compute service declared\n"
            "without the network service reaches an endpoint no child serves. Every other\n"
            "block is the valid one, so the missing neutron is the only violation and the\n"
            "step anchors on `is required when services.nova is set`."
        ),
        name="cp-nova-no-neutron",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="102-nova-without-glance.yaml",
        comment=(
            "services.glance is required as soon as services.nova is set (webhook-only):\n"
            "Nova reads the image of every instance it boots, so a compute service declared\n"
            "without the image service reaches an endpoint no child serves. Every other block\n"
            "is the valid one, so the missing glance is the only violation and the step\n"
            "anchors on `is required when services.nova is set`."
        ),
        name="cp-nova-no-glance",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="103-nova-without-messaging.yaml",
        comment=(
            "spec.infrastructure.messaging is required as soon as services.nova is set, and\n"
            "the webhook is the only layer that can say so: the Nova CRD requires\n"
            "spec.messaging and the ControlPlane derives the child's transport URL from the\n"
            "shared bus, so a ControlPlane declaring the compute service without a bus would\n"
            "project a child its own admission rejects on every pass. The infrastructure\n"
            "block is the brownfield one every Managed fixture carries, minus the messaging\n"
            "entry. services.neutron requires the bus too and the base declares it, so the\n"
            "error names spec.infrastructure.messaging twice; the step anchors on the nova\n"
            "sentence, `is required when services.nova is set`."
        ),
        name="cp-nova-no-messaging",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="104-nova-name-too-long.yaml",
        comment=(
            "metadata.name is 37 characters, so the projected \"{cp}-nova\" child would be 42,\n"
            "one over the 41 the Nova CRD admits: the nova operator appends \"-db-archive\" for\n"
            "the archive CronJob and Kubernetes caps CronJob names at 52. The ControlPlane\n"
            "webhook rejects the name up front (create-only): metadata.name is immutable, so\n"
            "an admitted CR would fail to apply its Nova child on every pass, NovaReady would\n"
            "never go True, and the only recovery would be recreating the whole plane. The\n"
            "same length also overruns the Neutron and the Glance child bound, so the error\n"
            "carries three sentences. The step anchors on the one the nova rule renders:\n"
            "`the projected Nova child CR name would be 42 characters`."
        ),
        name="cp-nova-name-bound-xxxxxxxxxxxxxxxxxx",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="105-nova-public-endpoint-host-mismatch.yaml",
        comment=(
            "services.nova.publicEndpoint must name the same host as\n"
            "services.nova.gateway.hostname (webhook-only). The Gateway listener is what\n"
            "routes that hostname to the Nova API, so a divergent host advertises a catalog\n"
            "endpoint that never reaches it. The value is projected into no child CR, so this\n"
            "webhook is the only gate on the URL every client resolves to boot, list and\n"
            "delete its instances. The endpoint is a bare origin on the https scheme the\n"
            "gateway rule also demands, so the ONLY violation is the host and the step anchors\n"
            "on `must equal services.nova.gateway.hostname`."
        ),
        name="cp-nova-endpoint-mismatch",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      gateway:\n"
            "        hostname: nova.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
            "      publicEndpoint: https://other.example.com\n"
        ),
    ),
    Fixture(
        filename="106-nova-console-gateway-path.yaml",
        comment=(
            "services.nova.consoleProxy.gateway.path carries a prefix, which the webhook\n"
            "refuses: it must be empty or \"/\". The rule mirrors the one the Nova CRD applies\n"
            "to the block this one is projected onto. The API hands a browser a console URL\n"
            "at the root of the console hostname and the noVNC client opens its WebSocket\n"
            "there as well, so a prefix match routes neither while the HTTPRoute still\n"
            "reports Accepted. The proxy is enabled and the gateway is otherwise valid, so\n"
            "the ONLY violation is the path."
        ),
        name="cp-nova-console-path",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      consoleProxy:\n"
            "        enabled: true\n"
            "        gateway:\n"
            "          hostname: console.example.com\n"
            "          parentRef:\n"
            "            name: openstack-gw\n"
            "          path: /console\n"
        ),
    ),
    Fixture(
        filename="107-nova-console-knobs-while-disabled.yaml",
        comment=(
            "services.nova.consoleProxy.gateway beside enabled: false violates the CEL rule\n"
            "on ServiceNovaConsoleProxySpec. A disabled proxy has no listener to expose, so\n"
            "the value would have nowhere to land. The rule is intra-struct and has no\n"
            "webhook twin, so CRD schema validation answers and the step anchors on the CEL\n"
            "message, `gateway must not be set when consoleProxy.enabled is false`."
        ),
        name="cp-nova-console-disabled",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      consoleProxy:\n"
            "        enabled: false\n"
            "        gateway:\n"
            "          hostname: nova-novnc.example.com\n"
            "          parentRef:\n"
            "            name: openstack-gw\n"
        ),
    ),
    Fixture(
        filename="108-nova-dbarchive-schedule-invalid.yaml",
        comment=(
            "services.nova.dbArchive.schedule is not a cron expression. The field is checked\n"
            "by the webhook rather than by a CRD pattern: the accepted grammar includes\n"
            "descriptors such as @daily, which no regex expresses without also rejecting\n"
            "valid expressions. An unparseable schedule reaches the projected archive CronJob,\n"
            "which the apiserver then refuses on every pass, so the webhook answers at\n"
            "admission and the step anchors on `invalid cron expression`."
        ),
        name="cp-nova-bad-schedule",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      dbArchive:\n"
            "        schedule: every day\n"
        ),
    ),
    Fixture(
        filename="109-external-with-nova.yaml",
        comment=(
            "services.nova set in External mode is forbidden by the webhook (cross-field,\n"
            "mirroring its glance, placement, barbican, neutron and cinder siblings): Nova\n"
            "needs its own External-mode design. External mode forbids the three services\n"
            "Nova depends on as well, so the fixture declares none of them and the error also\n"
            "names services.placement, services.neutron and services.glance as required. The\n"
            "nova block is the minimal valid one, and the step anchors on the cross-field\n"
            "forbid, `forbidden when services.keystone.mode is External`."
        ),
        name="cp-external-with-nova",
        nova=VALID_NOVA,
    ),
    Fixture(
        filename="110-nova-extraconfig-cinder-override.yaml",
        comment=(
            "[cinder] catalog_info in services.nova.extraConfig is forbidden by the ownership\n"
            "family as soon as services.cinder is declared: the ControlPlane switches the Nova\n"
            "child's volume service on from the sibling block, through endpoints.cinder, and\n"
            "computes every addressing and credential key behind that switch. The override\n"
            "names a catalog tuple this plane does not publish, so nova resolves the volume\n"
            "service from an entry that is not there. The key is only Reported in the nova\n"
            "registry, because a Nova child on its own cannot tell a projected volume service\n"
            "from a hand-configured one, which is why the fixture carries the cinder block too.\n"
            "The step anchors on `catalog_info` and on the sentence the ownership family\n"
            "composes, `is projected by the ControlPlane from services.cinder`."
        ),
        name="cp-nova-cinder-override",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        cinder=VALID_CINDER,
        nova=(
            "    nova:\n"
            "      extraConfig:\n"
            "        cinder:\n"
            "          catalog_info: volumev3:cinderv3:publicURL\n"
        ),
    ),
    Fixture(
        filename="111-nova-console-gateway-while-disabled.yaml",
        comment=(
            "services.nova.consoleProxy.gateway beside enabled: false violates the CEL rule\n"
            "on ServiceNovaConsoleProxySpec that fixture 107 pins too: a disabled proxy has no\n"
            "listener to publish, and the projection drops the block, so the route would\n"
            "never exist. The gateway itself is valid and sits at the root, so the rule is\n"
            "the ONLY violation; it has no webhook twin, and the step anchors on the CEL\n"
            "message, `gateway must not be set when consoleProxy.enabled is false`."
        ),
        name="cp-nova-console-gw-disabled",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      consoleProxy:\n"
            "        enabled: false\n"
            "        gateway:\n"
            "          hostname: console.example.com\n"
            "          parentRef:\n"
            "            name: openstack-gw\n"
        ),
    ),
    Fixture(
        filename="112-nova-metadata-gateway-path.yaml",
        comment=(
            "services.nova.metadataGateway.path carries a prefix, which the webhook refuses:\n"
            "it must be empty or \"/\". The Neutron metadata agent addresses nova-api-metadata\n"
            "by scheme, host and port alone (neutron has no path option) and the route\n"
            "rewrites nothing, so every request an agent proxies arrives on the root of the\n"
            "hostname and a prefix match routes none of them while the HTTPRoute still\n"
            "reports Accepted. The gateway is otherwise valid, so the ONLY violation is the\n"
            "path."
        ),
        name="cp-nova-metadata-path",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      metadataGateway:\n"
            "        hostname: nova-metadata.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
            "        path: /metadata\n"
        ),
    ),
    Fixture(
        filename="113-nova-gateways-share-a-listener.yaml",
        comment=(
            "services.nova.gateway and services.nova.metadataGateway name one hostname on one\n"
            "Gateway with no sectionName, which the webhook refuses. Every Nova route matches\n"
            "the root of its hostname (the catalog registers the API at\n"
            "https://<hostname>/v2.1 whatever gateway.path says, and the metadata route must\n"
            "sit at the root), so the two routes tie and the Gateway hands every request to\n"
            "the older one while both report Accepted. Each block is valid on its own, so the\n"
            "shared listener is the ONLY violation and the step anchors on `on the same\n"
            "Gateway listener`."
        ),
        name="cp-nova-shared-listener",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      gateway:\n"
            "        hostname: nova.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
            "      metadataGateway:\n"
            "        hostname: nova.example.com\n"
            "        parentRef:\n"
            "          name: openstack-gw\n"
        ),
    ),
    Fixture(
        filename="114-nova-remotecompute-managed-bus.yaml",
        comment=(
            "services.nova.remoteCompute.transportURLSecretRef beside a managed bus is\n"
            "forbidden (webhook-only): the ControlPlane creates a broker user for the compute\n"
            "clusters and builds their URL itself. The bus, Keystone and the three siblings are\n"
            "published, so the reference is the ONLY violation and the step anchors on\n"
            "`spec.services.nova.remoteCompute.transportURLSecretRef` and `must not be set\n"
            "beside a managed bus`."
        ),
        name="cp-nova-remote-managed-bus",
        keystone=REMOTE_COMPUTE_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_MANAGED_MESSAGING
        + "    publishedMessagingTLSEndpoint: bus.example.com:30671\n",
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA,
    ),
    Fixture(
        filename="115-nova-remotecompute-without-messaging-tls.yaml",
        comment=(
            "services.nova.remoteCompute beside a brownfield bus without tls is rejected\n"
            "(webhook-only): spec.infrastructure.messaging.tls is required, because a compute\n"
            "cluster verifies the broker against that CA bundle, the only trust anchor the\n"
            "remote contract carries. Everything else is published, so the step anchors on\n"
            "`spec.infrastructure.messaging.tls`, `is required when\n"
            "services.nova.remoteCompute is set` and `a compute cluster reaches the bus`."
        ),
        name="cp-nova-remote-no-tls",
        keystone=REMOTE_COMPUTE_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA,
    ),
    Fixture(
        filename="116-nova-remotecompute-keystone-unpublished.yaml",
        comment=(
            "services.nova.remoteCompute beside an unpublished Keystone is rejected\n"
            "(webhook-only): one of publicEndpoint or gateway is required on\n"
            "services.keystone, because every compute cluster authenticates against the\n"
            "public Keystone URL. The bus is brownfield with tls and the siblings are\n"
            "published, so the step anchors on `a compute cluster authenticates against the\n"
            "public Keystone URL`."
        ),
        name="cp-nova-remote-no-keystone",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_TLS_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA,
    ),
    Fixture(
        filename="117-nova-remotecompute-placement-unpublished.yaml",
        comment=(
            "services.nova.remoteCompute beside an unpublished Placement is rejected\n"
            "(webhook-only): the remote contract resolves Placement through its public\n"
            "catalog row, which names the in-cluster Service unless the block carries a\n"
            "publicEndpoint or a gateway. Glance and Neutron get the same rule; Placement\n"
            "stands for the three. Everything else is published, so the step anchors on\n"
            "`spec.services.placement.publicEndpoint` and `resolves this service through its\n"
            "public catalog row`."
        ),
        name="cp-nova-remote-no-placement",
        keystone=REMOTE_COMPUTE_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_TLS_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement="    placement: {}\n",
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA,
    ),
    Fixture(
        filename="118-nova-remotecompute-keystone-plaintext.yaml",
        comment=(
            "services.nova.remoteCompute beside a Keystone published over plain http is\n"
            "rejected (webhook-only): every compute cluster sends the nova service-user\n"
            "password to the public Keystone URL across a cluster boundary. The bus is\n"
            "brownfield with tls and the siblings are published over https, so the step\n"
            "anchors on `spec.services.keystone.publicEndpoint` and `must use scheme https\n"
            "when services.nova.remoteCompute is set`."
        ),
        name="cp-nova-remote-http-keystone",
        keystone=(
            "      mode: Managed\n"
            "      publicEndpoint: http://keystone.example.com/v3\n"
        ),
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_TLS_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA,
    ),
    Fixture(
        filename="239-nova-remotecompute-managed-bus-unpublished.yaml",
        comment=(
            "services.nova.remoteCompute beside a managed bus without\n"
            "spec.infrastructure.publishedMessagingTLSEndpoint is rejected (webhook-only): a\n"
            "compute cluster reaches the TLS listener of the broker at that address, and the\n"
            "ControlPlane builds the bus URL from it. Everything else is published, so the\n"
            "step anchors on `spec.infrastructure.publishedMessagingTLSEndpoint` and `is\n"
            "required when services.nova.remoteCompute is set beside a managed bus`."
        ),
        name="cp-nova-remote-bus-unpublished",
        keystone=REMOTE_COMPUTE_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_MANAGED_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA_EMPTY,
    ),
    Fixture(
        filename="240-nova-remotecompute-without-transport-secret.yaml",
        comment=(
            "services.nova.remoteCompute beside a brownfield bus without\n"
            "transportURLSecretRef is rejected (webhook-only): the ControlPlane does not know\n"
            "at which address a compute cluster reaches that broker. The bus has tls and\n"
            "everything else is published, so the step anchors on\n"
            "`spec.services.nova.remoteCompute.transportURLSecretRef` and `is required when\n"
            "services.nova.remoteCompute is set beside a brownfield bus`."
        ),
        name="cp-nova-remote-no-url",
        keystone=REMOTE_COMPUTE_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_TLS_MESSAGING,
        glance=REMOTE_COMPUTE_GLANCE,
        placement=REMOTE_COMPUTE_PLACEMENT,
        neutron=REMOTE_COMPUTE_NEUTRON,
        nova=REMOTE_COMPUTE_NOVA_EMPTY,
    ),
    Fixture(
        filename="119-sizing-profile-and-profileref.yaml",
        comment=(
            "spec.sizing names a built-in profile and a SizingProfile at once, which the CEL\n"
            "rule on ControlPlaneSizingSpec rejects: the base of the resolved sizing would\n"
            "be ambiguous. CRD schema validation answers before the webhook looks the\n"
            "profile up, so the step anchors on the CEL message, `profile and profileRef are\n"
            "mutually exclusive`."
        ),
        name="cp-sizing-profile-and-ref",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    profile: Minimal\n"
            "    profileRef:\n"
            "      name: c5c3-e2e-sizing-absent\n"
        ),
    ),
    Fixture(
        filename="120-sizing-profileref-missing.yaml",
        comment=(
            "spec.sizing.profileRef names a SizingProfile that does not exist (webhook-only):\n"
            "the reconciler would resolve nothing to project. The step anchors on\n"
            "`spec.sizing.profileRef.name: Not found`."
        ),
        name="cp-sizing-profileref-missing",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    profileRef:\n"
            "      name: c5c3-e2e-sizing-absent\n"
        ),
    ),
    Fixture(
        filename="121-sizing-in-external.yaml",
        comment=(
            "spec.sizing is forbidden in External mode (webhook): no workload is deployed, so\n"
            "a sizing profile has nothing to size. The step anchors on `forbidden when\n"
            "services.keystone.mode is External (no workload is deployed)`."
        ),
        name="cp-sizing-external",
        sizing=(
            "  sizing:\n"
            "    profile: Minimal\n"
        ),
    ),
    Fixture(
        filename="122-sizing-merged-request-above-limit.yaml",
        comment=(
            "The Minimal profile requests 15m CPU for the Keystone API, and the ControlPlane\n"
            "limits it to 10m. Each value is valid on its own; the merged sizing is not, so\n"
            "the webhook's check of the resolved sizing answers at\n"
            "`spec.sizing.keystone.api.resources.requests.cpu`."
        ),
        name="cp-sizing-merged-limit",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    profile: Minimal\n"
            "    keystone:\n"
            "      api:\n"
            "        resources:\n"
            "          limits:\n"
            "            cpu: 10m\n"
        ),
    ),
    Fixture(
        filename="123-sizing-autoscaling-zero-request.yaml",
        comment=(
            "A CPU utilization target beside a zero CPU request (webhook-only): the\n"
            "HorizontalPodAutoscaler divides the pods' usage by the sum of their requests.\n"
            "The step anchors on `spec.sizing.keystone.api.resources.requests.cpu` and\n"
            "`while targetCPUUtilization is set`."
        ),
        name="cp-sizing-autoscaling-zero",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        resources:\n"
            "          requests:\n"
            '            cpu: "0"\n'
            "        autoscaling:\n"
            "          maxReplicas: 3\n"
            "          targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="124-sizing-nova-console-proxy-while-disabled.yaml",
        comment=(
            "spec.sizing.nova.consoleProxy beside services.nova.consoleProxy.enabled: false\n"
            "(webhook-only): a disabled proxy has no Deployment to size, and the Nova CRD\n"
            "rejects a spec.consoleProxy.deployment written on a disabled proxy. The step\n"
            "anchors on `must not be set when services.nova.consoleProxy.enabled is false`."
        ),
        name="cp-sizing-console-disabled",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova=(
            "    nova:\n"
            "      consoleProxy:\n"
            "        enabled: false\n"
        ),
        sizing=(
            "  sizing:\n"
            "    nova:\n"
            "      consoleProxy:\n"
            "        replicas: 2\n"
        ),
    ),
    Fixture(
        filename="125-sizing-database-replicas-two.yaml",
        comment=(
            "spec.sizing.database.replicas: 2 (webhook-only): two Galera nodes cannot hold a\n"
            "majority, so a partition takes the database offline. The step anchors on\n"
            "`spec.sizing.database.replicas` and `2 cannot hold a majority`."
        ),
        name="cp-sizing-db-two",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    database:\n"
            "      replicas: 2\n"
        ),
    ),
    Fixture(
        filename="126-sizing-node-selector-bad-key.yaml",
        comment=(
            "A spec.sizing.nodeSelector key with a space is not a label key (webhook-only):\n"
            "the schema cannot check the keys of a map, and every projected pod template\n"
            "would be refused. The step anchors on `spec.sizing.nodeSelector` and `bad key`."
        ),
        name="cp-sizing-bad-selector",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    nodeSelector:\n"
            '      "bad key": control\n'
        ),
    ),
    Fixture(
        filename="127-sizing-priority-class-missing.yaml",
        comment=(
            "spec.sizing.priorityClassName names no PriorityClass (webhook-only): every\n"
            "projected pod would be refused at admission. The step anchors on\n"
            "`spec.sizing.priorityClassName: Not found`."
        ),
        name="cp-sizing-missing-class",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    priorityClassName: c5c3-e2e-absent-priority-class\n"
        ),
    ),
    Fixture(
        filename="128-sizing-cache-memory-limit-too-low.yaml",
        comment=(
            "spec.sizing.cache.resources.limits.memory: 64Mi (webhook-only): the Memcached\n"
            "operator requires maxMemoryMB (64) plus 32Mi. The step anchors on\n"
            "`spec.sizing.cache.resources.limits.memory` and `memory limit must be at least\n"
            "96Mi`."
        ),
        name="cp-sizing-cache-64mi",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    cache:\n"
            "      resources:\n"
            "        limits:\n"
            "          memory: 64Mi\n"
        ),
    ),
    Fixture(
        filename="129-sizing-autoscaling-max-below-replicas.yaml",
        comment=(
            "An autoscaling maxReplicas below Standard's three Keystone API replicas\n"
            "(webhook-only): without minReplicas the HPA minimum defaults to the replica\n"
            "count, so the Keystone webhook would refuse the projected child. The step\n"
            "anchors on `spec.sizing.keystone.api.autoscaling.maxReplicas` and\n"
            "`maxReplicas must be >= replicas (3)`."
        ),
        name="cp-sizing-autoscaling-max",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        resources:\n"
            "          requests:\n"
            "            cpu: 100m\n"
            "        autoscaling:\n"
            "          maxReplicas: 2\n"
            "          targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="130-sizing-autoscaling-behavior-policy-type.yaml",
        comment=(
            "An autoscaling scale-up policy of type Replicas (webhook-only): autoscaling/v2\n"
            "knows Pods and Percent only, and the embedded type carries no enum, so the\n"
            "schema admits it and every projected Keystone HPA would be refused at apply\n"
            "time. The step anchors on\n"
            "`spec.sizing.keystone.api.autoscaling.behavior.scaleUp.policies[0].type`,\n"
            "`Unsupported value` and `Replicas`."
        ),
        name="cp-sizing-behavior-policy",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        autoscaling:\n"
            "          maxReplicas: 3\n"
            "          targetCPUUtilization: 80\n"
            "          behavior:\n"
            "            scaleUp:\n"
            "              policies:\n"
            "              - type: Replicas\n"
            "                value: 1\n"
            "                periodSeconds: 15\n"
        ),
    ),
    Fixture(
        filename="131-sizing-autoscaling-memory-target-unreachable.yaml",
        comment=(
            "A Keystone API memory target of 150 while the merged sizing names no memory\n"
            "(webhook-only): the render-time default makes the memory request and limit\n"
            "equal, so the pod can never use more than 100% of its request and the HPA\n"
            "would never scale out. The step anchors on\n"
            "`spec.sizing.keystone.api.autoscaling.targetMemoryUtilization` and `can never\n"
            "be reached`."
        ),
        name="cp-sizing-memory-unreachable",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        autoscaling:\n"
            "          maxReplicas: 3\n"
            "          targetMemoryUtilization: 150\n"
        ),
    ),
    Fixture(
        filename="132-sizing-vertical-autoscaling-beside-autoscaling.yaml",
        comment=(
            "A spec.sizing.keystone.api that sets both autoscaling and verticalAutoscaling\n"
            "violates the CEL rule on the API sizing type; the webhook mirrors it on the\n"
            "component and on the merged sizing. Every HPA scales on the utilization a VPA\n"
            "changes."
        ),
        name="cp-sizing-vpa-beside-autoscaling",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        verticalAutoscaling:\n"
            "          updateMode: \"Off\"\n"
            "        autoscaling:\n"
            "          maxReplicas: 3\n"
            "          targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="133-sizing-vertical-autoscaling-foreign-resource.yaml",
        comment=(
            "spec.sizing.neutron.workers.verticalAutoscaling.minAllowed naming ephemeral-\n"
            "storage violates the CEL rule on VerticalAutoscalingSpec; the webhook mirrors\n"
            "it."
        ),
        name="cp-sizing-vpa-foreign-resource",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    neutron:\n"
            "      workers:\n"
            "        verticalAutoscaling:\n"
            "          updateMode: \"Off\"\n"
            "          minAllowed:\n"
            "            ephemeral-storage: 1Gi\n"
        ),
    ),
    Fixture(
        filename="134-sizing-vertical-autoscaling-min-above-max.yaml",
        comment=(
            "spec.sizing.cinder.volume.verticalAutoscaling.minAllowed.cpu above\n"
            "maxAllowed.cpu is rejected by the validating webhook alone: CEL cannot compare\n"
            "quantities across two maps."
        ),
        name="cp-sizing-vpa-min-above-max",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    cinder:\n"
            "      volume:\n"
            "        verticalAutoscaling:\n"
            "          updateMode: \"Off\"\n"
            "          minAllowed:\n"
            "            cpu: \"2\"\n"
            "          maxAllowed:\n"
            "            cpu: \"1\"\n"
        ),
    ),
    Fixture(
        filename="135-sizing-vertical-autoscaling-update-mode.yaml",
        comment=(
            "spec.sizing.nova.conductor.verticalAutoscaling.updateMode outside Off,\n"
            "Initial, Recreate, InPlaceOrRecreate and Auto violates the Enum marker; the\n"
            "webhook mirrors it."
        ),
        name="cp-sizing-vpa-update-mode",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    nova:\n"
            "      conductor:\n"
            "        verticalAutoscaling:\n"
            "          updateMode: Sometimes\n"
        ),
    ),
    Fixture(
        filename="136-sizing-vertical-autoscaling-min-replicas-zero.yaml",
        comment=(
            "spec.sizing.cinder.scheduler.verticalAutoscaling.minReplicas of zero violates\n"
            "the Minimum=1 marker; the webhook mirrors it."
        ),
        name="cp-sizing-vpa-min-replicas-zero",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    cinder:\n"
            "      scheduler:\n"
            "        verticalAutoscaling:\n"
            "          updateMode: Auto\n"
            "          minReplicas: 0\n"
        ),
    ),
    Fixture(
        filename="163-sizing-database-applier-threads-zero.yaml",
        comment=(
            "spec.sizing.database.applierThreads of zero violates the Minimum=1 marker;\n"
            "the webhook mirrors it with \"must be between 1 and 512\"."
        ),
        name="cp-sizing-db-applier-threads-zero",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    database:\n"
            "      applierThreads: 0\n"
        ),
    ),
    Fixture(
        filename="137-image-pull-policy-unsupported.yaml",
        comment=(
            "spec.imagePullPolicy outside Always, IfNotPresent and Never violates the Enum\n"
            "marker. The rule is schema-only: a CRD older than the operator prunes the\n"
            "field before a webhook sees it, so no webhook twin exists."
        ),
        name="cp-image-pull-policy-unsupported",
        image_pull_policy="  imagePullPolicy: Sometimes\n",
    ),
    Fixture(
        filename="142-openstackrelease-below-floor.yaml",
        comment=(
            "spec.openStackRelease below the 2026.1 release floor passes the CRD pattern\n"
            "and is rejected by the validating webhook (validation.OpenStackReleaseFloor)."
        ),
        name="cp-release-below-floor",
        release="2025.2",
    ),
    Fixture(
        filename="143-keystone-image-tag-below-floor.yaml",
        comment=(
            "services.keystone.image.tag below the 2026.1 release floor is rejected by the\n"
            "validating webhook (validation.OpenStackReleaseFloor), the mirror of the floor\n"
            "the Keystone child applies to the spec.image.tag it is projected into."
        ),
        name="cp-keystone-image-below-floor",
        keystone=(
            "      mode: Managed\n"
            "      image:\n"
            "        repository: ghcr.io/c5c3/keystone\n"
            '        tag: "2025.2"\n'
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="144-published-database-endpoint-port-out-of-range.yaml",
        comment=(
            "spec.infrastructure.publishedDatabaseEndpoint with a port above 65535 is\n"
            "rejected (CRD pattern): a MariaDBDatabase order off Keystone's cluster\n"
            "receives the address in its credentials Secret, and no client can connect to\n"
            "a port outside 1-65535. No webhook rule applies."
        ),
        name="cp-published-database-endpoint-port",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    publishedDatabaseEndpoint: db.example.com:65536\n",
    ),
    Fixture(
        filename="157-published-messaging-endpoint-invalid.yaml",
        comment=(
            "spec.infrastructure.publishedMessagingEndpoint without a port violates the\n"
            "Pattern marker: the field is a host:port address. Schema-only, no webhook twin."
        ),
        name="cp-published-messaging-endpoint-invalid",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    publishedMessagingEndpoint: broker.example.com\n",
    ),
    # --- Cinder RBD entries (still the create-rejection matrix). Each fixture
    #     mutates one aspect of the valid RBD entry rbd1 (or the RBD backup entry
    #     rbdbk); every ControlPlane name stays at or under 36 characters, the
    #     budget the projected "{cp}-cinder" child leaves. ---
    Fixture(
        filename="145-cinder-rbd-backend-without-rbd.yaml",
        comment=(
            "A services.cinder.backends entry of type RBD without an rbd block violates the\n"
            "CEL union rule on CinderBackendEntry: the Ceph driver has no pool, user or\n"
            "monitor to address. The rule answers at the CRD schema layer, before the\n"
            "webhook mirror in validateCinderBackends runs, so the step anchors on the\n"
            "rule's message."
        ),
        name="cp-cinder-rbd-without-rbd",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=CINDER_RBD1_HEAD,
    ),
    Fixture(
        filename="146-cinder-rbd-backend-user-client-prefix.yaml",
        comment=(
            "rbd.user carries the client. prefix. The driver prepends it itself, so\n"
            "client.cinder would authenticate as client.client.cinder. The value passes the\n"
            "Pattern marker, so the CEL rule on the field answers at the CRD schema layer,\n"
            "and the step anchors on its message."
        ),
        name="cp-cinder-rbd-user-client-prefix",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=CINDER_RBD1_HEAD + cinder_rbd_block(user="client.cinder"),
    ),
    Fixture(
        filename="147-cinder-rbd-backend-monitor-port-out-of-range.yaml",
        comment=(
            "A monitor port of 70000 passes the Pattern marker, which admits up to five\n"
            "digits, and is rejected by the validating webhook (webhook-only): the\n"
            "ControlPlane mirror delegates the port range to\n"
            "cinderv1alpha1.ValidateRBDFields, the CinderBackend webhook's own rule, so\n"
            "the plane does not wedge on the satellite's rejection."
        ),
        name="cp-cinder-rbd-monitor-port",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            CINDER_RBD1_HEAD
            + cinder_rbd_block(monitors=(CEPH_MONITOR + ":70000",))
        ),
    ),
    Fixture(
        filename="148-cinder-rbd-backend-network-host-bits.yaml",
        comment=(
            "rbd.networks names 10.244.0.1/16, a CIDR with host bits set. It passes the\n"
            "Pattern marker and is rejected by the validating webhook (webhook-only)\n"
            "through the delegated cinder rule: the network becomes an ipBlock of the\n"
            "Cinder's NetworkPolicy, which the API server refuses in that form."
        ),
        name="cp-cinder-rbd-network-host-bits",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            CINDER_RBD1_HEAD
            + cinder_rbd_block(networks=("10.244.0.1/16", "10.96.0.0/12"))
        ),
    ),
    Fixture(
        filename="149-cinder-rbd-backend-key-secret-name-invalid.yaml",
        comment=(
            "rbd.keySecretRef.name is Ceph_Client, which is no DNS-1123 subdomain and so\n"
            "names no Secret. The Pattern marker answers at the CRD schema layer, before the\n"
            "webhook's delegated twin, so the step anchors on `should match`."
        ),
        name="cp-cinder-rbd-key-secret-name",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=CINDER_RBD1_HEAD + cinder_rbd_block(key="Ceph_Client"),
    ),
    Fixture(
        filename="150-cinder-rbd-backend-networks-empty.yaml",
        comment=(
            "rbd.networks is empty. The networks are the Ceph side of the Cinder's\n"
            "NetworkPolicy, so the list carries MinItems=1 and the CR is rejected at the CRD\n"
            "schema layer, before the webhook mirror runs."
        ),
        name="cp-cinder-rbd-networks-empty",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=CINDER_RBD1_HEAD + cinder_rbd_block(networks=()),
    ),
    Fixture(
        filename="151-cinder-rbd-backup-without-rbd.yaml",
        comment=(
            "A services.cinder.backupBackend of type RBD without an rbd block violates the\n"
            "CEL union rule on CinderBackupBackendEntry at the CRD schema layer, before the\n"
            "webhook mirror in validateCinderBackupBackend runs."
        ),
        name="cp-cinder-rbd-backup-without-rbd",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=VALID_CINDER + cinder_backup_head("rbdbk", "RBD"),
    ),
    Fixture(
        filename="152-cinder-rbd-backup-network-host-bits.yaml",
        comment=(
            "The RBD backup entry's first network, 10.96.0.1/12, has host bits set. It\n"
            "passes the Pattern marker and is rejected by the validating webhook\n"
            "(webhook-only) through the delegated cinder rule, as for a volume entry."
        ),
        name="cp-cinder-rbd-backup-network",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            VALID_CINDER
            + cinder_backup_head("rbdbk", "RBD")
            + cinder_rbd_block(
                pool="backups",
                user="cinder-backup",
                networks=("10.96.0.1/12", "10.244.0.0/16"),
                key="ceph-client-cinder-backup",
            )
        ),
    ),
    Fixture(
        filename="160-horizon-multidomain-dropdown-without-choices.yaml",
        comment=(
            "services.horizon.multiDomain turns on a domain dropdown without any\n"
            "domainChoices, which would render an empty select. The CEL rule of the\n"
            "embedded horizon MultiDomainSpec, copied into the ControlPlane CRD, answers\n"
            "at the CRD schema layer before the webhook's delegated mirror runs."
        ),
        name="cp-horizon-multidomain-no-choices",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      multiDomain:\n"
            "        enabled: true\n"
            "        domainDropdown: true\n"
        ),
    ),
    Fixture(
        filename="161-horizon-multidomain-duplicate-choice.yaml",
        comment=(
            "services.horizon.multiDomain lists the same domain name twice. No schema\n"
            "rule sees duplicates; the webhook's delegated ValidateMultiDomain rejects it."
        ),
        name="cp-horizon-multidomain-duplicate-choice",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      multiDomain:\n"
            "        enabled: true\n"
            "        domainDropdown: true\n"
            "        domainChoices:\n"
            "        - name: Default\n"
            "          label: Default\n"
            "        - name: Default\n"
            "          label: Default again\n"
        ),
    ),
    Fixture(
        filename="162-barbican-dbclean-schedule-invalid.yaml",
        comment=(
            "services.barbican.dbClean.schedule is not a cron expression. The field is checked\n"
            "by the webhook rather than by a CRD pattern: the accepted grammar includes\n"
            "descriptors such as @daily, which no regex expresses without also rejecting\n"
            "valid expressions. An unparseable schedule reaches the projected clean-up\n"
            "CronJob, which the apiserver then refuses on every pass, so the webhook answers\n"
            "at admission and the step anchors on `invalid cron expression`."
        ),
        name="cp-barbican-bad-schedule",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        barbican=VALID_BARBICAN + "      dbClean:\n        schedule: every day\n",
    ),
    Fixture(
        filename="164-sizing-pdb-both-set.yaml",
        comment=(
            "A spec.sizing.keystone.api.podDisruptionBudget that sets both minAvailable and\n"
            "maxUnavailable violates the CEL rule on the shared PodDisruptionBudgetSpec,\n"
            "which answers first; the webhook mirrors it on the sizing as written."
        ),
        name="cp-sizing-pdb-both-set",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        podDisruptionBudget:\n"
            "          minAvailable: 1\n"
            "          maxUnavailable: 1\n"
        ),
    ),
    Fixture(
        filename="165-sizing-pdb-malformed-value.yaml",
        comment=(
            "A spec.sizing.keystone.api.podDisruptionBudget.maxUnavailable of \"half\" is\n"
            "neither an integer nor a percentage. The int-or-string schema admits any\n"
            "string, so the webhook answers on the sizing as written (webhook-only)."
        ),
        name="cp-sizing-pdb-malformed-value",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    keystone:\n"
            "      api:\n"
            "        podDisruptionBudget:\n"
            "          maxUnavailable: \"half\"\n"
        ),
    ),
    Fixture(
        filename="166-sizing-pdb-blocks-drain.yaml",
        comment=(
            "spec.sizing.profile Minimal runs one Keystone API replica, and a\n"
            "podDisruptionBudget.minAvailable of 1 beside it allows no voluntary eviction.\n"
            "Each value is valid as written; the webhook rejects the merged sizing at the\n"
            "lower replica bound the Keystone child would compute (webhook-only)."
        ),
        name="cp-sizing-pdb-blocks-drain",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    profile: Minimal\n"
            "    keystone:\n"
            "      api:\n"
            "        podDisruptionBudget:\n"
            "          minAvailable: 1\n"
        ),
    ),
    Fixture(
        filename="167-sizing-anti-affinity-unsupported.yaml",
        comment=(
            "spec.sizing.database.antiAffinity Strict is none of Required, Preferred and\n"
            "Off. The Enum marker on AntiAffinityMode answers at the CRD schema layer; the\n"
            "webhook mirrors it with field.NotSupported on the sizing as written."
        ),
        name="cp-sizing-anti-affinity-unsupported",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    database:\n"
            "      antiAffinity: Strict\n"
        ),
    ),
    Fixture(
        filename="168-sizing-backing-pdb-max-unavailable-zero.yaml",
        comment=(
            "spec.sizing.messaging.podDisruptionBudget.maxUnavailable 0 would let no drain\n"
            "evict a broker. The Minimum marker on BackingPodDisruptionBudgetSpec answers\n"
            "at the CRD schema layer; the webhook mirrors it with `must be at least 1`."
        ),
        name="cp-sizing-backing-pdb-max-unavailable-zero",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    messaging:\n"
            "      podDisruptionBudget:\n"
            "        maxUnavailable: 0\n"
        ),
    ),
    Fixture(
        filename="169-horizon-session-backend-unknown.yaml",
        comment=(
            "services.horizon.session.backend of Database is outside the Enum marker of the\n"
            "embedded horizon SessionSpec, copied into the ControlPlane CRD, so the schema\n"
            "answers before the webhook's delegated ValidateSession runs."
        ),
        name="cp-horizon-session-backend-unknown",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      session:\n"
            "        backend: Database\n"
        ),
    ),
    Fixture(
        filename="170-horizon-session-extraconfig-session-engine.yaml",
        comment=(
            "services.horizon.extraConfig.SESSION_ENGINE beside a services.horizon.session\n"
            "block would win the child's render-time merge and drop the block. No schema\n"
            "rule sees extraConfig; the webhook's delegated ValidateSession rejects it."
        ),
        name="cp-horizon-session-extraconfig-engine",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      session:\n"
            "        backend: Cache\n"
            "      extraConfig:\n"
            '        SESSION_ENGINE: "django.contrib.sessions.backends.signed_cookies"\n'
        ),
    ),
    Fixture(
        filename="171-horizon-session-cache-extraconfig-caches.yaml",
        comment=(
            "services.horizon.extraConfig.CACHES while services.horizon.session.backend is\n"
            "Cache would replace the child's CACHES whole and drop the \"sessions\" alias.\n"
            "The webhook's delegated ValidateSession rejects it (webhook-only)."
        ),
        name="cp-horizon-session-extraconfig-caches",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        horizon=(
            "    horizon:\n"
            "      session:\n"
            "        backend: Cache\n"
            "      extraConfig:\n"
            "        CACHES:\n"
            "          default:\n"
            "            BACKEND: django.core.cache.backends.locmem.LocMemCache\n"
        ),
    ),
    Fixture(
        filename="172-neutron-bgp-below-2026-2.yaml",
        comment=(
            "services.neutron.bgp on a 2026.1 ControlPlane. The ovn-bgp service plugin and\n"
            "agent extension exist from neutron 29.0.0 (2026.2) on, and the block is\n"
            "projected onto the Neutron child unchanged, where the child's webhook would\n"
            "reject it on every pass. validateNeutron runs the child's rules through\n"
            "neutronv1alpha1.ValidateBGP (webhook-only). Both MTUs are set, so the release\n"
            "floor is the only violation."
        ),
        name="cp-neutron-bgp-below-2026-2",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      bgp: {}\n"
            + "      mtu:\n"
            + "        physicalNetwork: 9000\n"
            + "        nodeNetwork: 1500\n"
        ),
    ),
    Fixture(
        filename="173-neutron-bgp-without-mtu.yaml",
        comment=(
            "services.neutron.bgp without services.neutron.mtu on 2026.2. The fabric\n"
            "contract fixes both MTUs, and an unset path_mtu sizes the Geneve networks from\n"
            "the provider network's MTU, so the child's webhook requires both fields beside\n"
            "spec.bgp; the mirror in validateNeutron rejects the ControlPlane first\n"
            "(webhook-only). The release is 2026.2, so the missing MTUs are the only\n"
            "violation."
        ),
        name="cp-neutron-bgp-without-mtu",
        release="2026.2",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=VALID_NEUTRON + "      bgp: {}\n",
    ),
    Fixture(
        filename="174-neutron-bgp-vrf-ids-equal.yaml",
        comment=(
            "services.neutron.bgp.mainRouterVRFID 10 equals the chassisRouterVRFID the schema\n"
            "defaults to 10. One VRF cannot both announce the provider routes and learn the\n"
            "leaf defaults, so the child's webhook rejects equal ids, and the mirror in\n"
            "validateNeutron rejects the ControlPlane first (webhook-only). Release and MTUs\n"
            "are valid, so the equal ids are the only violation."
        ),
        name="cp-neutron-bgp-vrf-ids-equal",
        release="2026.2",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      bgp:\n"
            + "        mainRouterVRFID: 10\n"
            + "      mtu:\n"
            + "        physicalNetwork: 9000\n"
            + "        nodeNetwork: 1500\n"
        ),
    ),
    Fixture(
        filename="175-sizing-horizon-api-threads-zero.yaml",
        comment=(
            "spec.sizing.horizon.api.threads of zero violates the Minimum=1 marker on\n"
            "ProcessSizingSpec, the bound the Horizon child's spec.uwsgi.threads carries.\n"
            "The schema answers (schema-only, as for the service API branch)."
        ),
        name="cp-sizing-horizon-api-threads-zero",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    horizon:\n"
            "      api:\n"
            "        threads: 0\n"
        ),
    ),
    Fixture(
        filename="176-sizing-database-max-connections-below-minimum.yaml",
        comment=(
            "spec.sizing.database.maxConnections of 9 violates the Minimum=10 marker;\n"
            "the webhook mirrors it with \"must be between 10 and 100000\"."
        ),
        name="cp-sizing-db-max-connections-below-minimum",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        sizing=(
            "  sizing:\n"
            "    database:\n"
            "      maxConnections: 9\n"
        ),
    ),
    # --- transition wave H: Cinder entry type freeze
    #     (Test: c5c3-invalid-cr-cinder-type-freeze) ---
    Fixture(
        filename="153-transition-base-cinder-rbd.yaml",
        comment=(
            "Accepted base for the Cinder type-freeze test: a Managed ControlPlane with the\n"
            "NFS volume entry nfs1, the RBD volume entry rbd1 and the NFS backup entry\n"
            "nfsbk. Brownfield throughout, and the plane stays gated on KeystoneReady, so\n"
            "the base provisions nothing and leaves no side effects for the later steps."
        ),
        name="cp-transition-h",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=VALID_CINDER + VALID_CINDER_RBD_ENTRY + VALID_CINDER_BACKUP_NFS,
    ),
    Fixture(
        filename="154-transition-cinder-backend-type-flip.yaml",
        comment=(
            "UPDATE turning nfs1 into an RBD backend under the same name is rejected by the\n"
            "CEL transition rule on CinderBackendEntry: the volumes on a backend were\n"
            "created by its driver. The entry carries an rbd block and no nfs block, so the\n"
            "union rules pass and the freeze is the only violation. Chainsaw applies an\n"
            "UPDATE as an RFC 7386 JSON merge patch, which replaces the backends list whole,\n"
            "so the omitted nfs block is gone without an explicit null."
        ),
        name="cp-transition-h",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            "    cinder:\n"
            "      backends:\n"
            "      - name: nfs1\n"
            "        type: RBD\n"
            + cinder_rbd_block()
            + VALID_CINDER_RBD_ENTRY
            + VALID_CINDER_BACKUP_NFS
        ),
    ),
    Fixture(
        filename="155-transition-cinder-backup-type-flip.yaml",
        comment=(
            "UPDATE turning nfsbk into an RBD backup target under the same name is rejected\n"
            "by the CEL transition rule on CinderBackupBackendEntry: a restore reads a\n"
            "backup with the driver that wrote it. nfs is explicitly nulled for the reason\n"
            "fixture 94 gives: Chainsaw applies an UPDATE as an RFC 7386 JSON merge patch,\n"
            "and backupBackend is an object, so an omitted nfs block would be RETAINED from\n"
            "the base and trip the NFS union rule beside the freeze."
        ),
        name="cp-transition-h",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            VALID_CINDER
            + VALID_CINDER_RBD_ENTRY
            + cinder_backup_head("nfsbk", "RBD")
            + "        nfs: null\n"
            + VALID_CINDER_BACKUP_RBD_BLOCK
        ),
    ),
    Fixture(
        filename="156-transition-cinder-backup-rename-to-rbd.yaml",
        comment=(
            "UPDATE replacing nfsbk with the RBD backup target rbdbk is admitted: a new name\n"
            "projects a new satellite, and the reconciler prunes the old one before it\n"
            "projects the new one. nfs is explicitly nulled, as in the previous step, so the\n"
            "merge patch does not retain the base's nfs block."
        ),
        name="cp-transition-h",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        cinder=(
            VALID_CINDER
            + VALID_CINDER_RBD_ENTRY
            + cinder_backup_head("rbdbk", "RBD")
            + "        nfs: null\n"
            + VALID_CINDER_BACKUP_RBD_BLOCK
        ),
    ),
    # --- transition wave I: openStackRelease downgrade
    #     (Test: c5c3-invalid-cr-release-downgrade) ---
    Fixture(
        filename="158-transition-base-release.yaml",
        comment=(
            "Accepted base for the release-downgrade test: a brownfield,\n"
            f"keystone-unset (staged-adoption) ControlPlane at {DOWNGRADE_BASE_RELEASE}. It projects no\n"
            "service child, so the persisting base provisions nothing and pulls no "
            f"{DOWNGRADE_BASE_RELEASE}\n"
            "image."
        ),
        name="cp-transition-i",
        release=DOWNGRADE_BASE_RELEASE,
        keystone="",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="159-transition-release-downgrade.yaml",
        comment=(
            "UPDATE lowering spec.openStackRelease of the accepted base from "
            f"{DOWNGRADE_BASE_RELEASE} to\n"
            f"{VALID_RELEASE} is rejected by the validating webhook (validateReleaseChange): the\n"
            "migrations are forward-only, so an older release needs the data of a dump, and no\n"
            "DatabaseRestore in the namespace allows it. The release is the only change against\n"
            f"the base, and {VALID_RELEASE} is the release floor, so the downgrade error is the only\n"
            "one. Webhook-only, no CEL transition rule."
        ),
        name="cp-transition-i",
        keystone="",
        infrastructure=MANAGED_INFRA,
    ),
    # --- Keystone adoption (issue #1949, create-rejection matrix) ---
    Fixture(
        filename="177-adoption-installed-release-pattern.yaml",
        comment=(
            "services.keystone.adoption.installedRelease 2026.3 violates the CRD pattern\n"
            "^\\d{4}\\.[12]$: OpenStack ships a .1 and a .2 release per year, so no Keystone\n"
            "runs 2026.3."
        ),
        name="cp-adoption-release-pattern",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      adoption:\n"
            + '        installedRelease: "2026.3"\n'
            + "        fernetKeysSecretRef:\n"
            + "          name: kolla-fernet-keys\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="178-external-adoption-without-infrastructure.yaml",
        comment=(
            "services.keystone.adoption in External mode without spec.infrastructure is\n"
            "rejected by the webhook (cross-field): the attach check validates the database\n"
            "and cache the block names, so there would be nothing to check."
        ),
        name="cp-adoption-without-infra",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
    ),
    Fixture(
        filename="179-adoption-database-clusterref.yaml",
        comment=(
            "spec.infrastructure.database.clusterRef beside an External-mode adoption is\n"
            "rejected by the webhook: the existing Keystone's database is brownfield, so\n"
            "the block names it by host. The database also lacks the host the webhook\n"
            "requires, which the same response reports."
        ),
        name="cp-adoption-db-clusterref",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=(
            "  infrastructure:\n"
            "    database:\n"
            "      clusterRef:\n"
            "        name: openstack-db\n"
            "      database: openstack\n"
            "      secretRef:\n"
            "        name: db-creds\n"
            "    cache:\n"
            "      backend: dogpile.cache.pymemcache\n"
            "      servers:\n"
            "      - mc:11211\n"
        ),
    ),
    Fixture(
        filename="180-adoption-cache-clusterref.yaml",
        comment=(
            "spec.infrastructure.cache.clusterRef beside an External-mode adoption is\n"
            "rejected by the webhook: the existing Keystone's cache is brownfield, so the\n"
            "block names it by its servers. The cache also lacks the servers the webhook\n"
            "requires, which the same response reports."
        ),
        name="cp-adoption-cache-clusterref",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=(
            "  infrastructure:\n"
            "    database:\n"
            "      host: db.example.com\n"
            "      database: openstack\n"
            "      secretRef:\n"
            "        name: db-creds\n"
            "    cache:\n"
            "      backend: dogpile.cache.pymemcache\n"
            "      clusterRef:\n"
            "        name: openstack-memcached\n"
        ),
    ),
    Fixture(
        filename="181-adoption-messaging.yaml",
        comment=(
            "spec.infrastructure.messaging beside an External-mode adoption is rejected by\n"
            "the webhook: Keystone consumes no message bus, and an External-mode\n"
            "ControlPlane projects no service that would."
        ),
        name="cp-adoption-messaging",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
    ),
    Fixture(
        filename="183-adoption-keystone-targetclusterref.yaml",
        comment=(
            "services.keystone.targetClusterRef beside an External-mode adoption without a\n"
            "services.keystone.namespace is rejected by the webhook: the ControlPlane's own\n"
            "namespace stays on the management cluster, so a Keystone on a target cluster\n"
            "needs a namespace of its own."
        ),
        name="cp-adoption-target-cluster",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + "      targetClusterRef:\n"
            + "        name: edge-1\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="184-adoption-dedicated-backing-services.yaml",
        comment=(
            "services.keystone.dedicatedBackingServices beside an adoption violates the CEL\n"
            "rule: the adopted Keystone keeps the database and cache spec.infrastructure\n"
            "names. The fixture is Managed so this rule is the only one the schema reports."
        ),
        name="cp-adoption-dedicated",
        keystone=ADOPTING_MANAGED_KEYSTONE + VALID_DEDICATED_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="185-adoption-external-released.yaml",
        comment=(
            "services.keystone.adoption.keyRotation Released in External mode violates the\n"
            "CEL rule: the existing Keystone still serves, so the Fernet keys stay frozen.\n"
            "The block names a backend, so the Released-needs-backends rule stays quiet."
        ),
        name="cp-adoption-external-released",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + "        keyRotation: Released\n"
            + "        existingBackends:\n"
            + "        - keystone.kolla:5000\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="186-adoption-external-catalog-managed.yaml",
        comment=(
            "services.keystone.adoption.catalogManagement Managed in External mode violates\n"
            "the CEL rule: the catalog rows stay imported until the switch to Managed."
        ),
        name="cp-adoption-external-catalog",
        keystone=ADOPTING_EXTERNAL_KEYSTONE + "        catalogManagement: Managed\n",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="187-adoption-release-mismatch.yaml",
        comment=(
            "services.keystone.adoption.installedRelease 2025.2 beside spec.openStackRelease\n"
            f"{VALID_RELEASE} is rejected by the webhook (cross-field): the takeover runs the\n"
            "release the existing Keystone runs, so its schema matches the image."
        ),
        name="cp-adoption-release-mismatch",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "      adoption:\n"
            + '        installedRelease: "2025.2"\n'
            + "        fernetKeysSecretRef:\n"
            + "          name: kolla-fernet-keys\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="188-adoption-endpointtype-mismatch.yaml",
        comment=(
            "services.keystone.adoption.endpointType internal beside the external block's\n"
            "default public violates the CEL rule: the K-ORC credentials keep the endpoint\n"
            "type across the switch to Managed, so both blocks name the same one."
        ),
        name="cp-adoption-endpoint-type",
        keystone=ADOPTING_EXTERNAL_KEYSTONE + "        endpointType: internal\n",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="189-adoption-identityservicename-mismatch.yaml",
        comment=(
            "services.keystone.adoption.identityServiceName keystone beside an external\n"
            "block without catalog.identityServiceName violates the CEL rule: the catalog\n"
            "imports filter on the same service name before and after the switch."
        ),
        name="cp-adoption-identity-service",
        keystone=ADOPTING_EXTERNAL_KEYSTONE + "        identityServiceName: keystone\n",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="190-adoption-managed-create.yaml",
        comment=(
            "A ControlPlane created in Managed mode with services.keystone.adoption is\n"
            "rejected by the webhook (ValidateCreate): an adoption starts in External mode,\n"
            "where the attach check validates the existing Keystone's backing services."
        ),
        name="cp-adoption-managed-create",
        keystone=ADOPTING_MANAGED_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="191-adoption-backend-not-hostport.yaml",
        comment=(
            "services.keystone.adoption.existingBackends entry keystone.kolla without a port\n"
            "violates the CRD items pattern: the stop check opens a TCP connection to each\n"
            "entry, so each names a host:port address."
        ),
        name="cp-adoption-backend-pattern",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + "        existingBackends:\n"
            + "        - keystone.kolla\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="192-adoption-backends-too-many.yaml",
        comment=(
            "Seventeen services.keystone.adoption.existingBackends entries violate the CRD\n"
            "MaxItems marker of 16, which bounds the stop check's connection attempts."
        ),
        name="cp-adoption-backends-max",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + "        existingBackends:\n"
            + "        - keystone-0.kolla:5000\n"
            + "        - keystone-1.kolla:5000\n"
            + "        - keystone-2.kolla:5000\n"
            + "        - keystone-3.kolla:5000\n"
            + "        - keystone-4.kolla:5000\n"
            + "        - keystone-5.kolla:5000\n"
            + "        - keystone-6.kolla:5000\n"
            + "        - keystone-7.kolla:5000\n"
            + "        - keystone-8.kolla:5000\n"
            + "        - keystone-9.kolla:5000\n"
            + "        - keystone-10.kolla:5000\n"
            + "        - keystone-11.kolla:5000\n"
            + "        - keystone-12.kolla:5000\n"
            + "        - keystone-13.kolla:5000\n"
            + "        - keystone-14.kolla:5000\n"
            + "        - keystone-15.kolla:5000\n"
            + "        - keystone-16.kolla:5000\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="193-adoption-released-no-backends.yaml",
        comment=(
            "services.keystone.adoption.keyRotation Released without existingBackends\n"
            "violates the CEL rule: the stop check that gates the release needs the\n"
            "addresses of the existing Keystone. The fixture is Managed, so this rule is the\n"
            "only one the schema reports and the webhook never runs."
        ),
        name="cp-adoption-released-no-backends",
        keystone=ADOPTING_MANAGED_KEYSTONE + "        keyRotation: Released\n",
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="194-adoption-external-ca-bundle.yaml",
        comment=(
            "services.keystone.external.caBundleSecretRef beside an adoption violates the\n"
            "CEL rule: after the switch to Managed the K-ORC credentials carry no CA bundle\n"
            "for the catalog's identity endpoint."
        ),
        name="cp-adoption-ca-bundle",
        keystone=(
            VALID_EXTERNAL_KEYSTONE
            + "        caBundleSecretRef:\n"
            + "          name: keystone-ca\n"
            + VALID_ADOPTION
        ),
        infrastructure=MANAGED_INFRA,
    ),
    # --- transition wave J: the gated External to Managed flip
    #     (Test: c5c3-invalid-cr-adoption-flip) ---
    Fixture(
        filename="196-transition-base-external-adoption.yaml",
        comment=(
            "Accepted base for the adoption-flip test: an External ControlPlane with the\n"
            "adoption attached and the brownfield database and cache it names. With the\n"
            "operator running, the attach check parks it on AttachInputsMissing, because\n"
            "the import Secret kolla-fernet-keys does not exist; AdoptionReady never turns\n"
            "True, which every flip below relies on or is indifferent to."
        ),
        name="cp-transition-j",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="182-adoption-keystone-namespace.yaml",
        comment=(
            "UPDATE adding services.keystone.namespace to the accepted base while it stays\n"
            "in External mode is rejected by the webhook: an adoption declares its placement\n"
            "in the update that adds it, and cannot change it afterwards."
        ),
        name="cp-transition-j",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + "      namespace:\n"
            + "        name: identity\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="197-transition-adoption-flip-unvalidated.yaml",
        comment=(
            "UPDATE switching the accepted base to Managed with nothing else changed is\n"
            "rejected by the webhook: no attach check has validated the base's generation.\n"
            "external is nulled as in 18-transition-to-managed.yaml."
        ),
        name="cp-transition-j",
        keystone=ADOPTION_FLIP_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="198-transition-adoption-flip-infrastructure-changed.yaml",
        comment=(
            "UPDATE switching the accepted base to Managed while it changes the cache\n"
            "servers is rejected by the webhook: the switch takes over exactly the\n"
            "coordinates the attach check validated."
        ),
        name="cp-transition-j",
        keystone=ADOPTION_FLIP_KEYSTONE,
        infrastructure=MANAGED_INFRA.replace("      - mc:11211\n", "      - mc-2:11211\n"),
    ),
    Fixture(
        filename="199-transition-adoption-flip-adoption-changed.yaml",
        comment=(
            "UPDATE switching the accepted base to Managed while it adds\n"
            "services.keystone.adoption.existingBackends is rejected by the webhook: the\n"
            "adoption block the attach check saw is the one the switch takes over."
        ),
        name="cp-transition-j",
        keystone=(
            ADOPTION_FLIP_KEYSTONE
            + "        existingBackends:\n"
            + "        - keystone.kolla:5000\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="200-transition-adoption-flip-admin-credential-changed.yaml",
        comment=(
            "UPDATE switching the accepted base to Managed while it points\n"
            "spec.korc.adminCredential at another Secret is rejected by the webhook: the\n"
            "admin password the existing Keystone accepts is the one the takeover keeps."
        ),
        name="cp-transition-j",
        keystone=ADOPTION_FLIP_KEYSTONE,
        infrastructure=MANAGED_INFRA,
        korc_password_secret="other-admin",
    ),
    Fixture(
        filename="201-transition-adoption-flip-image.yaml",
        comment=(
            "UPDATE switching the accepted base to Managed with services.keystone.image set\n"
            "violates the CEL rule: while the key rotation is Paused the adopted Keystone\n"
            "runs the image of the installed release."
        ),
        name="cp-transition-j",
        keystone=(
            ADOPTION_FLIP_KEYSTONE
            + "      image:\n"
            + "        repository: ghcr.io/c5c3/keystone\n"
            + "        tag: dev\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="202-adoption-database-move-external.yaml",
        comment=(
            "services.keystone.adoption.databaseMove in External mode is rejected by the\n"
            "webhook: the move copies the data of a Keystone the ControlPlane already runs\n"
            "in Managed mode."
        ),
        name="cp-adoption-database-move-external",
        keystone=ADOPTING_EXTERNAL_KEYSTONE + VALID_DATABASE_MOVE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="203-adoption-database-move-paused.yaml",
        comment=(
            "services.keystone.adoption.databaseMove while keyRotation is Paused is rejected\n"
            "by the webhook: the existing Keystone must be stopped before its database moves.\n"
            "The create is Managed, so the webhook also reports that an adoption starts in\n"
            "External mode."
        ),
        name="cp-adoption-database-move-paused",
        keystone=ADOPTING_MANAGED_KEYSTONE + VALID_DATABASE_MOVE,
        infrastructure=DATABASE_MOVE_INFRA,
    ),
    Fixture(
        filename="204-adoption-database-move-host.yaml",
        comment=(
            "services.keystone.adoption.databaseMove beside a brownfield\n"
            "spec.infrastructure.database is rejected by the webhook: the block names where\n"
            "the data comes from, spec.infrastructure.database.clusterRef where it goes."
        ),
        name="cp-adoption-database-move-host",
        keystone=ADOPTING_MANAGED_KEYSTONE + RELEASED_KEY_ROTATION + VALID_DATABASE_MOVE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="205-adoption-database-move-node-pattern.yaml",
        comment=(
            "services.keystone.adoption.databaseMove.source.nodes entry db-0.example.com\n"
            "without a port violates the CRD items pattern: the freeze ends sessions and the\n"
            "prerequisites check reads options on each node, so each names host:port."
        ),
        name="cp-adoption-database-move-nodes",
        keystone=(
            ADOPTING_EXTERNAL_KEYSTONE
            + VALID_DATABASE_MOVE
            + "            nodes:\n"
            + "            - db-0.example.com\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="206-adoption-database-move-shared-glance.yaml",
        comment=(
            "services.glance without a dedicated database beside a database move is\n"
            "rejected by the webhook: only Keystone's data moves, so a service on the shared\n"
            "database would be repointed at an empty one."
        ),
        name="cp-adoption-database-move-glance",
        keystone=ADOPTING_MANAGED_KEYSTONE + RELEASED_KEY_ROTATION + VALID_DATABASE_MOVE,
        infrastructure=DATABASE_MOVE_INFRA,
        glance=VALID_GLANCE,
    ),
    Fixture(
        filename="212-certificate-authority-issuerref-name-empty.yaml",
        comment=(
            "certificateAuthority.issuerRef with an empty name must be rejected: the schema\n"
            "holds the name at one character or more."
        ),
        name="cp-ca-issuer-name",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        certificate_authority='  certificateAuthority:\n    issuerRef:\n      name: ""\n',
    ),
    Fixture(
        filename="213-certificate-authority-issuerref-kind-invalid.yaml",
        comment=(
            "certificateAuthority.issuerRef.kind outside Issuer and ClusterIssuer must be\n"
            "rejected by the schema enum."
        ),
        name="cp-ca-issuer-kind",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        certificate_authority=(
            "  certificateAuthority:\n"
            "    issuerRef:\n"
            "      name: corporate-ca\n"
            "      kind: VaultIssuer\n"
        ),
    ),
    Fixture(
        filename="214-certificate-authority-additional-trust-duplicate.yaml",
        comment=(
            "A Secret key listed twice in certificateAuthority.additionalTrustBundleSecretRefs\n"
            "must be rejected by the webhook. An omitted key is ca.crt, so the two entries are\n"
            "the same one."
        ),
        name="cp-ca-additional-duplicate",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        certificate_authority=(
            "  certificateAuthority:\n"
            "    additionalTrustBundleSecretRefs:\n"
            "    - name: corporate-root\n"
            "    - name: corporate-root\n"
            "      key: ca.crt\n"
        ),
    ),
    Fixture(
        filename="229-database-clear-text-unknown.yaml",
        comment=(
            "infrastructure.databaseClearText must be WaitForOrders or Refuse, so the enum of\n"
            "the schema rejects any other value."
        ),
        name="cp-database-clear-text-unknown",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA + "    databaseClearText: Never\n",
    ),
    Fixture(
        filename="230-database-tls-host-without-ca.yaml",
        comment=(
            "An enabled tls block on a host database must name the CA the server certificate\n"
            "is verified against: the operator derives one only from a MariaDB CR. The webhook\n"
            "answers, because the schema leaves caBundleSecretRef optional."
        ),
        name="cp-database-tls-without-ca",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA.replace(
            "        name: db-creds\n",
            "        name: db-creds\n      tls:\n        mode: verify-full\n",
        ),
    ),
    Fixture(
        filename="231-adoption-database-move-tls-without-ca.yaml",
        comment=(
            "An enabled services.keystone.adoption.databaseMove.source.tls without a CA\n"
            "reference is rejected by the webhook: the move Jobs and the replication channel\n"
            "verify the source, and no MariaDB CR names a CA for it."
        ),
        name="cp-adoption-database-move-no-ca",
        keystone=(
            ADOPTING_MANAGED_KEYSTONE
            + RELEASED_KEY_ROTATION
            + VALID_DATABASE_MOVE
            + "            tls:\n"
            + "              mode: verify-full\n"
        ),
        infrastructure=DATABASE_MOVE_INFRA,
    ),
    Fixture(
        filename="241-api-tls-mode-invalid.yaml",
        comment=(
            "spec.apiTLS.mode must be verify-full or disabled, so the enum of the schema\n"
            "rejects require: a client that checks no certificate is not offered."
        ),
        name="cp-api-tls-mode-invalid",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        api_tls="  apiTLS:\n    mode: require\n",
    ),
    Fixture(
        filename="242-api-tls-clear-text-invalid.yaml",
        comment=(
            "spec.apiTLS.clearText must be WaitForOrders, Refuse or Accept, so the enum of\n"
            "the schema rejects any other value."
        ),
        name="cp-api-tls-clear-text-invalid",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        api_tls="  apiTLS:\n    clearText: Never\n",
    ),
    Fixture(
        filename="243-cache-tls-mode-invalid.yaml",
        comment=(
            "infrastructure.cache.tls.mode must be verify-full or disabled, so the enum of the\n"
            "schema rejects require: a client that checks no certificate is not offered."
        ),
        name="cp-cache-tls-mode-invalid",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA.replace(
            "      - mc:11211\n",
            "      - mc:11211\n      tls:\n        mode: require\n",
        ),
    ),
    Fixture(
        filename="244-cache-tls-servers-without-cabundle.yaml",
        comment=(
            "infrastructure.cache.tls beside servers must name the CA the server certificate\n"
            "is verified against: the operator derives one only from a Memcached CR. The CEL\n"
            "rule on commonv1.CacheSpec answers before the validating webhook."
        ),
        name="cp-cache-tls-without-ca",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA.replace(
            "      - mc:11211\n",
            "      - mc:11211\n      tls: {}\n",
        ),
    ),
    Fixture(
        filename="245-database-backup-schedule-invalid.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.schedule must be a cron expression the CronJob\n"
            "controller parses. No schema rule expresses the grammar, so the webhook answers."
        ),
        name="cp-database-backup-schedule",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      schedule: every night\n"
        ),
    ),
    Fixture(
        filename="246-database-backup-before-upgrade-invalid.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.beforeUpgrade must be Required or Skip, so the\n"
            "enum of the schema rejects any other value."
        ),
        name="cp-database-backup-before-upgrade",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      beforeUpgrade: Never\n"
        ),
    ),
    Fixture(
        filename="247-database-backup-retention-zero.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.retentionDays must be at least 1, so the schema\n"
            "rejects 0: it would ask for no dump to be kept."
        ),
        name="cp-database-backup-retention",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      retentionDays: 0\n"
        ),
    ),
    Fixture(
        filename="248-database-backup-storage-size-invalid.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.storage.size takes Mi, Gi or Ti, so the pattern\n"
            "of the schema rejects a decimal unit."
        ),
        name="cp-database-backup-storage-size",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      storage:\n"
            "        size: 10G\n"
        ),
    ),
    Fixture(
        filename="249-database-backup-s3-endpoint-http.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.s3.endpoint must be https, so the pattern of the\n"
            "schema rejects http: the upload carries the access key and password hashes."
        ),
        name="cp-database-backup-s3-endpoint",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      s3:\n"
            "        bucket: c5c3-backups\n"
            "        endpoint: http://s3.example.com\n"
            "        credentialsSecretRef:\n"
            "          name: backup-s3\n"
        ),
    ),
    Fixture(
        filename="250-database-backup-s3-bucket-empty.yaml",
        comment=(
            "spec.infrastructure.databaseBackup.s3.bucket must not be empty, so the minimum\n"
            "length of the schema rejects it."
        ),
        name="cp-database-backup-s3-bucket",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA
        + (
            "    databaseBackup:\n"
            "      s3:\n"
            "        bucket: ''\n"
            "        endpoint: https://s3.example.com\n"
            "        credentialsSecretRef:\n"
            "          name: backup-s3\n"
        ),
    ),
    # --- transition wave K: the declare of a database move
    #     (Test: c5c3-invalid-cr-database-move) ---
    Fixture(
        filename="207-transition-base-database-move.yaml",
        comment=(
            "Accepted base for the database-move test: an External ControlPlane with the\n"
            "adoption attached and the brownfield database and cache it names, as in\n"
            "196-transition-base-external-adoption.yaml. No Managed adoption can be reached\n"
            "without a real attach check, so each update below also switches to Managed;\n"
            "the webhook judges the database change of that update all the same."
        ),
        name="cp-transition-k",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="208-transition-database-mode-without-move.yaml",
        comment=(
            "UPDATE replacing spec.infrastructure.database.host with clusterRef without\n"
            "services.keystone.adoption.databaseMove is rejected by the webhook's database\n"
            "freeze: only a declared move changes the mode."
        ),
        name="cp-transition-k",
        keystone=ADOPTION_FLIP_KEYSTONE,
        infrastructure=DATABASE_MOVE_INFRA_UPDATE,
    ),
    Fixture(
        filename="209-transition-database-move-foreign-host.yaml",
        comment=(
            "UPDATE declaring a database move whose source.host differs from the former\n"
            "spec.infrastructure.database.host is rejected by the webhook: the block repeats\n"
            "the coordinates that left spec.infrastructure.database."
        ),
        name="cp-transition-k",
        keystone=ADOPTION_FLIP_KEYSTONE
        + VALID_DATABASE_MOVE.replace("            host: db.example.com\n", "            host: db-other.example.com\n"),
        infrastructure=DATABASE_MOVE_INFRA_UPDATE,
    ),
    Fixture(
        filename="210-transition-database-move-cache-changed.yaml",
        comment=(
            "UPDATE declaring a database move while it changes the cache servers is rejected\n"
            "by the webhook: the declare changes nothing but spec.infrastructure.database and\n"
            "services.keystone.adoption.databaseMove."
        ),
        name="cp-transition-k",
        keystone=ADOPTION_FLIP_KEYSTONE + VALID_DATABASE_MOVE,
        infrastructure=DATABASE_MOVE_INFRA_UPDATE.replace("      - mc:11211\n", "      - mc-2:11211\n"),
    ),
    Fixture(
        filename="232-transition-database-move-tls-added.yaml",
        comment=(
            "UPDATE declaring a database move with source.tls enabled from a database without\n"
            "tls is rejected by the webhook: the block repeats how Keystone reached the\n"
            "database, and Keystone reached this one in clear text."
        ),
        name="cp-transition-k",
        keystone=ADOPTION_FLIP_KEYSTONE + DATABASE_MOVE_FROM_TLS,
        infrastructure=DATABASE_MOVE_INFRA_UPDATE,
    ),
    # --- transition wave L: the declare of a database move from a TLS database
    #     (Test: c5c3-invalid-cr-database-move-tls) ---
    Fixture(
        filename="233-transition-base-database-move-tls.yaml",
        comment=(
            "Accepted base for the database-move-tls test: 207-transition-base-database-move.yaml\n"
            "with an enabled tls block on the brownfield database."
        ),
        name="cp-transition-l",
        keystone=ADOPTING_EXTERNAL_KEYSTONE,
        infrastructure=MANAGED_INFRA.replace(
            "        name: db-creds\n", "        name: db-creds\n" + DATABASE_TLS
        ),
    ),
    Fixture(
        filename="234-transition-database-move-tls-dropped.yaml",
        comment=(
            "UPDATE declaring a database move without source.tls from a database with tls\n"
            "enabled is rejected by the webhook: the move would read the database in clear\n"
            "text."
        ),
        name="cp-transition-l",
        keystone=ADOPTION_FLIP_KEYSTONE + VALID_DATABASE_MOVE,
        infrastructure=DATABASE_MOVE_INFRA_UPDATE.replace("      host: null\n", "      host: null\n      tls: null\n"),
    ),
    Fixture(
        filename="211-neutron-serviceplugins-operator-name.yaml",
        comment=(
            "services.neutron.servicePlugins naming ovn-bgp. The list is projected onto the\n"
            "Neutron child unchanged, where the child's webhook would reject the name on\n"
            "every pass: spec.bgp loads that plugin, together with the VRF ids it needs and\n"
            "the cleanup after its removal. validateNeutron runs the child's rule through\n"
            "neutronv1alpha1.ValidateServicePlugins (webhook-only)."
        ),
        name="cp-neutron-plugin-ovn-bgp",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        neutron=(
            VALID_NEUTRON
            + "      servicePlugins:\n"
            + "      - name: ovn-bgp\n"
        ),
    ),
    # --- error tracking (spec.errorTracking and the services.keystone override) ---
    Fixture(
        filename="215-errortracking-environment-invalid.yaml",
        comment=(
            "spec.errorTracking.environment with a slash. Rejected by the CRD pattern on the\n"
            "embedded commonv1.ErrorTrackingSpec (schema)."
        ),
        name="cp-errortracking-environment",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        error_tracking=VALID_ERROR_TRACKING + "    environment: prod/eu\n",
    ),
    Fixture(
        filename="216-keystone-errortracking-disabled-with-dsn.yaml",
        comment=(
            "services.keystone.errorTracking with enabled: false beside a dsnSecretRef, which\n"
            "the switch would discard. Rejected by the CEL rule on ServiceErrorTrackingSpec."
        ),
        name="cp-keystone-errortracking-disabled",
        keystone=(
            "      mode: Managed\n"
            "      errorTracking:\n"
            "        enabled: false\n"
            "        dsnSecretRef:\n"
            "          name: identity-dsn\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="217-external-with-keystone-errortracking.yaml",
        comment=(
            "services.keystone.errorTracking in External mode, where no Keystone workload\n"
            "reports errors. Rejected by the CEL rule on ServiceKeystoneSpec."
        ),
        name="cp-external-keystone-errortracking",
        keystone=VALID_EXTERNAL_KEYSTONE + "      errorTracking:\n        environment: identity\n",
    ),
    Fixture(
        filename="218-keystone-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Keystone child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-keystone-errortracking-merged",
        keystone=(
            "      mode: Managed\n"
            "      errorTracking:\n"
            "        ignoreLoggers:\n"
            + "".join(f"        - identity{i}\n" for i in range(40))
        ),
        infrastructure=MANAGED_INFRA,
        error_tracking=(
            VALID_ERROR_TRACKING
            + "    ignoreLoggers:\n"
            + "".join(f"    - shared{i}\n" for i in range(40))
        ),
    ),
    Fixture(
        filename="219-keystone-errortracking-environment-invalid.yaml",
        comment=(
            "services.keystone.errorTracking.environment with a slash. Rejected by the CRD\n"
            "pattern on ServiceErrorTrackingSpec (schema)."
        ),
        name="cp-keystone-errortracking-environment",
        keystone=(
            "      mode: Managed\n"
            "      errorTracking:\n"
            "        environment: prod/eu\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="220-keystone-errortracking-ignorelogger-invalid.yaml",
        comment=(
            "A services.keystone.errorTracking.ignoreLoggers entry with a comma, the separator\n"
            "of the environment variable the entries reach the container in. Rejected by the\n"
            "CRD items pattern on ServiceErrorTrackingSpec (schema)."
        ),
        name="cp-keystone-errortracking-logger",
        keystone=(
            "      mode: Managed\n"
            "      errorTracking:\n"
            "        ignoreLoggers:\n"
            "        - keystone,oslo\n"
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="221-keystone-errortracking-ignoreloggers-too-many.yaml",
        comment=(
            "A services.keystone.errorTracking.ignoreLoggers list of 65 entries. Rejected by\n"
            "the MaxItems marker on ServiceErrorTrackingSpec (schema)."
        ),
        name="cp-keystone-errortracking-too-many",
        keystone=(
            "      mode: Managed\n"
            "      errorTracking:\n"
            "        ignoreLoggers:\n"
            + "".join(f"        - identity{i}\n" for i in range(65))
        ),
        infrastructure=MANAGED_INFRA,
    ),
    Fixture(
        filename="222-horizon-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Horizon child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-horizon-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        horizon="    horizon:\n" + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="223-glance-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Glance child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-glance-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        glance=VALID_GLANCE + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="224-placement-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Placement child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-placement-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        placement="    placement:\n" + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="225-barbican-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Barbican child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-barbican-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        barbican=VALID_BARBICAN + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="226-neutron-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Neutron child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-neutron-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        neutron=VALID_NEUTRON + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="227-cinder-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Cinder child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-cinder-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        cinder=VALID_CINDER + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    Fixture(
        filename="228-nova-errortracking-ignoreloggers-merged-too-many.yaml",
        comment=(
            "Two ignoreLoggers lists of 40 different entries. Each is within its own bound of\n"
            "64, but the Nova child would receive the merged list of 80. Rejected by\n"
            "validateErrorTracking (webhook-only)."
        ),
        name="cp-nova-errortracking-merged",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA_WITH_BROWNFIELD_MESSAGING,
        error_tracking=ERROR_TRACKING_40_SHARED_LOGGERS,
        glance=VALID_GLANCE,
        placement="    placement: {}\n",
        neutron=VALID_NEUTRON,
        nova="    nova:\n" + ERROR_TRACKING_40_SERVICE_LOGGERS,
    ),
    # --- services.glance.quotas (issue #732, create-rejection matrix) ---
    Fixture(
        filename="251-glance-quotas-size-not-whole-mib.yaml",
        comment=(
            "services.glance.quotas.imageSizeTotal of 1536Ki is rejected by the webhook\n"
            "(validateGlanceQuotas): Keystone stores Glance's image quotas in MiB, and 1536Ki\n"
            "is 1.5Mi. A Quantity carries no marker for that, so the rule is webhook-only."
        ),
        name="cp-glance-quotas-size",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      quotas:\n"
            + "        imageSizeTotal: 1536Ki\n"
        ),
    ),
    Fixture(
        filename="252-glance-quotas-count-zero.yaml",
        comment=(
            "services.glance.quotas.imageCountTotal of 0 violates the Minimum=1 marker (CRD\n"
            "schema): a count quota of 0 would refuse every image, and K-ORC cannot create a\n"
            "registered limit of 0 at all."
        ),
        name="cp-glance-quotas-count",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      quotas:\n"
            + "        imageCountTotal: 0\n"
        ),
    ),
    Fixture(
        filename="253-glance-extraconfig-owned-use-keystone-limits.yaml",
        comment=(
            "services.glance.extraConfig setting [DEFAULT] use_keystone_limits is forbidden\n"
            "by the webhook: the key belongs to the Glance child's spec.keystoneLimits, which\n"
            "services.glance.quotas drives, and a hand-set value refuses every image create\n"
            "or drops the quotas."
        ),
        name="cp-glance-extraconfig-limits",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        glance=(
            VALID_GLANCE
            + "      extraConfig:\n"
            + "        DEFAULT:\n"
            + '          use_keystone_limits: "true"\n'
        ),
    ),
    # --- services.nova.consoleProxy.hypervisorTLS ---
    Fixture(
        filename="254-hypervisor-tls-mode-invalid.yaml",
        comment=(
            "services.nova.consoleProxy.hypervisorTLS.mode must be verify-full or disabled, so\n"
            "the enum of the schema rejects verify-ca: a console proxy that does not check the\n"
            "address of the hypervisor is not offered."
        ),
        name="cp-hypervisor-tls-mode-invalid",
        keystone="      mode: Managed\n",
        infrastructure=MANAGED_INFRA,
        nova="    nova:\n      consoleProxy:\n        hypervisorTLS:\n          mode: verify-ca\n",
    ),
)


def main() -> int:
    check = "--check" in sys.argv[1:]
    here = Path(__file__).resolve().parent
    drift = False

    for fixture in FIXTURES:
        target = here / fixture.filename
        content = fixture.render()
        if check:
            on_disk = target.read_text(encoding="utf-8") if target.exists() else None
            if on_disk != content:
                print(f"DRIFT: {fixture.filename}")
                drift = True
        else:
            target.write_text(content, encoding="utf-8")
            print(f"wrote {fixture.filename}")

    # Orphan sweep (both directions): a fixture file on disk that is not declared
    # in FIXTURES is drift too.
    declared = {fixture.filename for fixture in FIXTURES}
    for path in sorted(here.iterdir()):
        if not _FIXTURE_FILENAME_PATTERN.match(path.name):
            continue
        if path.name in declared:
            continue
        if check:
            print(f"DRIFT: orphan fixture {path.name} not declared in FIXTURES")
            drift = True
        else:
            path.unlink()
            print(f"removed orphan {path.name}")

    if check and drift:
        print("run `python3 tests/e2e/c5c3/invalid-cr/_generate.py` to regenerate")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
