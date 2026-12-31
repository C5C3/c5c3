# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
#
# rclone shifter for the backups of the OVN and MariaDB databases. It is the
# last container of the backup CronJobs of an OVNCentral and of a ControlPlane
# and exists only when their backup settings name an S3 bucket: an init
# container writes the snapshots or the dump to a PVC, then this container
# copies that PVC to the bucket with 'rclone copy'. A DatabaseRestore fetches a
# dump with it. Release-independent: rclone comes from the
# nixpkgs-images revision flake.lock pins, not from an OpenStack release.
#
# The image is the FHS façade of nix/lib/fhs-layout.nix without a Python
# environment, rclone, and coreutils. The façade gives the operator's
# '/bin/sh -c "rclone copy ..."' its shell and rclone the CA bundle it
# verifies the HTTPS S3 endpoint against; coreutils gives the verify script
# its 'id' and 'test'. /tmp exists with mode 1777, so rclone's temporary
# files have a home when the image runs without the CronJob's emptyDir.
#
# There is no Cmd and no Entrypoint: the operator renders the rclone command
# onto the CronJob container together with the RCLONE_S3_* environment.
#
# DEVIATION from the original build-pipeline design: the image carries the
# generic 'openstack' user and group (UID/GID 42424) itself, through the
# fakeNss entry of the façade. rclone
# brings no service account of its own, and the same identity across all
# images lets a CronJob keep one pod security context for the init container
# and this one.
{ pkgs, fhsLayout }:
let
  defaults = import ../../nix/lib/image-defaults.nix;
in
pkgs.dockerTools.streamLayeredImage {
  name = "backup-shifter";
  tag = "latest";
  inherit (defaults) created;

  contents = [
    (fhsLayout { })
    pkgs.rclone
    pkgs.coreutils
  ];

  extraCommands = "mkdir -m 1777 tmp";

  config = {
    User = "${toString defaults.uid}:${toString defaults.gid}";
    Env = defaults.env;
    Labels = defaults.labels // {
      "org.opencontainers.image.title" = "backup-shifter";
      "org.opencontainers.image.description" =
        "rclone shifter that copies the backups of OVN and MariaDB databases from a PVC to S3";
    };
  };
}
