# Develop

Needs Go and helm, golangci-lint for `make lint` and Docker for `make image`. No
Contabo account; nothing is switched off.

    make build
    make test        # everything; downloads a Kubernetes API server into build/ once
    make e2e         # lose nodes of a local Kubernetes; needs Docker, kubectl and two hours
    make lint
    make chart       # check the chart and what it makes
    make chart-schemas  # fetch the schemas for that anew, into test/schemas
    make image       # build the image into the local Docker
    make generate    # rewrite the client from api/contabo-v1.yaml
    make update-api  # fetch Contabo's current API description and regenerate

How the pieces fit:

- `api/contabo-v1.yaml` is Contabo's own description of its API, stored unchanged.
  `api/corrections.go` lists where the real API was seen to answer differently.
- `internal/contabo` is the client. `api.gen.go` is generated from the corrected
  description; `client.go` adds the login, a request id per call, and which
  failed calls are repeated. A stop is only repeated on "too many requests":
  after a gateway error it may already have worked.
- `internal/power` reads a server's status and stops it.
- `internal/fence` decides. It calls nobody and gets the time as a value.
- `internal/controller` reads the cluster, asks `internal/fence` for the next step,
  writes it to the Node and does it. It also has the events and metrics.
- `internal/firewall` decides which ports are opened and closed, in the same way.
  `internal/cloudfirewall` reads and changes Contabo's firewalls, and `firewall.go` in
  `internal/controller` connects the two with the cluster's Services.
- `internal/config` reads the configuration and refuses what is dangerous.
- `internal/app` builds the program on Kubernetes' framework for cloud controller
  managers (`k8s.io/cloud-provider`).
- `internal/kubetest` starts the Kubernetes API server for tests.
- `internal/tools/fakecontabo` runs the stand-in as a server whose answers a test can
  change: `go run ./internal/tools/fakecontabo -help`, and `control.go` for the
  requests it takes.
- `test/e2e` is the end-to-end test: the program that loses the nodes, and in `inside`
  the storage driver and the writer it runs in the cluster.
- `internal/fakeapi` is the stand-in. It checks every request and every one of its
  own answers against the description.

The client began as a copy of the one in
[the OpenTofu provider for Contabo](https://github.com/ezintz/terraform-provider-contabo),
where the corrections were found on a real account.
