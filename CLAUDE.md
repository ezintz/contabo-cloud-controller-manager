# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

A cloud controller manager for Contabo. Its main job is to cut the power of a lost Kubernetes node's server
and then set the taint `node.kubernetes.io/out-of-service`, so that pods with volumes can move. A second, separate
part opens ports in Contabo's firewall for Services that ask. Program,
image and chart exist and are tested against a stand-in for Contabo, also in a local Kubernetes that loses
nodes (`test/e2e`). The program switches off real servers, and did so in
a test, so a mistake here cuts real power. A real hardware failure was not
tried, and of the firewall part only listing the real firewalls was.

The rules for the code are in CONTRIBUTING.md, loaded here:

@CONTRIBUTING.md

## Commands

Needs Go, helm (`make test` too: it renders the chart for its rights) and golangci-lint; `make image` needs Docker,
`make e2e` Docker and kubectl.

    make test          # downloads a Kubernetes API server into build/ once
    make e2e           # a cluster in containers; takes two hours, ARGS="-cases cut-off" for one case; -keep leaves the cluster
    make lint
    make chart         # lint, render and check the chart against the schemas in test/schemas
    make chart-schemas # fetches those; needed for a new kind of object or another Kubernetes version
    make image
    make generate      # internal/contabo/api.gen.go, after api/corrections.go or api/oapi-codegen.yaml changed
    go test ./internal/fence -run 'TestContaboDown$' -count=1 -v   # one scenario
    go test ./internal/controller -run 'TestWholeFence$' -count=1 -v  # needs `make envtest` once

CI fails when `api.gen.go` differs from what `make generate` writes. Never edit it by hand, nor
`api/contabo-v1.yaml`, which is Contabo's description as published; `make update-api` replaces it.

**Never call Contabo's real API to try something out.** A stop cuts a real server's power, and a server on the
wrong firewall loses its ports or opens all of them. Use the stand-in:
`go run ./internal/tools/fakecontabo -server 101=192.0.2.1`; `control.go` beside it lists the requests that change
its answers.

## How the pieces depend on each other

`internal/fence` imports nothing of this project. `internal/power` imports it, because a backend's answer is
the type the decision takes (`fence.PowerReport`): there is no translation in between that could turn a failure
into "stopped". `fence`'s tests are in the package `fence_test`, so that they can use the backends.

The loop in `internal/fence/world_test.go` (ask, write, act, ask again) is the contract
`internal/controller/controller.go` follows. When one changes, change the other.

`internal/firewall` and `internal/controller/firewall.go` are related in the same way as the two above, with
`internal/cloudfirewall` in the place of `internal/power`. Its `Memory` may be lost at any time; that only delays closing.

`test/e2e` runs the stand-in inside the runner and wraps it: a stop kills the node's container, and `stopped`
is answered only after Docker says it is gone. It never touches ~/.kube/config. All nodes share one kernel and so
one boot id; the runner mounts a file over it, because the taint is only cleared for a new one.

The framework ends the process when leadership is lost, and that is also the only way to give it up. A restarted
copy often won the lease back from itself, so `internal/app/standaside.go` makes it wait first.

All `k8s.io/*` modules have the same minor version, also `k8s.io/apiextensions-apiserver`, which only
`sigs.k8s.io/controller-runtime` brings in (for tests) and which Dependabot leaves behind: then nothing compiles.
It may be newer than the version controller-runtime was built for, as long as the tests pass.
Raising it also means raising the versions in the Makefile and `kindNodeImage` in `test/e2e/setup.go`; nothing
checks that they agree. `kindNodeImage` is still 1.37, because kind had no image for 1.38.

In `internal/fakeapi`, handlers run while `Server.mu` is held and must not call the exported methods, which take
the same lock. Its servers change status by the clock given in `Options.Now`, which tests move by hand.
