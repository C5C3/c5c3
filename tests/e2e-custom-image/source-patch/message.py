# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Print the message of keystone-manage domain_config_upload without options.

docs/guides/carry-a-source-patch-on-a-service-image.md and the suite beside
this file run it in the keystone container:

    kubectl exec -n openstack deploy/controlplane-keystone -c keystone -- \\
        python -c "$(cat message.py)"

and the guide and the build job of .github/workflows/custom-image.yaml in the
image:

    docker run --rm keystone:2026.1 python -c "$(cat message.py)"

It calls DomainConfigUploadFiles.valid_options of the keystone in the image
with --all and --domain-name unset, which prints the message and returns
False. __new__ makes the object without __init__, which would load the
backends and need a database, and a mock stands in for the configuration.
It takes no argument, reads no configuration and opens no connection. The
published image prints the upstream message, an image built with the demo
patch beside this file the patch message.

Exit codes: 0 when valid_options ran, non-zero with a traceback on stderr
when the import or the call failed.
"""

# region message
from unittest import mock

from keystone.cmd import cli

# keystone-manage domain_config_upload without --all and --domain-name:
# valid_options() prints the message and returns False.
files = cli.DomainConfigUploadFiles.__new__(cli.DomainConfigUploadFiles)
with mock.patch.object(cli, "CONF") as conf:
    conf.command.all = False
    conf.command.domain_name = None
    files.valid_options()
# endregion message
