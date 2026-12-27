# Cloud controller manager for Contabo

When a Kubernetes node is lost, this controller cuts the power of its server through
[Contabo's](https://contabo.com) API. Once Contabo has reported the server as stopped, twice, it sets the taint
`node.kubernetes.io/out-of-service`, so that pods with volumes start on another node.

It can also [open ports in Contabo's firewall](docs/firewall.md) for Services. That part is off by default
and has a login of its own.

Unlike other cloud controller managers it has no load balancers, routes or node addresses. The kubelets do
**not** need `--cloud-provider=external`.

> **An early release, tried on a real server once**, where a program with a volume went on on another node.
> A real hardware failure has not been tried, and the firewall part has not changed a real firewall
> ([what was tried](docs/what-was-tried.md)). It starts in a dry run.

## Before you use it

- **It cuts the power.** Whatever the server had not written to its disk is lost.
- **It never switches a server on.** After a fence, a person starts it.
- **A wrong entry stops the wrong server.** The controller refuses when the address you give differs from the
  one Contabo reports for the server id. If both belong to the same wrong server, it switches that one off.
- **Give it an API user of its own.** The login of an account's owner can reinstall and cancel every server.
  The controller needs only `READ` on `/v1/compute/instances/:instanceId` and `CREATE` on
  `/v1/compute/instances/:instanceId/actions/stop`, for the servers of the cluster, selected by a tag.
  Whether Contabo enforces such a role has not been tried.
- **It needs at least three nodes.** It acts only while two other nodes, and more than half of all configured
  ones, are Ready.
- **Do not run it beside another fencer**, such as Medik8s' remediation operators. It stays idle while a taint
  it did not set is on any node.
- **It is not made or endorsed by Contabo.**

## Install

Needs Kubernetes 1.28 or newer.

1. Put the login of the API user into a Secret:

       kubectl -n kube-system create secret generic contabo-login \
         --from-file=client-id --from-file=client-secret \
         --from-file=api-user --from-file=api-password

2. Write `values.yaml` with every node of the cluster, and check each server id and address twice:

       credentialsSecret: contabo-login
       nodes:
         - {name: node-1, instanceId: 203456781, address: 192.0.2.1}
         - {name: node-2, instanceId: 203456782, address: 192.0.2.2}
         - {name: node-3, instanceId: 203456783, address: 192.0.2.3}

3. Install the chart:

       helm install contabo-cloud-controller-manager \
         oci://ghcr.io/ezintz/charts/contabo-cloud-controller-manager --version 0.2.0 \
         --namespace kube-system --values values.yaml

4. Check that both copies accept every entry. This does not show that the login may also stop a server:

       kubectl -n kube-system logs -l app.kubernetes.io/name=contabo-cloud-controller-manager --prefix | grep -E 'Checked|Needs attention'

5. Lose a node on purpose, one with a pod that uses a volume, and read its events (`kubectl describe node`).
   Only then set `dryRun: false`.

## Documentation

- [What it does with a lost node](docs/lost-nodes.md)
- [Opening ports for Services](docs/firewall.md)
- [Configuration](docs/configuration.md)
- [Metrics](docs/metrics.md)
- [What was tried](docs/what-was-tried.md)
- [Release](docs/release.md), and how to check a download
- [Working on the controller](CONTRIBUTING.md)

## Licence

[MPL-2.0](LICENSE)
