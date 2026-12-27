# Cloud controller manager for Contabo

A Kubernetes controller for clusters whose nodes are servers at
[Contabo](https://contabo.com). Its first and main job: when a node is lost, cut
the power of its server through Contabo's API and then tell Kubernetes that the
node is out of service, so that pods with volumes start on another node.

It can also [open ports in Contabo's firewall](docs/firewall.md) for Services that
ask for it. That part is separate, off by default, and has a login of its own.

> **An early release, tried on a real server once.** In a test at Contabo it cut the power of a server, and
> a program with a volume went on on another ([what was seen](docs/what-was-tried.md#what-was-tried-on-a-real-server)). **A real hardware failure
> has not been tried, nor has the part for the firewall changed a real firewall.** Everything else was tested with a stand-in
> for Contabo, also in a local Kubernetes whose three nodes are containers
> ([what was tried](docs/what-was-tried.md#what-was-tried-in-a-real-kubernetes)).
> Start with the dry run, which is the default.

## Why a lost node needs this

When a node stops reporting, Kubernetes cannot tell whether its server is dead or
only cut off from the others. A pod on a server that is cut off may still be
writing to its volume, and a second copy of it elsewhere would damage the data.
So Kubernetes waits: the pod stays "Terminating", its volume stays attached, and
nothing moves until the node is back or a person steps in. That is so for the pod of a
Deployment as well: it gets a new pod, which waits for the volume. Kubernetes' forced
detach after six minutes does not help by itself, because it only begins once somebody
has deleted the old pod by force.

Kubernetes releases both when the node gets the taint
`node.kubernetes.io/out-of-service`. It does not check whether the server is
really off. This controller switches the server off first and sets the taint only
after Contabo has reported it as stopped, twice.

## Read this before you think of using it

- **It cuts the power.** Contabo's "stop" is like pulling the plug. Whatever the
  server had not written to its disk is lost.
- **A wrong entry in its configuration stops the wrong server.** You tell it which
  node is which Contabo server. It compares the address you give with the one
  Contabo reports and refuses when they differ, but if both are wrong in the same
  way, it switches off the wrong machine.
- **Its Contabo login is dangerous in the wrong hands.** Whoever steals the login
  of an account's owner can stop, reinstall and cancel every server of the
  account and order new ones. Give the controller an API user of its own whose
  role allows only two things, on the servers of the cluster, selected by a tag:
  `READ` on `/v1/compute/instances/:instanceId` and `CREATE` on
  `/v1/compute/instances/:instanceId/actions/stop`. Stolen, that login could
  still switch all of these servers off. Contabo lists these two rights
  separately; whether it enforces such a role has not been tried.
- **It wants three or more control plane nodes.** It acts only while at least two
  other nodes, and more than half of all configured ones, are Ready. With one or
  two nodes it never does anything.
- **Do not run it beside another fencer**, such as Medik8s' remediation operators or
  a script that sets the same taint. Each would undo or mistake what the other
  does. It stays idle while somebody else's taint is on any node.
- **It never switches a server on.** After a fence, a person starts the server.
- **It is not made or endorsed by Contabo.**

## What exists

| Part | State |
| --- | --- |
| Client for Contabo's API: login, reading and listing servers, start, stop, restart, shutdown | written, tested against the stand-in |
| Stand-in for Contabo's API, with slow, wrong and failing answers | written |
| Reading a server's status and stopping it, without ever taking a doubtful answer for "stopped" | written, tested against the stand-in; stopped one real server, once |
| The decision when a node is fenced and when it is taken back | written, tested in a simulated cluster |
| Watching nodes, writing annotations and taints, events, metrics | written, tested in a local Kubernetes that then moved the pods |
| Program with two copies, of which one leads | written, tested by killing the leader in the middle of a fence |
| Image for amd64 and arm64 | builds; the arm64 one has fenced nodes in a local cluster, the amd64 one was only built |
| Helm chart | written, installed and changed in a local cluster; its ServiceMonitor and alerts were only checked against the schemas, the two alerts for a node that is not fenced and those for the firewall also with `promtool` |
| Opening ports in Contabo's firewall for Services | written, tested in a local Kubernetes against the stand-in. Reading the firewalls was also tried on a real account |
| Release | image and chart in GitHub's registry, signed with cosign; the image also goes to Docker Hub from the first release after 0.1.0 |
| Load balancers and node addresses, as other cloud controller managers have | missing |

Known from one stop of one real server only: Contabo reported it as `stopped` within about a minute.
Not known: whether the virtual machine has always really ended by then, and
what a server that hangs or is cut off is reported as (probably `running`).

## Install

The chart and the image are in GitHub's registry and need no login to download.
Kubernetes 1.28 or newer; the kubelets do
**not** need `--cloud-provider=external`.

1. Create an API user at Contabo with the small role described above.
2. Put its login into a Secret. The chart never does this, so that the login does
   not end up in Helm's records:

       kubectl -n kube-system create secret generic contabo-login \
         --from-file=client-id --from-file=client-secret \
         --from-file=api-user --from-file=api-password

3. Write the values and check every server id and address twice:

       credentialsSecret: contabo-login
       nodes:
         - {name: node-1, instanceId: 203456781, address: 192.0.2.1}
         - {name: node-2, instanceId: 203456782, address: 192.0.2.2}
         - {name: node-3, instanceId: 203456783, address: 192.0.2.3}

4. Install it, in the dry run:

       helm install contabo-cloud-controller-manager \
         oci://ghcr.io/ezintz/charts/contabo-cloud-controller-manager --version 0.2.0 \
         --namespace kube-system --values values.yaml

5. Read the logs of both copies. At the start and then once an hour, each copy
   reads every server once and says per node whether the login works, the id exists
   and the address is the configured one:

       kubectl -n kube-system logs -l app.kubernetes.io/name=contabo-cloud-controller-manager --prefix | grep -E 'Checked|Needs attention'

   This only reads and reports. It does not show that the login may also stop a
   server.
6. Lose a node on purpose and read its events (`kubectl describe node`). When several
   nodes are lost, one event on one of them has the reasons for all. Only then set
   `dryRun: false`.

The other values are explained in the chart's
[values.yaml](charts/contabo-cloud-controller-manager/values.yaml).

## Documentation

- [What it does with a lost node](docs/lost-nodes.md)
- [Opening ports for Services](docs/firewall.md)
- [Configuration and rights in the cluster](docs/configuration.md)
- [Metrics](docs/metrics.md)
- [What was tried](docs/what-was-tried.md), on a real server and in a real Kubernetes
- [Develop](docs/develop.md)
- [Release](docs/release.md), and how to check a download

## Licence

[MPL-2.0](LICENSE)
