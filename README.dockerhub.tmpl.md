# contabo-cloud-controller-manager

A cloud controller manager for Contabo. It switches off the server of a lost
Kubernetes node and then sets the taint `node.kubernetes.io/out-of-service`, so
that pods with volumes can move. It can also open ports in Contabo's firewall for
Services. It is not made or endorsed by Contabo.

**It cuts the power of real servers.** Read the
[README of version __VERSION__](https://github.com/ezintz/contabo-cloud-controller-manager/blob/__TAG__/README.md)
first: it says what was and was not tried against Contabo, and what to set up.

Install it with the Helm chart, which starts in a dry run:

    helm install contabo-cloud-controller-manager \
      oci://ghcr.io/ezintz/charts/contabo-cloud-controller-manager --version __VERSION__ \
      --namespace kube-system --values values.yaml

The same image is at `ghcr.io/ezintz/contabo-cloud-controller-manager:__VERSION__`,
for amd64 and arm64.
