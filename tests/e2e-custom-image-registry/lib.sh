#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the registry suite. The scripts of chainsaw-test.yaml source this
# file as ./lib.sh, since Chainsaw runs a script in the suite directory.
# tests/unit/ci/custom_image_registry_suite.bats tests the helpers.

# PULL_SERVICE_ACCOUNTS — the ServiceAccounts in openstack that run the
# Keystone image and get the pull secret: default, which runs the API pods
# and the db-sync Job, and the two rotation ServiceAccounts.
# shellcheck disable=SC2034 # the scripts that source this file read it
PULL_SERVICE_ACCOUNTS=(default controlplane-keystone-fernet-rotate controlplane-keystone-credential-rotate)

# pushed_ref — Print the reference under which the registry of registry.yaml
# holds the pushed image, localhost:5001/keystone@sha256:<digest>: the first
# RepoDigests line of localhost:5001/keystone:2026.1-custom1 in the local
# Docker that names that repository. docker push records the line, and step 3
# of docs/guides/run-a-custom-service-image.md reads it the same way. When
# docker image inspect fails, or prints no such line, print an error to
# stderr and return 1; the message of docker stays on stderr above it.
pushed_ref() {
  local digests line
  if digests="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' \
    localhost:5001/keystone:2026.1-custom1)"; then
    while IFS= read -r line; do
      case "$line" in
        localhost:5001/keystone@sha256:*)
          echo "$line"
          return 0
          ;;
      esac
    done <<<"$digests"
  fi
  echo "ERROR: localhost:5001/keystone:2026.1-custom1 has no digest for localhost:5001/keystone; push it first" >&2
  return 1
}
