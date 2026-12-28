# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Create or delete a firewall group of neutron-fwaas on a router port.

docs/guides/add-packages-to-a-service-image.md and the suite beside this file
run it in the container neutron-api, with the password of admin on stdin:

    kubectl get secret controlplane-keystone-admin-credentials -n openstack \\
        -o jsonpath='{.data.password}' | base64 -d |
      kubectl exec -i -n openstack deploy/controlplane-neutron -c neutron-api -- \\
        python -c "$(cat firewall.py)" create

It signs in as admin of the project admin (domain Default) at the Keystone
URL in the neutron.conf of the pod, and sends every call of the Network API
to the Service of Neutron on the scheme of that URL. So it follows a
ControlPlane that serves HTTP and one that serves HTTPS. Every object is
named fwaas-demo and is looked up in the project of the token. The password
never reaches an argument.

create makes a network with the subnet 192.0.2.0/24, a router with an
interface on that subnet, a rule that allows tcp/22, a policy with that
rule, and a firewall group with the policy as its ingress policy on the port
of the router interface. It reads the group back and prints the name of its
OVN port group and its status, such as "pg_<id> ACTIVE", where <id> is the
id of the group with every "-" replaced by "_". It refuses when the project
holds a network, router, firewall group, policy or rule named fwaas-demo.

delete empties the ports of the group first, because the plugin refuses to
delete a group with ports (HTTP 409, "Firewall group <id> is still
active"). It then deletes the group, the policy, the rule, the router
interface, the router and the network, skips what is absent, and prints
"deleted fwaas-demo".

The plugin creates a firewall group named default in each project whose
groups are listed. It holds no port, so its ACLs match no traffic. delete
leaves that group and its port group in place, and a deleted one comes back
with the next listing.

Errors of Keystone and Neutron are not caught: the traceback names the
exception of the SDK, such as keystoneauth1.exceptions.http.Unauthorized for
a wrong password, or openstack.exceptions.NotFoundException for the firewall
calls on an image without the plugin.

Exit codes: 0 when the mode ran; 1 for a wrong argument, an empty stdin, an
object named fwaas-demo on create, or an error of the SDK.
"""

# region firewall
import configparser
import sys

import openstack

NAME = "fwaas-demo"

if len(sys.argv) != 2 or sys.argv[1] not in ("create", "delete"):
    sys.exit("usage: firewall.py create|delete")
mode = sys.argv[1]
password = sys.stdin.read().rstrip("\n")
if not password:
    sys.exit("no password on stdin")

# The Keystone URL neutron-api uses. The API of Neutron answers on its scheme
# too, also while the ControlPlane moves from HTTP to HTTPS or back.
conf = configparser.ConfigParser(interpolation=None, strict=False)
with open("/etc/neutron/neutron.conf", encoding="utf-8") as file:
    conf.read_file(file)
auth_url = conf["keystone_authtoken"]["auth_url"]
scheme = auth_url.partition("://")[0]

conn = openstack.connect(
    auth_url=auth_url,
    username="admin",
    password=password,
    project_name="admin",
    user_domain_name="Default",
    project_domain_name="Default",
    # Every neutron-api behind this Service runs the image under test. The
    # certificate names the Service, not the loopback address of this pod.
    network_endpoint_override=f"{scheme}://controlplane-neutron.openstack.svc:9696",
)
net = conn.network
project = conn.current_project_id
group = net.find_firewall_group(NAME, project_id=project)
policy = net.find_firewall_policy(NAME, project_id=project)
rule = net.find_firewall_rule(NAME, project_id=project)
router = net.find_router(NAME, project_id=project)
network = net.find_network(NAME, project_id=project)

if mode == "create":
    if any(found is not None for found in (group, policy, rule, router, network)):
        sys.exit(f"{NAME} already exists; run firewall.py delete first")
    network = net.create_network(name=NAME)
    subnet = net.create_subnet(name=NAME, network_id=network.id, ip_version=4, cidr="192.0.2.0/24")
    router = net.create_router(name=NAME)
    port_id = net.add_interface_to_router(router, subnet_id=subnet.id)["port_id"]
    rule = net.create_firewall_rule(name=NAME, protocol="tcp", destination_port="22", action="allow")
    policy = net.create_firewall_policy(name=NAME, firewall_rules=[rule.id])
    group = net.create_firewall_group(name=NAME, ingress_firewall_policy_id=policy.id, ports=[port_id])
    group = net.get_firewall_group(group.id)
    print("pg_" + group.id.replace("-", "_"), group.status)
else:
    if group is not None:
        net.update_firewall_group(group, ports=[])
        net.delete_firewall_group(group)
    if policy is not None:
        net.delete_firewall_policy(policy)
    if rule is not None:
        net.delete_firewall_rule(rule)
    if router is not None:
        # By port, so a router left by a create that stopped half way goes too.
        for port in net.ports(device_id=router.id, device_owner="network:router_interface"):
            net.remove_interface_from_router(router, port_id=port.id)
        net.delete_router(router)
    if network is not None:
        net.delete_network(network)
    print(f"deleted {NAME}")
# endregion firewall
